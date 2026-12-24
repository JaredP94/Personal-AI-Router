// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func journalOpBytes(t *testing.T, parent string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(parent, journalFileName))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal("read synthetic journal")
	}
	return data
}

func requireUnchanged(t *testing.T, parent string, before []byte) {
	t.Helper()
	after := journalOpBytes(t, parent)
	if !bytes.Equal(before, after) || (before == nil) != (after == nil) {
		t.Fatal("journal file changed")
	}
}

func writeJournalDocument(t *testing.T, parent, document string) {
	t.Helper()
	if os.WriteFile(filepath.Join(parent, journalFileName), []byte(document), 0o600) != nil {
		t.Fatal("seed synthetic journal")
	}
}

func TestJournalOpAttemptField(t *testing.T) {
	t.Run("stored-and-compared", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := journalRecord("ollama", 11001, 11002)
		record.Attempt = "a1"
		view := seedJournal(t, parent, record)
		if view["ollama"].Attempt != "a1" {
			t.Fatal("attempt was not stored")
		}
		stale := readJournal(t, parent)
		stale["ollama"].Attempt = "a2"
		next := readJournal(t, parent)["ollama"]
		next.Snapshot.Revision = 2
		requireRefused(t, parent, "ollama", stale, next, errSettingsConflict)
	})
	t.Run("legacy-loader-and-new-reader", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		writeJournalDocument(t, parent, edit(`"explicit":false`, `"explicit":false,"attempt":"a1"`))
		view, err := readSettingsJournal(parent)
		if err != nil || view["ollama"] == nil || view["ollama"].Attempt != "a1" {
			t.Fatal("new reader did not read the attempt")
		}
		b := &Broker{clusterDir: filepath.Join(parent, "cluster")}
		if err := b.loadEngineSettingsLocked(); err != nil || b.engineSettings["ollama"] == nil || b.engineSettings["ollama"].Attempt != "a1" {
			t.Fatal("broker loader did not read the attempt")
		}
		writeJournalDocument(t, parent, validDocument)
		if view, err := readSettingsJournal(parent); err != nil || view["ollama"] == nil || view["ollama"].Attempt != "" {
			t.Fatal("document without attempt was not accepted")
		}
	})
	t.Run("strict-refusals", func(t *testing.T) {
		requireMalformed(t,
			edit(`"explicit":false`, `"explicit":false,"attempt":null`),
			edit(`"explicit":false`, `"explicit":false,"attempt":"a","attempt":"b"`),
			edit(`"explicit":false`, `"explicit":false,"attempt":7`),
			edit(`"explicit":false`, `"explicit":false,"Attempt":"a"`))
	})
}

// bystander is another engine's record that no transition may touch.
func bystander() *engineSettingsRecord {
	r := journalRecord("omlx", 11005, 11006)
	r.Snapshot.Phase, r.Snapshot.RequestID = "succeeded", "other"
	r.Receipts["other"] = settingsReceipt{Hash: "hb", Revision: 1, Phase: "succeeded"}
	return r
}

func opStore(t *testing.T, records ...*engineSettingsRecord) (string, bool) {
	t.Helper()
	parent, supported := journalFixture(t)
	if !supported {
		return parent, false
	}
	for _, record := range append(records, bystander()) {
		mustCommit(t, parent, record.Snapshot.Engine, readJournal(t, parent), record)
	}
	return parent, true
}

// requireWorld compares the whole document, including the bystander.
func requireWorld(t *testing.T, parent string, records ...*engineSettingsRecord) {
	t.Helper()
	want := map[string]*engineSettingsRecord{"omlx": bystander()}
	for _, record := range records {
		want[record.Snapshot.Engine] = record
	}
	requireDocument(t, parent, want)
}

func requireResult(t *testing.T, got *engineSettingsRecord, err error, want *engineSettingsRecord) {
	t.Helper()
	if err != nil || got == nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("result: failed=%t present=%t", err != nil, got != nil)
	}
}

func requireNoEffect(t *testing.T, parent string, kind error, op func() (*engineSettingsRecord, error)) {
	t.Helper()
	before := journalOpBytes(t, parent)
	got, err := op()
	if !errors.Is(err, kind) || got != nil {
		t.Fatalf("refusal: matched=%t empty=%t", errors.Is(err, kind), got == nil)
	}
	requireUnchanged(t, parent, before)
}

var opConfig = settings.Config{ServerPort: 11001, ProxyPort: 11002, LaunchText: "one"}

func seeded() *engineSettingsRecord {
	r := journalRecord("ollama", 11001, 11002)
	r.Snapshot.Settings = opConfig
	return r
}

func TestJournalOpSeed(t *testing.T) {
	t.Run("creates-when-absent", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		got, err := seedSettings(parent, "node", "ollama", opConfig)
		requireResult(t, got, err, seeded())
		requireWorld(t, parent, seeded())
	})
	t.Run("creates-on-first-absence-of-file", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		got, err := seedSettings(parent, "node", "ollama", opConfig)
		requireResult(t, got, err, seeded())
		requireDocument(t, parent, map[string]*engineSettingsRecord{"ollama": seeded()})
	})
	t.Run("present-is-returned-unchanged", func(t *testing.T) {
		present := seeded()
		present.Snapshot.Phase, present.Explicit = "failed", true
		parent, supported := opStore(t, present)
		if !supported {
			return
		}
		before := journalOpBytes(t, parent)
		got, err := seedSettings(parent, "other-node", "ollama", settings.Config{ServerPort: 12001, ProxyPort: 12002})
		requireResult(t, got, err, present)
		requireUnchanged(t, parent, before)
	})
	t.Run("unknown-engine-refused", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		requireNoEffect(t, parent, errInvalidSettingsCandidate, func() (*engineSettingsRecord, error) {
			return seedSettings(parent, "node", "other", opConfig)
		})
	})
}

var opNext = settings.Config{ServerPort: 12001, ProxyPort: 12002, LaunchText: "two"}

// recordIn builds a stored record in one phase, with a finished receipt.
func recordIn(phase string) *engineSettingsRecord {
	r := seeded()
	r.Snapshot.Revision, r.Snapshot.AppliedRevision, r.Snapshot.Phase = 3, 3, phase
	r.Previous = settings.Config{ServerPort: 10001, ProxyPort: 10002, LaunchText: "zero"}
	r.Snapshot.RequestID, r.Explicit = "r0", true
	r.Receipts["r0"] = settingsReceipt{Hash: "h0", Revision: 3, Phase: "succeeded"}
	switch phase {
	case "applying":
		r.Snapshot.AppliedRevision, r.Attempt = 2, "a0"
		r.Receipts["r0"] = settingsReceipt{Hash: "h0", Revision: 3, Phase: "applying"}
	case "failed":
		r.Snapshot.AppliedRevision, r.Snapshot.Error = 2, "old failure"
		r.Snapshot.Settings = r.Previous
		r.Receipts["r0"] = settingsReceipt{Hash: "h0", Revision: 3, Phase: "failed"}
	}
	return r
}

func acceptOn(parent, id, hash string, expected uint64, config settings.Config, resume bool, attempt string) func() (*engineSettingsRecord, error) {
	return func() (*engineSettingsRecord, error) {
		return acceptSettings(parent, "ollama", id, hash, expected, config, resume, attempt)
	}
}

// acceptedFrom is the record expected after accepting opNext as request r1.
func acceptedFrom(from *engineSettingsRecord, resume bool) *engineSettingsRecord {
	r := recordIn("idle")
	r.Previous, r.Resume, r.Explicit = from.Snapshot.Settings, resume, true
	r.Snapshot.Settings, r.Snapshot.Revision, r.Snapshot.AppliedRevision = opNext, from.Snapshot.Revision+1, from.Snapshot.AppliedRevision
	r.Snapshot.RequestID, r.Snapshot.Phase, r.Snapshot.Error = "r1", "applying", ""
	r.Receipts = map[string]settingsReceipt{"r1": {Hash: "h1", Revision: from.Snapshot.Revision + 1, Phase: "applying"}}
	for id, receipt := range from.Receipts {
		r.Receipts[id] = receipt
	}
	r.Attempt = "a1"
	return r
}

func TestJournalOpAccept(t *testing.T) {
	for name, from := range map[string]func() *engineSettingsRecord{
		"idle":      func() *engineSettingsRecord { return recordIn("idle") },
		"succeeded": func() *engineSettingsRecord { return recordIn("succeeded") },
		"failed":    func() *engineSettingsRecord { return recordIn("failed") },
		"failed-under-recovery": func() *engineSettingsRecord {
			r := recordIn("failed")
			r.Attempt = "a0"
			return r
		},
	} {
		t.Run("new-settings-from-"+name, func(t *testing.T) {
			parent, supported := opStore(t, from())
			if !supported {
				return
			}
			got, err := acceptOn(parent, "r1", "h1", 3, opNext, false, "a1")()
			requireResult(t, got, err, acceptedFrom(from(), false))
			requireWorld(t, parent, acceptedFrom(from(), false))
		})
	}
	for name, resume := range map[string][2]bool{"resume-old": {true, false}, "resume-new": {false, true}, "resume-none": {false, false}} {
		t.Run(name, func(t *testing.T) {
			from := recordIn("idle")
			from.Resume = resume[0]
			parent, supported := opStore(t, from)
			if !supported {
				return
			}
			got, err := acceptOn(parent, "r1", "h1", 3, opNext, resume[1], "a1")()
			requireResult(t, got, err, acceptedFrom(from, resume[0] || resume[1]))
		})
	}
	t.Run("failed-with-equal-settings-applies-again", func(t *testing.T) {
		from := recordIn("failed")
		parent, supported := opStore(t, from)
		if !supported {
			return
		}
		want := acceptedFrom(from, false)
		want.Snapshot.Settings = from.Snapshot.Settings
		got, err := acceptOn(parent, "r1", "h1", 3, from.Snapshot.Settings, false, "a1")()
		requireResult(t, got, err, want)
		requireWorld(t, parent, want)
	})
	for _, phase := range []string{"idle", "succeeded"} {
		t.Run("no-change-from-"+phase, func(t *testing.T) {
			from := recordIn(phase)
			from.Explicit, from.Attempt = false, "kept"
			parent, supported := opStore(t, from)
			if !supported {
				return
			}
			want := recordIn(phase)
			want.Explicit, want.Attempt = false, "kept"
			want.Snapshot.Phase, want.Snapshot.RequestID = "succeeded", "r1"
			want.Receipts["r1"] = settingsReceipt{Hash: "h1", Revision: 3, Phase: "succeeded"}
			got, err := acceptOn(parent, "r1", "h1", 3, from.Snapshot.Settings, true, "a1")()
			requireResult(t, got, err, want)
			requireWorld(t, parent, want)
		})
	}
	for _, phase := range []string{"idle", "succeeded", "applying", "failed"} {
		t.Run("known-request-writes-nothing-from-"+phase, func(t *testing.T) {
			from := recordIn(phase)
			parent, supported := opStore(t, from)
			if !supported {
				return
			}
			before := journalOpBytes(t, parent)
			got, err := acceptOn(parent, "r0", "h0", 99, opNext, true, "a1")()
			requireResult(t, got, err, from)
			requireUnchanged(t, parent, before)
			requireNoEffect(t, parent, errInvalidSettingsCandidate, acceptOn(parent, "r0", "other", 3, opNext, false, "a1"))
			_, err = acceptOn(parent, "r0", "other", 3, opNext, false, "a1")()
			if err == nil || err.Error() != "request identifier was already used for different settings" {
				t.Fatal("reuse did not keep the current text")
			}
		})
	}
	t.Run("refused", func(t *testing.T) {
		for name, c := range map[string]struct {
			from     *engineSettingsRecord
			kind     error
			id       string
			expected uint64
			config   settings.Config
			attempt  string
		}{
			"no-record":          {nil, errSettingsConflict, "r1", 0, opNext, "a1"},
			"older-revision":     {recordIn("idle"), errSettingsConflict, "r1", 2, opNext, "a1"},
			"newer-revision":     {recordIn("idle"), errSettingsConflict, "r1", 4, opNext, "a1"},
			"applying":           {recordIn("applying"), errSettingsConflict, "r1", 3, opNext, "a1"},
			"applying-unchanged": {recordIn("applying"), errSettingsConflict, "r1", 3, opConfig, "a1"},
			"empty-request":      {recordIn("idle"), errInvalidSettingsCandidate, "", 3, opNext, "a1"},
			"empty-attempt":      {recordIn("idle"), errInvalidSettingsCandidate, "r1", 3, opNext, ""},
			"reserved-port":      {recordIn("idle"), errSettingsConflict, "r1", 3, settings.Config{ServerPort: 12001, ProxyPort: 11006}, "a1"},
		} {
			t.Run(name, func(t *testing.T) {
				var records []*engineSettingsRecord
				if c.from != nil {
					records = append(records, c.from)
				}
				parent, supported := opStore(t, records...)
				if !supported {
					return
				}
				requireNoEffect(t, parent, c.kind, acceptOn(parent, c.id, "h1", c.expected, c.config, false, c.attempt))
			})
		}
	})
	t.Run("receipt-limit-keeps-the-running-request", func(t *testing.T) {
		from := recordIn("idle")
		for i := 2; i <= 257; i++ {
			from.Receipts[receiptID(i)] = settingsReceipt{Hash: "h", Revision: 100, Phase: "succeeded"}
		}
		parent, supported := opStore(t, from)
		if !supported {
			return
		}
		// Accepted r1 gets Revision 4 (lowest among remaining after r0 at 3 is pruned).
		got, err := acceptOn(parent, "r1", "h1", 3, opNext, false, "a1")()
		if err != nil || got == nil || len(got.Receipts) != 256 || got.Receipts["r1"].Phase != "applying" {
			t.Fatal("running receipt did not survive the limit")
		}
		if _, kept := got.Receipts["r0"]; kept {
			t.Fatal("oldest receipt was not pruned")
		}
	})
}

func TestJournalOpAdmit(t *testing.T) {
	admitOn := func(parent, attempt string) func() (*engineSettingsRecord, error) {
		return func() (*engineSettingsRecord, error) { return admitAttempt(parent, "ollama", attempt) }
	}
	t.Run("current-attempt", func(t *testing.T) {
		parent, supported := opStore(t, recordIn("applying"))
		if !supported {
			return
		}
		before := journalOpBytes(t, parent)
		got, err := admitOn(parent, "a0")()
		requireResult(t, got, err, recordIn("applying"))
		requireUnchanged(t, parent, before)
	})
	for name, c := range map[string]struct {
		phase, attempt, given string
	}{
		"no-record":       {"", "", "a0"},
		"other-attempt":   {"applying", "a0", "a1"},
		"empty-attempt":   {"applying", "a0", ""},
		"record-has-none": {"applying", "", ""},
		"idle":            {"idle", "a0", "a0"},
		"succeeded":       {"succeeded", "a0", "a0"},
		"failed":          {"failed", "a0", "a0"},
	} {
		t.Run(name, func(t *testing.T) {
			var records []*engineSettingsRecord
			if c.phase != "" {
				r := recordIn(c.phase)
				r.Attempt = c.attempt
				records = append(records, r)
			}
			parent, supported := opStore(t, records...)
			if !supported {
				return
			}
			requireNoEffect(t, parent, errSettingsConflict, admitOn(parent, c.given))
		})
	}
}

func reclaimOn(parent string, baseline *engineSettingsRecord, attempt string) func() (*engineSettingsRecord, error) {
	return func() (*engineSettingsRecord, error) { return reclaimAttempt(parent, "ollama", baseline, attempt) }
}

func TestJournalOpReclaim(t *testing.T) {
	for _, phase := range []string{"applying", "failed"} {
		t.Run("writes-only-attempt-and-resume-from-"+phase, func(t *testing.T) {
			from := recordIn(phase)
			from.Resume = true
			parent, supported := opStore(t, from)
			if !supported {
				return
			}
			want := recordIn(phase)
			want.Attempt = "a2"
			got, err := reclaimOn(parent, readJournal(t, parent)["ollama"], "a2")()
			requireResult(t, got, err, want)
			requireWorld(t, parent, want)
		})
	}
	for _, phase := range []string{"idle", "succeeded"} {
		t.Run("refused-from-"+phase, func(t *testing.T) {
			parent, supported := opStore(t, recordIn(phase))
			if !supported {
				return
			}
			requireNoEffect(t, parent, errSettingsConflict, reclaimOn(parent, recordIn(phase), "a2"))
		})
	}
	for name, change := range map[string]func(r *engineSettingsRecord){
		"attempt":  func(r *engineSettingsRecord) { r.Attempt = "a9" },
		"revision": func(r *engineSettingsRecord) { r.Snapshot.Revision = 2 },
		"settings": func(r *engineSettingsRecord) { r.Snapshot.Settings.LaunchText = "three" },
		"receipts": func(r *engineSettingsRecord) { r.Receipts = map[string]settingsReceipt{} },
	} {
		t.Run("stale-baseline-"+name, func(t *testing.T) {
			parent, supported := opStore(t, recordIn("applying"))
			if !supported {
				return
			}
			stale := recordIn("applying")
			change(stale)
			requireNoEffect(t, parent, errSettingsConflict, reclaimOn(parent, stale, "a2"))
		})
	}
	t.Run("observed-facts-do-not-make-it-stale", func(t *testing.T) {
		parent, supported := opStore(t, recordIn("applying"))
		if !supported {
			return
		}
		stale := recordIn("applying")
		observe(stale)
		want := recordIn("applying")
		want.Attempt = "a2"
		got, err := reclaimOn(parent, stale, "a2")()
		requireResult(t, got, err, want)
	})
	for name, c := range map[string]struct {
		baseline *engineSettingsRecord
		present  bool
		kind     error
		attempt  string
	}{
		"no-record":     {recordIn("applying"), false, errSettingsConflict, "a2"},
		"no-baseline":   {nil, true, errSettingsConflict, "a2"},
		"empty-attempt": {recordIn("applying"), true, errInvalidSettingsCandidate, ""},
		"same-attempt":  {recordIn("applying"), true, errInvalidSettingsCandidate, "a0"},
	} {
		t.Run(name, func(t *testing.T) {
			var records []*engineSettingsRecord
			if c.present {
				records = append(records, recordIn("applying"))
			}
			parent, supported := opStore(t, records...)
			if !supported {
				return
			}
			requireNoEffect(t, parent, c.kind, reclaimOn(parent, c.baseline, c.attempt))
		})
	}
	t.Run("two-from-one-baseline-exactly-one-wins", func(t *testing.T) {
		parent, supported := opStore(t, recordIn("applying"))
		if !supported {
			return
		}
		first, second := readJournal(t, parent)["ollama"], readJournal(t, parent)["ollama"]
		want := recordIn("applying")
		want.Attempt = "a2"
		got, err := reclaimOn(parent, first, "a2")()
		requireResult(t, got, err, want)
		requireNoEffect(t, parent, errSettingsConflict, reclaimOn(parent, second, "a3"))
		requireWorld(t, parent, want)
	})
}

const restoredText = "Settings could not be applied; previous settings were restored."

func settleOn(parent, attempt, failure string) func() (*engineSettingsRecord, error) {
	return func() (*engineSettingsRecord, error) { return settleAttempt(parent, "ollama", attempt, failure) }
}

// underAttempt is a record in one of the two settleable phases.
func underAttempt(phase string) *engineSettingsRecord {
	r := recordIn(phase)
	r.Attempt, r.Resume = "a0", true
	return r
}

func settledFrom(phase, failure string) *engineSettingsRecord {
	r := recordIn(phase)
	r.Attempt, r.Resume = "", false
	switch {
	case phase == "applying" && failure == "":
		r.Snapshot.Phase, r.Snapshot.AppliedRevision, r.Snapshot.Error = "succeeded", 3, ""
		r.Receipts["r0"] = settingsReceipt{Hash: "h0", Revision: 3, Phase: "succeeded"}
	case phase == "applying":
		r.Snapshot.Phase, r.Snapshot.Error, r.Snapshot.Settings = "failed", failure, r.Previous
		r.Receipts["r0"] = settingsReceipt{Hash: "h0", Revision: 3, Phase: "failed"}
	case failure == "":
		r.Snapshot.Error = restoredText
	default:
		r.Snapshot.Error = failure
	}
	return r
}

func TestJournalOpSettle(t *testing.T) {
	for _, phase := range []string{"applying", "failed"} {
		for name, failure := range map[string]string{"success": "", "failure": "new failure"} {
			t.Run(phase+"-"+name, func(t *testing.T) {
				from := underAttempt(phase)
				parent, supported := opStore(t, from)
				if !supported {
					return
				}
				got, err := settleOn(parent, "a0", failure)()
				requireResult(t, got, err, settledFrom(phase, failure))
				requireWorld(t, parent, settledFrom(phase, failure))
				requireNoEffect(t, parent, errSettingsConflict, settleOn(parent, "a0", failure))
			})
		}
	}
	for name, c := range map[string]struct {
		phase, attempt, given string
	}{
		"no-record":       {"", "", "a0"},
		"other-attempt":   {"applying", "a0", "a1"},
		"other-on-failed": {"failed", "a0", "a1"},
		"empty-attempt":   {"applying", "a0", ""},
		"record-has-none": {"failed", "", ""},
		"idle":            {"idle", "a0", "a0"},
		"succeeded":       {"succeeded", "a0", "a0"},
	} {
		t.Run("refused-"+name, func(t *testing.T) {
			var records []*engineSettingsRecord
			if c.phase != "" {
				r := recordIn(c.phase)
				r.Attempt = c.attempt
				records = append(records, r)
			}
			parent, supported := opStore(t, records...)
			if !supported {
				return
			}
			requireNoEffect(t, parent, errSettingsConflict, settleOn(parent, c.given, ""))
			requireNoEffect(t, parent, errSettingsConflict, settleOn(parent, c.given, "new failure"))
		})
	}
	t.Run("running-receipt-survives-the-limit", func(t *testing.T) {
		from := underAttempt("applying")
		// r0 is the running receipt at revision 3 (lowest in the map); start above 256.
		for i := 1; i <= 256; i++ {
			from.Receipts[receiptID(i)] = settingsReceipt{Hash: "h", Revision: 100, Phase: "succeeded"}
		}
		parent, supported := opStore(t, from)
		if !supported {
			return
		}
		got, err := settleOn(parent, "a0", "")()
		if err != nil || got == nil || len(got.Receipts) != 256 || got.Receipts["r0"].Phase != "succeeded" {
			t.Fatal("running receipt did not survive the limit")
		}
	})
}

// run fails the test on a refused transition and returns the stored record.
func run(t *testing.T, op func() (*engineSettingsRecord, error)) *engineSettingsRecord {
	t.Helper()
	record, err := op()
	if err != nil || record == nil {
		t.Fatal("transition refused")
	}
	return record
}

func TestJournalOpSequence(t *testing.T) {
	for name, failure := range map[string]string{"success": "", "failure": "new failure"} {
		t.Run("accept-admit-settle-"+name, func(t *testing.T) {
			parent, supported := opStore(t, recordIn("idle"))
			if !supported {
				return
			}
			run(t, acceptOn(parent, "r1", "h1", 3, opNext, true, "a1"))
			run(t, func() (*engineSettingsRecord, error) { return admitAttempt(parent, "ollama", "a1") })
			got := run(t, settleOn(parent, "a1", failure))
			want := "succeeded"
			if failure != "" {
				want = "failed"
			}
			if got.Snapshot.Phase != want || got.Receipts["r1"].Phase != want || got.Attempt != "" || got.Resume {
				t.Fatal("sequence did not end as expected")
			}
		})
	}
	t.Run("accept-crash-reclaim-settle", func(t *testing.T) {
		parent, supported := opStore(t, recordIn("idle"))
		if !supported {
			return
		}
		run(t, acceptOn(parent, "r1", "h1", 3, opNext, true, "a1"))
		run(t, reclaimOn(parent, readJournal(t, parent)["ollama"], "a2"))
		run(t, func() (*engineSettingsRecord, error) { return admitAttempt(parent, "ollama", "a2") })
		got := run(t, settleOn(parent, "a2", ""))
		if got.Snapshot.Phase != "succeeded" || got.Receipts["r1"].Phase != "succeeded" || got.Snapshot.Settings != opNext {
			t.Fatal("reclaimed operation did not succeed")
		}
	})
	t.Run("failed-reclaim-settle-never-becomes-succeeded", func(t *testing.T) {
		parent, supported := opStore(t, recordIn("failed"))
		if !supported {
			return
		}
		run(t, reclaimOn(parent, readJournal(t, parent)["ollama"], "a2"))
		got := run(t, settleOn(parent, "a2", ""))
		if got.Snapshot.Phase != "failed" || got.Receipts["r0"].Phase != "failed" {
			t.Fatal("failed receipt changed")
		}
	})
	for _, name := range []string{"old-first", "new-first"} {
		t.Run("overtaken-"+name, func(t *testing.T) {
			parent, supported := opStore(t, recordIn("idle"))
			if !supported {
				return
			}
			run(t, acceptOn(parent, "r1", "h1", 3, opNext, false, "a1"))
			run(t, reclaimOn(parent, readJournal(t, parent)["ollama"], "a2"))
			oldRefused := func() {
				requireNoEffect(t, parent, errSettingsConflict, func() (*engineSettingsRecord, error) { return admitAttempt(parent, "ollama", "a1") })
				requireNoEffect(t, parent, errSettingsConflict, settleOn(parent, "a1", ""))
				requireNoEffect(t, parent, errSettingsConflict, settleOn(parent, "a1", "old"))
			}
			if name == "old-first" {
				oldRefused()
				run(t, settleOn(parent, "a2", ""))
			} else {
				run(t, settleOn(parent, "a2", ""))
				oldRefused()
			}
		})
	}
	t.Run("accept-over-a-recovery-refuses-its-settle", func(t *testing.T) {
		parent, supported := opStore(t, recordIn("failed"))
		if !supported {
			return
		}
		run(t, reclaimOn(parent, readJournal(t, parent)["ollama"], "a2"))
		run(t, acceptOn(parent, "r1", "h1", 3, opNext, false, "a3"))
		requireNoEffect(t, parent, errSettingsConflict, settleOn(parent, "a2", ""))
	})
}

func portOn(parent string, baseline *engineSettingsRecord, port int) func() (*engineSettingsRecord, error) {
	return func() (*engineSettingsRecord, error) { return commitLegacyPort(parent, "ollama", baseline, port) }
}

func TestJournalOpLegacyPort(t *testing.T) {
	for _, phase := range []string{"idle", "succeeded", "failed"} {
		t.Run("changes-server-port-from-"+phase, func(t *testing.T) {
			parent, supported := opStore(t, recordIn(phase))
			if !supported {
				return
			}
			want := recordIn(phase)
			want.Snapshot.Settings.ServerPort, want.Snapshot.Revision = 13001, 4
			if phase == "failed" {
				want.Previous.ServerPort = 13001
			} else {
				want.Snapshot.AppliedRevision = 4
			}
			got, err := portOn(parent, recordIn(phase), 13001)()
			requireResult(t, got, err, want)
			requireWorld(t, parent, want)
		})
		t.Run("same-port-writes-nothing-from-"+phase, func(t *testing.T) {
			parent, supported := opStore(t, recordIn(phase))
			if !supported {
				return
			}
			before := journalOpBytes(t, parent)
			got, err := portOn(parent, recordIn(phase), recordIn(phase).Snapshot.Settings.ServerPort)()
			requireResult(t, got, err, recordIn(phase))
			requireUnchanged(t, parent, before)
		})
		for name, port := range map[string]int{"reserved-server": 11005, "reserved-proxy": 11006} {
			t.Run(name+"-from-"+phase, func(t *testing.T) {
				parent, supported := opStore(t, recordIn(phase))
				if !supported {
					return
				}
				requireNoEffect(t, parent, errSettingsConflict, portOn(parent, recordIn(phase), port))
			})
		}
		t.Run("attempt-refused-from-"+phase, func(t *testing.T) {
			from := recordIn(phase)
			from.Attempt = "a0"
			parent, supported := opStore(t, from)
			if !supported {
				return
			}
			requireNoEffect(t, parent, errSettingsConflict, portOn(parent, readJournal(t, parent)["ollama"], 13001))
		})
	}
	stale := recordIn("idle")
	stale.Snapshot.Revision = 2
	for name, c := range map[string]struct {
		from, baseline *engineSettingsRecord
		kind           error
		port           int
	}{
		"applying":    {recordIn("applying"), recordIn("applying"), errSettingsConflict, 13001},
		"stale":       {recordIn("idle"), stale, errSettingsConflict, 13001},
		"no-baseline": {recordIn("idle"), nil, errSettingsConflict, 13001},
		"no-record":   {nil, recordIn("idle"), errSettingsConflict, 13001},
		"port-zero":   {recordIn("idle"), recordIn("idle"), errInvalidSettingsCandidate, 0},
		"port-low":    {recordIn("idle"), recordIn("idle"), errInvalidSettingsCandidate, -1},
		"port-high":   {recordIn("idle"), recordIn("idle"), errInvalidSettingsCandidate, 65536},
		"own-proxy":   {recordIn("idle"), recordIn("idle"), errInvalidSettingsCandidate, 11002},
	} {
		t.Run("refused-"+name, func(t *testing.T) {
			var records []*engineSettingsRecord
			if c.from != nil {
				records = append(records, c.from)
			}
			parent, supported := opStore(t, records...)
			if !supported {
				return
			}
			requireNoEffect(t, parent, c.kind, portOn(parent, c.baseline, c.port))
		})
	}
}

func TestJournalOpProject(t *testing.T) {
	observed := settings.LaunchState{Engine: "ollama", ServerPort: 14001, EffectivePort: 14002, LaunchText: "observed",
		Running: true, Adopted: true, Editable: true, Reason: "launch reason", Format: "args"}
	for name, c := range map[string]struct {
		phase           string
		editable, ready bool
		wantEditable    bool
		wantReason      string
	}{
		"ready":                  {"idle", true, true, true, "launch reason"},
		"launch-not-editable":    {"succeeded", false, true, false, "launch reason"},
		"proxy-not-ready":        {"idle", true, false, false, "The proxy service is unavailable."},
		"applying":               {"applying", true, true, false, "Settings are being applied."},
		"applying-without-proxy": {"applying", true, false, false, "Settings are being applied."},
		"failed":                 {"failed", true, true, true, "launch reason"},
	} {
		t.Run(name, func(t *testing.T) {
			record, launch := recordIn(c.phase), observed
			launch.Editable = c.editable
			want := recordIn(c.phase).Snapshot
			want.EffectiveServerPort, want.EffectiveProxyPort = 14002, 14003
			want.Running, want.Adopted, want.Format = true, true, "args"
			want.Editable, want.Reason = c.wantEditable, c.wantReason
			if got := projectSettings(record, launch, c.ready, 14003); got != want {
				t.Fatalf("projection differs: settings=%t revision=%t editable=%t reason=%t",
					got.Settings == want.Settings, got.Revision == want.Revision, got.Editable == want.Editable, got.Reason == want.Reason)
			}
			if !reflect.DeepEqual(record, recordIn(c.phase)) {
				t.Fatal("projection changed the record")
			}
		})
	}
}

const journalOpRole = "journal-op-process"

// startOpChild re-executes this test binary as a second broker process.
func startOpChild(t *testing.T, ctx context.Context, role, parent string) *journalChild {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal("locate current test binary")
	}
	c := &journalChild{stderr: &boundedStderr{}}
	c.cmd = exec.CommandContext(ctx, exe, "-test.run=^TestJournalOpProcess$", "-test.timeout=18s", "--", journalOpRole, role, parent)
	c.cmd.Stderr = c.stderr
	c.cmd.WaitDelay = time.Second
	if c.in, err = c.cmd.StdinPipe(); err != nil {
		t.Fatal("open child command pipe")
	}
	if c.out, err = c.cmd.StdoutPipe(); err != nil {
		t.Fatal("open child acknowledgement pipe")
	}
	if err := c.cmd.Start(); err != nil {
		t.Fatal("start synthetic child")
	}
	t.Cleanup(func() {
		if !c.waited {
			_ = c.cmd.Process.Kill()
			_ = c.cmd.Wait()
		}
	})
	return c
}

func childAck(t *testing.T, ack string) {
	t.Helper()
	if _, err := io.WriteString(os.Stdout, ack); err != nil {
		t.Fatal("acknowledge parent")
	}
}

func childAwait(t *testing.T) {
	t.Helper()
	var got [1]byte
	if _, err := io.ReadFull(os.Stdin, got[:]); err != nil || got[0] != 'C' {
		t.Fatal("missing parent signal")
	}
}

func runOpChild(t *testing.T, role, parent string) {
	switch role {
	case "overtaken":
		run(t, acceptOn(parent, "r1", "h1", 3, opNext, false, "a1"))
		childAck(t, "A")
		childAwait(t)
		before := journalOpBytes(t, parent)
		if _, err := admitAttempt(parent, "ollama", "a1"); !errors.Is(err, errSettingsConflict) {
			t.Fatal("overtaken attempt was admitted")
		}
		if _, err := settleAttempt(parent, "ollama", "a1", ""); !errors.Is(err, errSettingsConflict) {
			t.Fatal("overtaken attempt was settled")
		}
		record := run(t, acceptOn(parent, "r1", "h1", 3, opNext, false, "a3"))
		if record.Receipts["r1"].Phase != "failed" {
			t.Fatal("receipt is not the winners result")
		}
		requireUnchanged(t, parent, before)
		childAck(t, "D")
	case "accept-ollama", "accept-lmstudio":
		engine := role[len("accept-"):]
		record := readJournal(t, parent)[engine]
		childAck(t, "V")
		childAwait(t)
		config := settings.Config{ServerPort: record.Snapshot.Settings.ServerPort, ProxyPort: record.Snapshot.Settings.ProxyPort, LaunchText: engine}
		// The other child may hold the store; the store itself retries.
		if _, err := acceptSettings(parent, engine, "r-"+engine, "h", record.Snapshot.Revision, config, false, "a-"+engine); err != nil {
			t.Fatal("accept refused")
		}
		childAck(t, "D")
	case "seed":
		got, err := seedSettings(parent, "node", "ollama", opConfig)
		if !errors.Is(err, enginecoord.ErrBusy) || got != nil {
			t.Fatal("held store was not reported busy")
		}
		childAck(t, "B")
	default:
		t.Fatal("unknown role")
	}
}

func TestJournalOpProcess(t *testing.T) {
	// Only this test binary is re-executed, with a single selected test.
	if args := os.Args; len(args) >= 4 && args[len(args)-4] == "--" && args[len(args)-3] == journalOpRole {
		runOpChild(t, args[len(args)-2], args[len(args)-1])
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()
	t.Run("overtaken-process-cannot-admit-or-settle", func(t *testing.T) {
		parent, supported := opStore(t, recordIn("idle"))
		if !supported {
			return
		}
		a := startOpChild(t, ctx, "overtaken", parent)
		a.expect(t, 'A')
		run(t, reclaimOn(parent, readJournal(t, parent)["ollama"], "a2"))
		run(t, func() (*engineSettingsRecord, error) { return admitAttempt(parent, "ollama", "a2") })
		run(t, settleOn(parent, "a2", "winner failure"))
		a.signal(t, "C")
		a.expect(t, 'D')
		a.finish(t)
	})
	t.Run("killed-after-accept-is-reclaimed", func(t *testing.T) {
		parent, supported := opStore(t, recordIn("idle"))
		if !supported {
			return
		}
		a := startOpChild(t, ctx, "overtaken", parent)
		a.expect(t, 'A')
		if err := a.cmd.Process.Kill(); err != nil {
			t.Fatal("kill synthetic child")
		}
		_ = a.cmd.Wait()
		a.waited = true
		run(t, reclaimOn(parent, readJournal(t, parent)["ollama"], "a2"))
		got := run(t, settleOn(parent, "a2", ""))
		if got.Snapshot.Phase != "succeeded" || got.Receipts["r1"].Phase != "succeeded" {
			t.Fatal("reclaimed operation did not succeed")
		}
	})
	t.Run("different-engines-both-survive", func(t *testing.T) {
		lm := journalRecord("lmstudio", 11003, 11004)
		parent, supported := opStore(t, recordIn("idle"), lm)
		if !supported {
			return
		}
		a, b := startOpChild(t, ctx, "accept-ollama", parent), startOpChild(t, ctx, "accept-lmstudio", parent)
		a.expect(t, 'V')
		b.expect(t, 'V')
		a.signal(t, "C")
		b.signal(t, "C")
		a.expect(t, 'D')
		b.expect(t, 'D')
		a.finish(t)
		b.finish(t)
		view := readJournal(t, parent)
		for _, engine := range []string{"ollama", "lmstudio"} {
			record := view[engine]
			if record == nil || record.Attempt != "a-"+engine || record.Snapshot.Settings.LaunchText != engine || record.Snapshot.Phase != "applying" {
				t.Fatal("a record was lost")
			}
		}
		if !reflect.DeepEqual(view["omlx"], bystander()) {
			t.Fatal("bystander changed")
		}
	})
	t.Run("seed-while-store-held", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		lock, err := enginecoord.TryLock(parent, enginecoord.SettingsJournal)
		if err != nil {
			t.Fatal("hold synthetic store")
		}
		defer lock.Close()
		before := journalOpBytes(t, parent)
		b := startOpChild(t, ctx, "seed", parent)
		b.expect(t, 'B')
		b.finish(t)
		requireUnchanged(t, parent, before)
	})
}
