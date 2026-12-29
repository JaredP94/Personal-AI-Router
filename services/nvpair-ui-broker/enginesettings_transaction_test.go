// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

const journalFileName = "engine-settings-operations.json"

func journalFixture(t *testing.T) (parent string, supported bool) {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("resolve synthetic fixture")
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal("make synthetic fixture private")
	}
	lock, err := enginecoord.TryLock(parent, enginecoord.SettingsJournal)
	if errors.Is(err, enginecoord.ErrUnsupported) {
		view, err := readSettingsJournal(parent)
		if view != nil || !errors.Is(err, enginecoord.ErrUnsupported) {
			t.Fatal("unsupported journal read did not refuse")
		}
		empty := map[string]*engineSettingsRecord{}
		err = commitSettingsRecord(parent, "ollama", empty, journalRecord("ollama", 11001, 11002))
		if !errors.Is(err, enginecoord.ErrUnsupported) {
			t.Fatal("unsupported journal commit did not refuse")
		}
		entries, err := os.ReadDir(parent)
		if err != nil || len(entries) != 0 {
			t.Fatal("unsupported fixture was mutated")
		}
		t.Log("unsupported fixture refused without mutation")
		return parent, false
	}
	if err != nil || lock.Close() != nil {
		t.Fatal("fixture lock acquisition or release failed")
	}
	return parent, true
}

func journalRecord(engine string, server, proxy int) *engineSettingsRecord {
	return &engineSettingsRecord{
		Snapshot: settings.Snapshot{NodeID: "node", Engine: engine, Revision: 1, AppliedRevision: 1, Phase: "idle", Settings: settings.Config{ServerPort: server, ProxyPort: proxy}},
		Receipts: map[string]settingsReceipt{},
	}
}

func readJournal(t *testing.T, parent string) map[string]*engineSettingsRecord {
	t.Helper()
	view, err := readSettingsJournal(parent)
	if err != nil || view == nil {
		t.Fatal("journal read failed")
	}
	return view
}

func mustCommit(t *testing.T, parent, engine string, baseline map[string]*engineSettingsRecord, next *engineSettingsRecord) {
	t.Helper()
	if err := commitSettingsRecord(parent, engine, baseline, next); err != nil {
		t.Fatal("journal commit refused")
	}
}

const journalWriterRole = "settings-journal-writer"

type journalWriterPorts struct {
	engine        string
	server, proxy int
}

var journalWriters = []journalWriterPorts{{"lmstudio", 11003, 11004}, {"omlx", 11005, 11006}}

// boundedStderr keeps only enough child output to classify a failure.
type boundedStderr struct{ data []byte }

func (b *boundedStderr) Write(p []byte) (int, error) {
	b.data = append(b.data, p[:min(len(p), 4096-len(b.data))]...)
	return len(p), nil
}

func (b *boundedStderr) cause() string {
	switch {
	case bytes.Contains(b.data, []byte("test timed out")):
		return "child deadline"
	case bytes.Contains(b.data, []byte("panic:")):
		return "child panic"
	case len(b.data) == 0:
		return "no child stderr"
	default:
		return "child stderr withheld"
	}
}

type journalChild struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    io.ReadCloser
	stderr *boundedStderr
	waited bool
}

func startJournalWriter(t *testing.T, ctx context.Context, parent, engine string) *journalChild {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal("locate current test binary")
	}
	c := &journalChild{stderr: &boundedStderr{}}
	c.cmd = exec.CommandContext(ctx, exe, "-test.run=^TestJournalStaleDifferentEngine$", "-test.timeout=18s", "--", journalWriterRole, engine, parent)
	c.cmd.Stderr = c.stderr
	c.cmd.WaitDelay = time.Second
	if c.in, err = c.cmd.StdinPipe(); err != nil {
		t.Fatal("open writer command pipe")
	}
	if c.out, err = c.cmd.StdoutPipe(); err != nil {
		t.Fatal("open writer acknowledgement pipe")
	}
	if err := c.cmd.Start(); err != nil {
		t.Fatal("start synthetic writer")
	}
	t.Cleanup(func() {
		if !c.waited {
			_ = c.cmd.Process.Kill()
			_ = c.cmd.Wait()
		}
	})
	return c
}

func (c *journalChild) expect(t *testing.T, want byte) {
	t.Helper()
	var ack [1]byte
	if _, err := io.ReadFull(c.out, ack[:]); err != nil || ack[0] != want {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
		c.waited = true
		t.Fatalf("writer protocol stopped: %s", c.stderr.cause())
	}
}

func (c *journalChild) signal(t *testing.T, command string) {
	t.Helper()
	if _, err := io.WriteString(c.in, command); err != nil {
		t.Fatal("signal synthetic writer")
	}
}

func (c *journalChild) finish(t *testing.T) {
	t.Helper()
	_, drainErr := io.Copy(io.Discard, c.out)
	err := c.cmd.Wait()
	c.waited = true
	if drainErr != nil || err != nil {
		t.Fatalf("writer failed: %s", c.stderr.cause())
	}
}

func runJournalWriter(t *testing.T, engine, parent string) {
	var ports journalWriterPorts
	for _, w := range journalWriters {
		if w.engine == engine {
			ports = w
		}
	}
	next := journalRecord(ports.engine, ports.server, ports.proxy)
	step := func(ack string, command byte) {
		if _, err := io.WriteString(os.Stdout, ack); err != nil {
			t.Fatal("acknowledge parent")
		}
		var got [1]byte
		if _, err := io.ReadFull(os.Stdin, got[:]); err != nil || got[0] != command {
			t.Fatal("missing parent signal")
		}
	}
	view := readJournal(t, parent)
	step("V", 'C')
	if err := commitSettingsRecord(parent, engine, view, next); !errors.Is(err, enginecoord.ErrBusy) {
		t.Fatal("contended commit did not refuse")
	}
	step("B", 'R')
	mustCommit(t, parent, engine, readJournal(t, parent), next)
	if _, err := io.WriteString(os.Stdout, "D"); err != nil {
		t.Fatal("acknowledge publication")
	}
}

func TestJournalStaleDifferentEngine(t *testing.T) {
	// Only this test binary is re-executed, with a single selected test.
	if args := os.Args; len(args) >= 4 && args[len(args)-4] == "--" && args[len(args)-3] == journalWriterRole {
		runJournalWriter(t, args[len(args)-2], args[len(args)-1])
		return
	}
	parent, supported := journalFixture(t)
	if !supported {
		return
	}
	view := readJournal(t, parent)
	if len(view) != 0 {
		t.Fatal("first absence was not an empty journal")
	}
	mustCommit(t, parent, "ollama", view, journalRecord("ollama", 11001, 11002))
	got := readJournal(t, parent)["ollama"]
	if got == nil || got.Snapshot.Settings.ServerPort != 11001 {
		t.Fatal("committed record was not durable")
	}

	// Two views taken before either write: both updates must survive.
	first, second := readJournal(t, parent), readJournal(t, parent)
	changed := readJournal(t, parent)["ollama"]
	changed.Snapshot.Revision = 2
	mustCommit(t, parent, "ollama", first, changed)
	mustCommit(t, parent, "llamacpp", second, journalRecord("llamacpp", 11007, 11008))
	requireDocument(t, parent, map[string]*engineSettingsRecord{"ollama": changed, "llamacpp": journalRecord("llamacpp", 11007, 11008)})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var writers []*journalChild
	for _, w := range journalWriters {
		c := startJournalWriter(t, ctx, parent, w.engine)
		c.expect(t, 'V')
		writers = append(writers, c)
	}
	path := filepath.Join(parent, journalFileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read synthetic journal")
	}
	lock, err := enginecoord.TryLock(parent, enginecoord.SettingsJournal)
	if err != nil {
		t.Fatal("acquire fixture contention lock")
	}
	defer lock.Close()
	for _, c := range writers {
		c.signal(t, "C")
		c.expect(t, 'B')
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatal("contended writers changed journal bytes")
	}
	if err := lock.Close(); err != nil {
		t.Fatal("release fixture contention lock")
	}
	for _, c := range writers {
		c.signal(t, "R")
		c.expect(t, 'D')
		c.finish(t)
	}
	want := map[string]*engineSettingsRecord{"ollama": changed, "llamacpp": journalRecord("llamacpp", 11007, 11008)}
	for _, w := range journalWriters {
		want[w.engine] = journalRecord(w.engine, w.server, w.proxy)
	}
	requireDocument(t, parent, want)
}

func requireDocument(t *testing.T, parent string, want map[string]*engineSettingsRecord) {
	t.Helper()
	expected, err := json.Marshal(want)
	if err != nil {
		t.Fatal("encode expected journal")
	}
	data, err := os.ReadFile(filepath.Join(parent, journalFileName))
	if err != nil || !bytes.Equal(data, expected) {
		t.Fatal("final journal document differs from expected records")
	}
}

// seedJournal publishes one record and returns the path and a detached view of it.
func seedJournal(t *testing.T, parent string, record *engineSettingsRecord) map[string]*engineSettingsRecord {
	t.Helper()
	engine := record.Snapshot.Engine
	mustCommit(t, parent, engine, readJournal(t, parent), record)
	return readJournal(t, parent)
}

// requireRefused checks that a commit fails as named and leaves the bytes alone.
func requireRefused(t *testing.T, parent, engine string, baseline map[string]*engineSettingsRecord, next *engineSettingsRecord, want error) {
	t.Helper()
	path := filepath.Join(parent, journalFileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read synthetic journal")
	}
	err = commitSettingsRecord(parent, engine, baseline, next)
	after, readErr := os.ReadFile(path)
	if !errors.Is(err, want) || readErr != nil || !bytes.Equal(before, after) {
		t.Fatalf("refusal: matched=%t preserved=%t", errors.Is(err, want), readErr == nil && bytes.Equal(before, after))
	}
}

func TestJournalSameRevisionReceipt(t *testing.T) {
	t.Run("stale-no-op", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		stale := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		newer := journalRecord("ollama", 11001, 11002)
		newer.Snapshot.Revision = 2
		mustCommit(t, parent, "ollama", readJournal(t, parent), newer)
		requireRefused(t, parent, "ollama", stale, stale["ollama"], errSettingsConflict)
		fresh := readJournal(t, parent)
		mustCommit(t, parent, "ollama", fresh, fresh["ollama"])
	})

	// Each case changes one durable fact while the revision stays the same.
	for _, tc := range []struct {
		name   string
		change func(*engineSettingsRecord)
	}{
		{"phase", func(r *engineSettingsRecord) { r.Snapshot.Phase = "failed" }},
		{"receipt", func(r *engineSettingsRecord) {
			r.Receipts["second"] = settingsReceipt{Hash: "h2", Revision: 1, Phase: "succeeded"}
		}},
		{"applied-revision", func(r *engineSettingsRecord) { r.Snapshot.AppliedRevision = 0 }},
		{"node", func(r *engineSettingsRecord) { r.Snapshot.NodeID = "other" }},
		{"settings", func(r *engineSettingsRecord) { r.Snapshot.Settings.LaunchText = "--changed" }},
		{"error", func(r *engineSettingsRecord) { r.Snapshot.Error = "apply failed" }},
		{"request", func(r *engineSettingsRecord) { r.Snapshot.RequestID = "second" }},
		{"previous", func(r *engineSettingsRecord) { r.Previous.LaunchText = "--old" }},
		{"resume", func(r *engineSettingsRecord) { r.Resume = true }},
		{"explicit", func(r *engineSettingsRecord) { r.Explicit = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, supported := journalFixture(t)
			if !supported {
				return
			}
			stale := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
			newer := readJournal(t, parent)["ollama"]
			tc.change(newer)
			mustCommit(t, parent, "ollama", readJournal(t, parent), newer)
			requireRefused(t, parent, "ollama", stale, stale["ollama"], errSettingsConflict)
			fresh := readJournal(t, parent)
			mustCommit(t, parent, "ollama", fresh, fresh["ollama"])
		})
	}

	t.Run("presence", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		seedJournal(t, parent, journalRecord("lmstudio", 11003, 11004))
		absent := readJournal(t, parent)
		present := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		requireRefused(t, parent, "ollama", absent, journalRecord("ollama", 11001, 11002), errSettingsConflict)
		mustCommit(t, parent, "ollama", readJournal(t, parent), journalRecord("ollama", 11001, 11002))
		delete(present, "lmstudio")
		path := filepath.Join(parent, journalFileName)
		only, err := json.Marshal(map[string]*engineSettingsRecord{"lmstudio": journalRecord("lmstudio", 11003, 11004)})
		if err != nil || os.WriteFile(path, only, 0o600) != nil {
			t.Fatal("remove synthetic target record")
		}
		requireRefused(t, parent, "ollama", present, present["ollama"], errSettingsConflict)
		mustCommit(t, parent, "ollama", readJournal(t, parent), present["ollama"])
	})

	t.Run("dropped-receipt", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := journalRecord("ollama", 11001, 11002)
		record.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "succeeded"}
		view := seedJournal(t, parent, record)
		next := readJournal(t, parent)["ollama"]
		delete(next.Receipts, "first")
		requireRefused(t, parent, "ollama", view, next, errInvalidSettingsCandidate)
		mustCommit(t, parent, "ollama", view, view["ollama"])
	})

	t.Run("altered-hash", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := journalRecord("ollama", 11001, 11002)
		record.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "applying"}
		view := seedJournal(t, parent, record)
		next := readJournal(t, parent)["ollama"]
		next.Receipts["first"] = settingsReceipt{Hash: "other", Revision: 1, Phase: "applying"}
		requireRefused(t, parent, "ollama", view, next, errInvalidSettingsCandidate)
	})

	t.Run("altered-revision", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := journalRecord("ollama", 11001, 11002)
		record.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "applying"}
		view := seedJournal(t, parent, record)
		next := readJournal(t, parent)["ollama"]
		next.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 2, Phase: "applying"}
		requireRefused(t, parent, "ollama", view, next, errInvalidSettingsCandidate)
	})

	t.Run("terminal-never-changes", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := journalRecord("ollama", 11001, 11002)
		record.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "succeeded"}
		view := seedJournal(t, parent, record)
		next := readJournal(t, parent)["ollama"]
		next.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "failed"}
		requireRefused(t, parent, "ollama", view, next, errInvalidSettingsCandidate)
	})

	t.Run("applying-to-idle", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := journalRecord("ollama", 11001, 11002)
		record.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "applying"}
		view := seedJournal(t, parent, record)
		next := readJournal(t, parent)["ollama"]
		next.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "idle"}
		requireRefused(t, parent, "ollama", view, next, errInvalidSettingsCandidate)
		for _, phase := range []string{"succeeded", "failed"} {
			fresh := readJournal(t, parent)
			moved := readJournal(t, parent)["ollama"]
			if phase == "failed" {
				moved.Receipts["second"] = settingsReceipt{Hash: "h2", Revision: 1, Phase: "applying"}
				mustCommit(t, parent, "ollama", fresh, moved)
				fresh, moved = readJournal(t, parent), readJournal(t, parent)["ollama"]
				moved.Receipts["second"] = settingsReceipt{Hash: "h2", Revision: 1, Phase: phase}
			} else {
				moved.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: phase}
			}
			mustCommit(t, parent, "ollama", fresh, moved)
		}
	})

	t.Run("stale-terminal-change", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := journalRecord("ollama", 11001, 11002)
		record.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "applying"}
		stale := seedJournal(t, parent, record)
		done := readJournal(t, parent)["ollama"]
		done.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "succeeded"}
		mustCommit(t, parent, "ollama", readJournal(t, parent), done)
		late := readJournal(t, parent)["ollama"]
		late.Receipts["first"] = settingsReceipt{Hash: "h1", Revision: 1, Phase: "failed"}
		requireRefused(t, parent, "ollama", stale, late, errSettingsConflict)
		fresh := readJournal(t, parent)
		requireRefused(t, parent, "ollama", fresh, late, errInvalidSettingsCandidate)
		next := readJournal(t, parent)["ollama"]
		next.Snapshot.Revision = 2
		mustCommit(t, parent, "ollama", fresh, next)
	})
}

// observe changes every local or observed field and no durable one.
func observe(r *engineSettingsRecord) {
	s := &r.Snapshot
	s.Epoch, s.Sequence = "local-epoch", 9
	s.EffectiveServerPort, s.EffectiveProxyPort = 12001, 12002
	s.Running, s.Adopted, s.Editable = true, true, true
	s.Reason, s.Format = "observed", "posix"
}

func TestJournalProjectionIsolation(t *testing.T) {
	t.Run("observed-baseline-is-not-stale", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		next := readJournal(t, parent)["ollama"]
		next.Snapshot.Phase = "succeeded"
		observe(view["ollama"])
		mustCommit(t, parent, "ollama", view, next)
		if readJournal(t, parent)["ollama"].Snapshot.Phase != "succeeded" {
			t.Fatal("durable change was not published")
		}
	})
	t.Run("observed-candidate-publishes-nothing", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		path := filepath.Join(parent, journalFileName)
		before, beforeErr := os.Stat(path)
		data, readErr := os.ReadFile(path)
		next := readJournal(t, parent)["ollama"]
		observe(next)
		mustCommit(t, parent, "ollama", view, next)
		after, afterErr := os.Stat(path)
		current, err := os.ReadFile(path)
		if beforeErr != nil || readErr != nil || afterErr != nil || err != nil || !os.SameFile(before, after) || !bytes.Equal(data, current) {
			t.Fatal("observed-only candidate republished the journal")
		}
	})
	t.Run("published-target-drops-local-order", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		next := readJournal(t, parent)["ollama"]
		observe(next)
		next.Snapshot.Phase = "succeeded"
		mustCommit(t, parent, "ollama", view, next)
		got := readJournal(t, parent)["ollama"].Snapshot
		if got.Epoch != "" || got.Sequence != 0 {
			t.Fatal("published target kept local ordering fields")
		}
	})
	t.Run("inputs-are-not-mutated", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		next := readJournal(t, parent)["ollama"]
		observe(next)
		next.Snapshot.Phase = "succeeded"
		want := next.Snapshot
		mustCommit(t, parent, "ollama", view, next)
		if next.Snapshot != want {
			t.Fatal("commit changed the caller's candidate")
		}
	})
	t.Run("nil-baseline", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		requireRefused(t, parent, "lmstudio", nil, journalRecord("lmstudio", 11003, 11004), errSettingsConflict)
		mustCommit(t, parent, "lmstudio", view, journalRecord("lmstudio", 11003, 11004))
	})
	t.Run("nil-candidate", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		defer func() {
			if recover() != nil {
				t.Fatal("nil candidate was not refused")
			}
		}()
		requireRefused(t, parent, "ollama", view, nil, errInvalidSettingsCandidate)
	})
	t.Run("wrong-engine", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		requireRefused(t, parent, "lmstudio", view, journalRecord("ollama", 11003, 11004), errInvalidSettingsCandidate)
	})
	t.Run("lower-revision", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		newer := readJournal(t, parent)["ollama"]
		newer.Snapshot.Revision = 2
		mustCommit(t, parent, "ollama", view, newer)
		fresh := readJournal(t, parent)
		requireRefused(t, parent, "ollama", fresh, journalRecord("ollama", 11001, 11002), errInvalidSettingsCandidate)
		// A failed apply restores the previous choices without a new revision.
		restored := readJournal(t, parent)["ollama"]
		restored.Snapshot.Settings.LaunchText, restored.Snapshot.Phase = "--restored", "failed"
		mustCommit(t, parent, "ollama", fresh, restored)
	})
	t.Run("nil-receipts-are-no-change", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		path := filepath.Join(parent, journalFileName)
		before, beforeErr := os.Stat(path)
		next := journalRecord("ollama", 11001, 11002)
		next.Receipts = nil
		mustCommit(t, parent, "ollama", view, next)
		after, err := os.Stat(path)
		if beforeErr != nil || err != nil || !os.SameFile(before, after) {
			t.Fatal("empty receipts republished the journal")
		}
	})
	t.Run("candidate-that-cannot-be-read-back", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		phase := readJournal(t, parent)["ollama"]
		phase.Snapshot.Phase = "done"
		requireRefused(t, parent, "ollama", view, phase, errInvalidSettingsCandidate)
		added := readJournal(t, parent)["ollama"]
		added.Receipts["new"] = settingsReceipt{Hash: "h", Revision: 1, Phase: "done"}
		requireRefused(t, parent, "ollama", view, added, errInvalidSettingsCandidate)
		requireRefused(t, parent, "other", view, journalRecord("other", 11007, 11008), errInvalidSettingsCandidate)
	})
	t.Run("candidate-that-would-be-stored-differently", func(t *testing.T) {
		for _, change := range []func(*engineSettingsRecord){
			func(r *engineSettingsRecord) { r.Snapshot.Settings.LaunchText = "--name=\xff" },
			func(r *engineSettingsRecord) {
				r.Receipts["\xff"] = settingsReceipt{Hash: "h", Revision: 1, Phase: "succeeded"}
			},
		} {
			parent, supported := journalFixture(t)
			if !supported {
				return
			}
			view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
			next := readJournal(t, parent)["ollama"]
			change(next)
			path := filepath.Join(parent, journalFileName)
			before, beforeErr := os.ReadFile(path)
			err := commitSettingsRecord(parent, "ollama", view, next)
			after, afterErr := os.ReadFile(path)
			preserved := beforeErr == nil && afterErr == nil && bytes.Equal(before, after)
			if !errors.Is(err, errInvalidSettingsCandidate) || !preserved {
				t.Errorf("altered candidate: refused=%t preserved=%t", errors.Is(err, errInvalidSettingsCandidate), preserved)
				continue
			}
			valid := readJournal(t, parent)["ollama"]
			valid.Snapshot.Settings.LaunchText = "--name=ok"
			mustCommit(t, parent, "ollama", view, valid)
		}
	})
	t.Run("reads-share-nothing", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := journalRecord("ollama", 11001, 11002)
		record.Receipts["a"] = settingsReceipt{Hash: "h", Revision: 1, Phase: "succeeded"}
		first := seedJournal(t, parent, record)
		second := readJournal(t, parent)
		first["ollama"].Snapshot.Phase = "failed"
		delete(first["ollama"].Receipts, "a")
		delete(first, "ollama")
		if second["ollama"] == nil || second["ollama"].Snapshot.Phase != "idle" || len(second["ollama"].Receipts) != 1 || len(record.Receipts) != 1 {
			t.Fatal("journal views shared state")
		}
	})
	t.Run("store-errors-pass-through", func(t *testing.T) {
		// The busy case holds the lock locally; only the store's retry clock
		// needs to run while the read and write each wait out their budget.
		synctest.Test(t, func(t *testing.T) {
			for _, want := range []error{enginecoord.ErrBusy, enginecoord.ErrUncertain, enginecoord.ErrUnsafe} {
				parent, supported := journalFixture(t)
				if !supported {
					return
				}
				view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
				path := filepath.Join(parent, journalFileName)
				if want == enginecoord.ErrBusy {
					lock, err := enginecoord.TryLock(parent, enginecoord.SettingsJournal)
					if err != nil {
						t.Fatal("hold journal lock")
					}
					defer lock.Close()
				} else {
					if err := os.Remove(path); err != nil {
						t.Fatal("remove synthetic journal")
					}
					if want == enginecoord.ErrUnsafe && os.Mkdir(path, 0o700) != nil {
						t.Fatal("substitute synthetic directory")
					}
				}
				got, readErr := readSettingsJournal(parent)
				writeErr := commitSettingsRecord(parent, "ollama", view, view["ollama"])
				if got != nil || !errors.Is(readErr, want) || !errors.Is(writeErr, want) {
					t.Fatal("store error did not pass through without a map")
				}
			}
		})
	})
}

// receiptRecord holds count terminal receipts; a higher id has a lower revision.
func receiptRecord(engine string, server, proxy, count int) *engineSettingsRecord {
	record := journalRecord(engine, server, proxy)
	record.Snapshot.Revision, record.Snapshot.AppliedRevision = 1000, 1000
	for i := 0; i < count; i++ {
		record.Receipts[receiptID(i)] = settingsReceipt{Hash: "h", Revision: uint64(count - i), Phase: "succeeded"}
	}
	return record
}

func receiptID(i int) string { return fmt.Sprintf("r%03d", i) }

// publishReceipts creates the target and returns the durable receipts.
func publishReceipts(t *testing.T, parent string, record *engineSettingsRecord) map[string]settingsReceipt {
	t.Helper()
	mustCommit(t, parent, record.Snapshot.Engine, readJournal(t, parent), record)
	return readJournal(t, parent)[record.Snapshot.Engine].Receipts
}

func requirePruned(t *testing.T, got map[string]settingsReceipt, size int, gone ...string) {
	t.Helper()
	missing := 0
	for _, id := range gone {
		if _, kept := got[id]; !kept {
			missing++
		}
	}
	if len(got) != size || missing != len(gone) {
		t.Fatalf("receipt pruning: sizeMatched=%t expectedRemoved=%t", len(got) == size, missing == len(gone))
	}
}

func TestJournalReceiptLimit(t *testing.T) {
	t.Run("lowest-revision-first", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		got := publishReceipts(t, parent, receiptRecord("ollama", 11001, 11002, 258))
		requirePruned(t, got, 256, receiptID(257), receiptID(256))
	})
	t.Run("current-request-kept", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := receiptRecord("ollama", 11001, 11002, 257)
		record.Snapshot.RequestID = receiptID(256)
		got := publishReceipts(t, parent, record)
		requirePruned(t, got, 256, receiptID(255))
	})
	t.Run("applying-kept", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := receiptRecord("ollama", 11001, 11002, 257)
		record.Receipts[receiptID(256)] = settingsReceipt{Hash: "h", Revision: 1, Phase: "applying"}
		got := publishReceipts(t, parent, record)
		requirePruned(t, got, 256, receiptID(255))
	})
	t.Run("revision-tie-by-id", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := receiptRecord("ollama", 11001, 11002, 260)
		for id := range record.Receipts {
			record.Receipts[id] = settingsReceipt{Hash: "h", Revision: 1, Phase: "succeeded"}
		}
		got := publishReceipts(t, parent, record)
		requirePruned(t, got, 256, receiptID(0), receiptID(1), receiptID(2), receiptID(3))
	})
	t.Run("caller-receipts-untouched", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := receiptRecord("ollama", 11001, 11002, 257)
		publishReceipts(t, parent, record)
		if len(record.Receipts) != 257 {
			t.Fatal("pruning changed the candidate receipts")
		}
	})
	t.Run("nothing-eligible-keeps-excess", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := receiptRecord("ollama", 11001, 11002, 257)
		for id := range record.Receipts {
			record.Receipts[id] = settingsReceipt{Hash: "h", Revision: 1, Phase: "applying"}
		}
		requirePruned(t, publishReceipts(t, parent, record), 257)
	})
	t.Run("only-the-target-is-pruned", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		data, err := json.Marshal(map[string]*engineSettingsRecord{"lmstudio": receiptRecord("lmstudio", 11003, 11004, 257)})
		if err != nil {
			t.Fatal("encode synthetic excess")
		}
		seedJournal(t, parent, journalRecord("omlx", 11005, 11006))
		if os.WriteFile(filepath.Join(parent, journalFileName), data, 0o600) != nil {
			t.Fatal("seed synthetic excess")
		}
		publishReceipts(t, parent, journalRecord("ollama", 11001, 11002))
		if len(readJournal(t, parent)["lmstudio"].Receipts) != 257 {
			t.Fatal("an unrelated record was pruned")
		}
	})
	t.Run("empty-id-is-an-ordinary-receipt", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := receiptRecord("ollama", 11001, 11002, 256)
		record.Snapshot.RequestID = receiptID(0)
		record.Receipts[""] = settingsReceipt{Hash: "h", Revision: 0, Phase: "succeeded"}
		requirePruned(t, publishReceipts(t, parent, record), 256, "")
	})
}

func applyingRecord(engine string, server, proxy int) *engineSettingsRecord {
	record := journalRecord(engine, server, proxy)
	record.Snapshot.Phase = "applying"
	return record
}

func TestJournalStalePorts(t *testing.T) {
	t.Run("other-engine-took-port", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		stale := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		seedJournal(t, parent, journalRecord("lmstudio", 11003, 11004))
		next := readJournal(t, parent)["ollama"]
		next.Snapshot.Settings.ProxyPort, next.Snapshot.Revision, next.Snapshot.Phase = 11003, 2, "applying"
		requireRefused(t, parent, "ollama", stale, next, errSettingsConflict)
		// The fresh control takes a port nobody holds.
		next.Snapshot.Settings.ProxyPort = 11009
		mustCommit(t, parent, "ollama", readJournal(t, parent), next)
	})
	t.Run("previous-held-while-applying", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		held := journalRecord("lmstudio", 11003, 11004)
		held.Snapshot.Phase, held.Previous = "applying", settings.Config{ServerPort: 11013, ProxyPort: 11014}
		seedJournal(t, parent, held)
		view := readJournal(t, parent)
		requireRefused(t, parent, "ollama", view, applyingRecord("ollama", 11001, 11014), errSettingsConflict)
		requireRefused(t, parent, "ollama", view, applyingRecord("ollama", 11003, 11002), errSettingsConflict)
		mustCommit(t, parent, "ollama", view, applyingRecord("ollama", 11001, 11002))
	})
	t.Run("previous-held-while-failed", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		held := journalRecord("lmstudio", 11003, 11004)
		held.Snapshot.Phase, held.Previous = "failed", settings.Config{ServerPort: 11013, ProxyPort: 11014}
		seedJournal(t, parent, held)
		view := readJournal(t, parent)
		requireRefused(t, parent, "ollama", view, applyingRecord("ollama", 11001, 11014), errSettingsConflict)
		requireRefused(t, parent, "ollama", view, applyingRecord("ollama", 11003, 11002), errSettingsConflict)
		mustCommit(t, parent, "ollama", view, applyingRecord("ollama", 11001, 11002))
	})
	t.Run("zero-is-not-a-port", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		seedJournal(t, parent, journalRecord("lmstudio", 11003, 0))
		mustCommit(t, parent, "ollama", readJournal(t, parent), applyingRecord("ollama", 11001, 0))
	})
	t.Run("outcome-beside-existing-overlap", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		// An overlap that predates this writer can only be seeded directly.
		held := journalRecord("ollama", 11001, 11003)
		held.Snapshot.Phase, held.Previous = "applying", settings.Config{ServerPort: 11001, ProxyPort: 11002}
		data, err := json.Marshal(map[string]*engineSettingsRecord{"ollama": held, "lmstudio": journalRecord("lmstudio", 11003, 11004)})
		if err != nil {
			t.Fatal("encode synthetic overlap")
		}
		seedJournal(t, parent, journalRecord("omlx", 11005, 11006))
		if err := os.WriteFile(filepath.Join(parent, journalFileName), data, 0o600); err != nil {
			t.Fatal("seed synthetic overlap")
		}
		view := readJournal(t, parent)
		next := readJournal(t, parent)["ollama"]
		next.Snapshot.Phase = "succeeded"
		mustCommit(t, parent, "ollama", view, next)
	})
	t.Run("seeds-sharing-a-default-server-port", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		// LM Studio and oMLX both ship with server port 1235.
		mustCommit(t, parent, "lmstudio", readJournal(t, parent), journalRecord("lmstudio", 1235, 11004))
		mustCommit(t, parent, "omlx", readJournal(t, parent), journalRecord("omlx", 1235, 11006))
		requireDocument(t, parent, map[string]*engineSettingsRecord{"lmstudio": journalRecord("lmstudio", 1235, 11004), "omlx": journalRecord("omlx", 1235, 11006)})
	})
	t.Run("adopted-port-change-is-recorded", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		seedJournal(t, parent, journalRecord("lmstudio", 11003, 11004))
		record := journalRecord("ollama", 11001, 11002)
		record.Snapshot.Phase = "succeeded"
		view := seedJournal(t, parent, record)
		next := readJournal(t, parent)["ollama"]
		next.Snapshot.Settings.ServerPort = 11003
		next.Snapshot.Revision, next.Snapshot.AppliedRevision = 2, 2
		mustCommit(t, parent, "ollama", view, next)
		if readJournal(t, parent)["ollama"].Snapshot.Settings.ServerPort != 11003 {
			t.Fatal("adopted port change was not recorded")
		}
	})
	t.Run("applying-is-refused-a-settled-server-port-the-baseline-showed", func(t *testing.T) {
		for _, phase := range []string{"idle", "succeeded"} {
			parent, supported := journalFixture(t)
			if !supported {
				return
			}
			other := journalRecord("lmstudio", 11003, 11004)
			other.Snapshot.Phase = phase
			view := seedJournal(t, parent, other)
			requireRefused(t, parent, "ollama", view, applyingRecord("ollama", 11003, 11002), errSettingsConflict)
			mustCommit(t, parent, "ollama", view, applyingRecord("ollama", 11001, 11002))
		}
	})
	t.Run("proxy-port-is-held-even-when-the-baseline-showed-it", func(t *testing.T) {
		for _, phase := range []string{"idle", "succeeded", "applying", "failed"} {
			parent, supported := journalFixture(t)
			if !supported {
				return
			}
			other := journalRecord("lmstudio", 11003, 11004)
			other.Snapshot.Phase = phase
			view := seedJournal(t, parent, other)
			requireRefused(t, parent, "ollama", view, applyingRecord("ollama", 11004, 11002), errSettingsConflict)
			requireRefused(t, parent, "ollama", view, applyingRecord("ollama", 11001, 11004), errSettingsConflict)
			mustCommit(t, parent, "ollama", view, applyingRecord("ollama", 11001, 11002))
		}
	})
	t.Run("server-port-moved-after-the-baseline", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("lmstudio", 11003, 11004))
		moved := readJournal(t, parent)["lmstudio"]
		moved.Snapshot.Settings.ServerPort, moved.Snapshot.Revision = 11013, 2
		mustCommit(t, parent, "lmstudio", view, moved)
		requireRefused(t, parent, "ollama", view, applyingRecord("ollama", 11013, 11002), errSettingsConflict)
		requireRefused(t, parent, "ollama", readJournal(t, parent), applyingRecord("ollama", 11013, 11002), errSettingsConflict)
		mustCommit(t, parent, "ollama", readJournal(t, parent), applyingRecord("ollama", 11001, 11002))
	})
	t.Run("settled-previous-ports-are-free", func(t *testing.T) {
		for _, phase := range []string{"idle", "succeeded"} {
			parent, supported := journalFixture(t)
			if !supported {
				return
			}
			other := journalRecord("lmstudio", 11003, 11004)
			other.Snapshot.Phase, other.Previous = phase, settings.Config{ServerPort: 11013, ProxyPort: 11014}
			view := seedJournal(t, parent, other)
			mustCommit(t, parent, "ollama", view, applyingRecord("ollama", 11013, 11014))
		}
	})
	t.Run("facts-are-recordable-over-another-proxy-port", func(t *testing.T) {
		for _, phase := range []string{"idle", "succeeded", "failed"} {
			parent, supported := journalFixture(t)
			if !supported {
				return
			}
			seedJournal(t, parent, journalRecord("lmstudio", 11003, 11004))
			next := journalRecord("ollama", 11001, 11004)
			next.Snapshot.Phase = phase
			mustCommit(t, parent, "ollama", readJournal(t, parent), next)
		}
	})
	t.Run("unrelated-port-change", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		seedJournal(t, parent, journalRecord("lmstudio", 11003, 11004))
		view := seedJournal(t, parent, journalRecord("ollama", 11001, 11002))
		moved := readJournal(t, parent)["lmstudio"]
		moved.Snapshot.Settings.ProxyPort = 11009
		mustCommit(t, parent, "lmstudio", view, moved)
		next := readJournal(t, parent)["ollama"]
		next.Snapshot.Settings.ProxyPort, next.Snapshot.Revision, next.Snapshot.Phase = 11010, 2, "applying"
		mustCommit(t, parent, "ollama", view, next)
	})
	t.Run("own-previous-is-reserved", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		view := seedJournal(t, parent, journalRecord("lmstudio", 11003, 11004))
		next := journalRecord("ollama", 11001, 11002)
		next.Snapshot.Phase, next.Previous = "applying", settings.Config{ServerPort: 11004}
		requireRefused(t, parent, "ollama", view, next, errSettingsConflict)
		next.Previous.ServerPort = 11011
		mustCommit(t, parent, "ollama", readJournal(t, parent), next)
	})
	t.Run("own-settled-previous-is-a-new-reservation", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		own := journalRecord("ollama", 11001, 11002)
		own.Snapshot.Phase, own.Previous = "succeeded", settings.Config{ServerPort: 11013}
		seedJournal(t, parent, own)
		view := seedJournal(t, parent, journalRecord("lmstudio", 11013, 11004))
		next := readJournal(t, parent)["ollama"]
		next.Snapshot.Phase, next.Snapshot.Revision = "applying", 2
		requireRefused(t, parent, "ollama", view, next, errSettingsConflict)
		next.Previous.ServerPort = 11011
		mustCommit(t, parent, "ollama", view, next)
	})
	t.Run("applying-keeps-its-own-shared-server-port", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		seedJournal(t, parent, journalRecord("lmstudio", 1235, 11004))
		view := seedJournal(t, parent, journalRecord("omlx", 1235, 11006))
		next := readJournal(t, parent)["omlx"]
		next.Snapshot.Phase, next.Snapshot.Revision = "applying", 2
		mustCommit(t, parent, "omlx", view, next)
	})
}

const validDocument = `{"ollama":{"snapshot":{"nodeId":"node","engine":"ollama","revision":1,"appliedRevision":1,"settings":{"serverPort":11001,"proxyPort":11002,"launchText":""},"phase":"idle"},"previous":{"serverPort":0,"proxyPort":0,"launchText":""},"resume":false,"explicit":false,"receipts":{"a":{"hash":"h","revision":1,"phase":"succeeded"}}}}`

// edit changes the first match in the valid document.
func edit(old, replacement string) string {
	return strings.Replace(validDocument, old, replacement, 1)
}

// requireMalformed seeds each document and checks refusal without a rewrite.
func requireMalformed(t *testing.T, documents ...string) {
	t.Helper()
	for i, document := range documents {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		path := filepath.Join(parent, journalFileName)
		before := []byte(document)
		if document == validDocument || os.WriteFile(path, before, 0o600) != nil {
			t.Fatal("seed synthetic malformed journal")
		}
		view, readErr := readSettingsJournal(parent)
		if view != nil || !errors.Is(readErr, errInvalidSettingsJournal) {
			t.Fatalf("malformed case %d was not refused by read", i)
		}
		writeErr := commitSettingsRecord(parent, "lmstudio", map[string]*engineSettingsRecord{}, journalRecord("lmstudio", 11003, 11004))
		after, err := os.ReadFile(path)
		refused := errors.Is(writeErr, errInvalidSettingsJournal)
		if !refused || err != nil || !bytes.Equal(before, after) {
			t.Fatalf("malformed case %d: refused=%t preserved=%t", i, refused, err == nil && bytes.Equal(before, after))
		}
	}
}

func TestJournalMalformedPreserved(t *testing.T) {
	t.Run("null-document", func(t *testing.T) {
		requireMalformed(t, `null`)
	})
	t.Run("null-record", func(t *testing.T) {
		requireMalformed(t, `{"ollama":null}`)
	})
	t.Run("unknown-field", func(t *testing.T) {
		requireMalformed(t, edit(`"resume":false`, `"resume":false,"extra":1`), edit(`"nodeId":"node"`, `"nodeId":"node","extra":1`), edit(`"launchText":""`, `"launchText":"","extra":1`), edit(`"hash":"h"`, `"hash":"h","extra":1`))
	})
	t.Run("case-alias", func(t *testing.T) {
		requireMalformed(t, edit(`"resume"`, `"Resume"`), edit(`"nodeId"`, `"NodeID"`), edit(`"ollama":`, `"Ollama":`), edit(`"hash"`, `"HASH"`))
	})
	t.Run("duplicate-name", func(t *testing.T) {
		requireMalformed(t, edit(`"resume":false`, `"resume":true,"resume":false`), edit(`"nodeId":"node"`, `"nodeId":"node","nodeId":"node"`), edit(`"launchText":""`, `"launchText":"","launchText":""`), edit(`"a":{`, `"a":{"hash":"h","revision":1,"phase":"failed"},"a":{`), validDocument[:len(validDocument)-1]+","+validDocument[1:])
	})
	t.Run("engine-key", func(t *testing.T) {
		requireMalformed(t, edit(`"engine":"ollama"`, `"engine":"lmstudio"`), edit(`"engine":"ollama",`, ``), edit(`"ollama":`, `"other":`))
	})
	t.Run("phase", func(t *testing.T) {
		requireMalformed(t, edit(`"phase":"idle"`, `"phase":"done"`), edit(`"phase":"succeeded"`, `"phase":""`))
	})
	t.Run("missing-field", func(t *testing.T) {
		requireMalformed(t, edit(`"resume":false,`, ``), edit(`"explicit":false,`, ``), edit(`"previous":{"serverPort":0,"proxyPort":0,"launchText":""},`, ``), edit(`"nodeId":"node",`, ``), edit(`"revision":1,`, ``), edit(`"appliedRevision":1,`, ``), edit(`"serverPort":11001,`, ``), edit(`"proxyPort":11002,`, ``), edit(`,"launchText":""},"phase"`, `},"phase"`), edit(`,"launchText":""},"resume"`, `},"resume"`), edit(`"hash":"h",`, ``), edit(`"hash":"h","revision":1,`, `"hash":"h",`))
	})
	t.Run("null-scalar", func(t *testing.T) {
		requireMalformed(t, edit(`"resume":false`, `"resume":null`), edit(`"revision":1`, `"revision":null`), edit(`"nodeId":"node"`, `"nodeId":"node","error":null`), edit(`"launchText":""`, `"launchText":null`), edit(`"hash":"h"`, `"hash":null`))
	})
	t.Run("invalid-utf8", func(t *testing.T) {
		requireMalformed(t, edit(`"nodeId":"node"`, "\"nodeId\":\"\xff\""), edit(`"a":{`, "\"\xff\":{"))
	})
	t.Run("syntax-and-shape", func(t *testing.T) {
		requireMalformed(t, ``, `[]`, validDocument+` {}`, validDocument[:len(validDocument)-1], edit(`"revision":1`, `"revision":"1"`), edit(`"receipts":{"a":{"hash":"h","revision":1,"phase":"succeeded"}}`, `"receipts":[]`))
	})
	t.Run("absent-and-null-receipts-are-empty", func(t *testing.T) {
		for _, document := range []string{
			edit(`,"receipts":{"a":{"hash":"h","revision":1,"phase":"succeeded"}}`, ``),
			edit(`{"a":{"hash":"h","revision":1,"phase":"succeeded"}}`, `null`),
		} {
			parent, supported := journalFixture(t)
			if !supported {
				return
			}
			if os.WriteFile(filepath.Join(parent, journalFileName), []byte(document), 0o600) != nil {
				t.Fatal("seed synthetic journal")
			}
			record := readJournal(t, parent)["ollama"]
			if record == nil || record.Receipts == nil || len(record.Receipts) != 0 {
				t.Fatal("receipts were not an empty map")
			}
		}
	})
	t.Run("current-writer-document-is-accepted", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		// The same types and encoder that saveEngineSettingsLocked uses today.
		record := journalRecord("lmstudio", 11003, 11004)
		observe(record)
		record.Previous = record.Snapshot.Settings
		record.Snapshot.Error, record.Snapshot.RequestID = "apply failed", "a"
		record.Snapshot.Phase = "failed"
		record.Receipts["a"] = settingsReceipt{Hash: "h", Revision: 1, Phase: "failed"}
		data, err := json.Marshal(map[string]*engineSettingsRecord{"lmstudio": record})
		if err != nil {
			t.Fatal("encode current fixture")
		}
		seedJournal(t, parent, journalRecord("omlx", 11005, 11006))
		if os.WriteFile(filepath.Join(parent, journalFileName), data, 0o600) != nil {
			t.Fatal("seed current fixture")
		}
		view := readJournal(t, parent)
		if !reflect.DeepEqual(view["lmstudio"], record) {
			t.Fatal("current document did not round trip")
		}
		mustCommit(t, parent, "ollama", view, journalRecord("ollama", 11001, 11002))
		requireDocument(t, parent, map[string]*engineSettingsRecord{"lmstudio": record, "ollama": journalRecord("ollama", 11001, 11002)})
	})
}
