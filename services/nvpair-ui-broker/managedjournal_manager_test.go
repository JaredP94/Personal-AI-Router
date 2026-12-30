// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

const runningManagedEngine = "lmstudio"

// TestManagedMoveCLI runs only inside this test's synthetic CLI process.
func TestManagedMoveCLI(t *testing.T) {
	endpoint := os.Getenv("PAIR_MANAGED_MOVE_FIXTURE")
	if endpoint == "" || len(os.Args) < 5 || os.Args[2] != "--" || os.Args[3] != "server" {
		return
	}
	action := os.Args[4]
	for i := 5; i+1 < len(os.Args); i++ {
		if os.Args[i] == "--port" {
			action += "/" + os.Args[i+1]
			break
		}
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Post(endpoint+"/"+action, "", nil)
	if err != nil {
		t.Fatal("fixture CLI request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatal("fixture CLI effect failed")
	}
}

type managedMoveListener struct {
	starts, stops atomic.Int32
	live          atomic.Pointer[http.Server]
	beforeStop    func() bool
}

func (m *managedMoveListener) close() {
	if old := m.live.Swap(nil); old != nil {
		_ = old.Close()
	}
}

func (m *managedMoveListener) listen(port int) bool {
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/models" {
			_, _ = w.Write([]byte(`{"models":[]}`))
		} else {
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		}
	})}
	m.live.Store(server)
	go func() { _ = server.Serve(ln) }()
	return true
}

func managedMoveCLI(t *testing.T, port int, running bool) *managedMoveListener {
	t.Helper()
	return managedMoveCLIWithStop(t, port, running, nil)
}

func managedMoveCLIWithStop(t *testing.T, port int, running bool, beforeStop func() bool) *managedMoveListener {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(os.Getenv("HOME"), ".lmstudio", "bin", "lms")
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil || os.WriteFile(path,
		[]byte("#!/bin/sh\nexec \"$PAIR_MANAGED_MOVE_TEST\" -test.run=^TestManagedMoveCLI$ -- \"$@\"\n"), 0o700) != nil {
		t.Fatal("install fixture CLI")
	}
	m := &managedMoveListener{beforeStop: beforeStop}
	t.Cleanup(m.close)
	if running && !m.listen(port) {
		t.Fatal("could not bind the test engine source")
	}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stop" {
			m.stops.Add(1)
			if m.beforeStop != nil && !m.beforeStop() {
				w.WriteHeader(http.StatusConflict)
				return
			}
			m.close()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		port, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/start/"))
		m.starts.Add(1)
		if err != nil || !m.listen(port) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(control.Close)
	t.Setenv("PAIR_MANAGED_MOVE_FIXTURE", control.URL)
	t.Setenv("PAIR_MANAGED_MOVE_TEST", self)
	return m
}

func managedMoveManagerBinary(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("synthetic command-mode engine uses a Unix shell")
	}
	resetTeardownClock()
	t.Cleanup(resetTeardownClock)
	binary := filepath.Join(t.TempDir(), "engine-manager")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
	cmd.Dir = "../nvpair-engine-manager"
	if err := cmd.Run(); err != nil {
		t.Fatalf("build the real engine manager: %v", err)
	}
	return binary
}

func managedMoveRealManager(t *testing.T, binary string, b *Broker, intercept func(settings.Relay) bool) *rpcWorker {
	t.Helper()
	worker, err := startRPCWorker("engine-manager", binary, []string{"--loaded-poll-interval=0"}, func(method string, raw json.RawMessage) {
		var relay settings.Relay
		if method == "engine:settings-request" && json.Unmarshal(raw, &relay) == nil && intercept != nil && intercept(relay) {
			return
		}
		if method == "engine:settings-request" || method == "engine:settings-cancel" {
			b.forwardEngineNotification(method, raw)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	b.setEngineMgr(worker)
	t.Cleanup(func() {
		_ = worker.stdin.Close()
		_ = worker.cmd.Process.Kill()
		select {
		case <-worker.done:
		case <-time.After(5 * time.Second):
			t.Error("fixture manager did not exit")
		}
	})
	return worker
}

func managedMoveOverride(t *testing.T, engine string) string {
	t.Helper()
	dir, err := appdir.Path("engines")
	if err != nil || os.MkdirAll(dir, 0o700) != nil {
		t.Fatal("create fixture override directory")
	}
	return filepath.Join(dir, engine+".json")
}

func writeManagedMoveOverride(path, engine string, port int) error {
	return os.WriteFile(path, fmt.Appendf(nil, `{"engine":%q,"runtime":{"port":%d}}`, engine, port), 0o600)
}

func assertManagedResolveDidNotWrite(t *testing.T, path string, before []byte, stat os.FileInfo) {
	t.Helper()
	after, err := os.ReadFile(path)
	newStat, statErr := os.Stat(path)
	if err != nil || statErr != nil || !bytes.Equal(before, after) || !os.SameFile(stat, newStat) || !stat.ModTime().Equal(newStat.ModTime()) {
		t.Error("resolve modified the saved override")
	}
}

func TestPrepareStartResolvesOrRefusesWithRealManager(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, name := range []string{"source", "target", "third", "damaged", "no-file", "no-manager", "unreadable-journal"} {
		t.Run(name, func(t *testing.T) {
			const engine = "ollama"
			isolateOllamaHostTestConfig(t)
			parent, ok := opStore(t)
			if !ok {
				return
			}
			b := &Broker{clusterDir: filepath.Join(parent, "cluster")}
			writeJournalDocument(t, parent, managedDocument)
			path := managedMoveOverride(t, engine)
			if name != "no-file" {
				port := managedSource
				switch name {
				case "target":
					port = managedTarget
				case "third":
					port = 11007
				}
				if err := writeManagedMoveOverride(path, engine, port); err != nil {
					t.Fatal(err)
				}
				if name == "damaged" && os.WriteFile(path, []byte(`{`), 0o600) != nil {
					t.Fatal("damage the fixture override")
				}
			}
			if name != "no-manager" {
				managedMoveRealManager(t, binary, b, nil)
			}
			if name == "unreadable-journal" {
				writeJournalDocument(t, parent, `{`)
			}
			before := journalOpBytes(t, parent)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			grant, err := b.prepareEngineStart(ctx, engine, "")
			if ctx.Err() != nil {
				t.Fatal("prepare-start exhausted its deadline")
			}
			switch name {
			case "source", "target":
				want := managedSource
				if name == "target" {
					want = managedTarget
				}
				r := readJournal(t, parent)[engine]
				if err != nil || grant == "" || r.Managed != nil || r.Snapshot.Settings.ServerPort != want {
					t.Error("prepare-start did not settle the authoritative endpoint and grant start")
				}
			default:
				if err == nil || grant != "" {
					t.Error("prepare-start opened without an authoritative settlement")
				}
				requireUnchanged(t, parent, before)
			}
		})
	}
}

func TestManagedResolveUsesTheLockedFileRead(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	const engine = "ollama"
	isolateOllamaHostTestConfig(t)
	parent, ok := opStore(t)
	if !ok {
		return
	}
	b := &Broker{clusterDir: filepath.Join(parent, "cluster")}
	writeJournalDocument(t, parent, managedDocument)
	path := managedMoveOverride(t, engine)
	if err := writeManagedMoveOverride(path, engine, managedSource); err != nil {
		t.Fatal(err)
	}
	before := readJournal(t, parent)[engine]
	var changed atomic.Bool
	managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
		if relay.Method == settings.ReclaimManagedMove && !changed.Swap(true) {
			if err := writeManagedMoveOverride(path, engine, 11007); err != nil {
				t.Error("could not change the fixture file after the advisory read")
			}
		}
		return false
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	b.refreshManagedJournalRecoveries(ctx)
	mid := readJournal(t, parent)[engine]
	if !changed.Load() || mid.Attempt == "" || mid.Attempt == before.Attempt {
		t.Fatal("manager did not reclaim after the advisory read")
	}
	before.Attempt = mid.Attempt
	if !sameDurableRecord(mid, before) {
		t.Fatal("changing the file between reads changed more than the attempt")
	}
	if err := writeManagedMoveOverride(path, engine, managedTarget); err != nil {
		t.Fatal(err)
	}
	b.refreshManagedJournalRecoveries(ctx)
	if r := readJournal(t, parent)[engine]; r.Managed != nil || r.Snapshot.Settings.ServerPort != managedTarget {
		t.Error("next refresh did not resolve from the new attempt and repaired file")
	}
}

func TestManagedRecoveryWithRealEngineLockContention(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, short := range []bool{true, false} {
		name := "held-through-retries"
		if short {
			name = "released-before-retry"
		}
		t.Run(name, func(t *testing.T) {
			const engine = "ollama"
			isolateOllamaHostTestConfig(t)
			parent, ok := opStore(t)
			if !ok {
				return
			}
			fm := newFakeBrokerManager(t, parent, 11002)
			b := fm.broker
			writeJournalDocument(t, parent, managedDocument)
			if err := writeManagedMoveOverride(managedMoveOverride(t, engine), engine, managedTarget); err != nil {
				t.Fatal(err)
			}
			real := managedMoveRealManager(t, binary, b, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			// Wait until the manager has initialized its private install root.
			if err := b.settingsWorkerCall(ctx, "engine:saved-port", map[string]string{"engine": engine}, nil); err != nil {
				t.Fatal(err)
			}
			root, err := appdir.Path("engine-bin")
			if err != nil {
				t.Fatal(err)
			}
			held, err := enginecoord.OpenEngine(root, enginecoord.Ollama)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = held.Close() })
			if short {
				// Forward the first two calls without changing their answers. After
				// observing a real busy refusal, release before the retry and send
				// subsequent calls directly to that same real manager.
				b.setEngineMgr(fm.worker)
				fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
					result, rpcErr, err := real.Call(ctx, method, raw)
					if err != nil {
						t.Error("could not forward the initial RPC")
						return nil, &RPCError{Code: -32000}
					}
					if method == "internal:resolve-managed-port" {
						var r settings.ManagedPortResult
						if json.Unmarshal(result, &r) != nil || r.Failure != settings.ManagedPortBusy || r.Begun {
							t.Error("real held engine lock did not refuse with busy")
						}
						if err := held.Close(); err != nil {
							t.Error(err)
						}
						b.setEngineMgr(real)
					}
					return result, rpcErr
				})
			}
			before := journalOpBytes(t, parent)
			b.refreshManagedJournalRecoveries(ctx)
			if !short {
				requireUnchanged(t, parent, before)
				if ctx.Err() != nil {
					t.Fatal("exhausting the lock retries exceeded the deadline")
				}
				if err := held.Close(); err != nil {
					t.Fatal(err)
				}
				b.refreshManagedJournalRecoveries(ctx)
			}
			if r := readJournal(t, parent)[engine]; r.Managed != nil || r.Snapshot.Settings.ServerPort != managedTarget {
				t.Error("recovery did not settle after release of the real lock")
			}
		})
	}
}

func TestRunningJournaledMoveWithRealManager(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, tc := range []string{"success", "peer-before-begin", "peer-between-begin-and-save", "peer-after-begin", "lost-after-save", "lost-after-restart"} {
		t.Run(tc, func(t *testing.T) {
			const engine = runningManagedEngine
			a, peer := newSettingsHarness(t), newSettingsHarness(t)
			b := a.b
			peer.b.clusterDir = b.clusterDir
			source := reserveLoopbackPort(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			barrier := make(chan settings.Relay, 1)
			resume := make(chan struct{})
			var beforeStop func() bool
			if tc == "peer-between-begin-and-save" {
				beforeStop = func() bool {
					barrier <- settings.Relay{} // the CLI, not a relay, holds this move
					select {
					case <-resume:
						return true
					case <-ctx.Done():
						return false
					}
				}
			}
			fixture := managedMoveCLIWithStop(t, source, true, beforeStop)
			// Pick the target after the fixture binds its control listener so
			// the engine's presence probe cannot hit the CLI control server.
			target := reserveLoopbackPort(t)
			path := managedMoveOverride(t, engine)
			if err := writeManagedMoveOverride(path, engine, source); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			b.setSettings(statusWorker(t, func(string) (any, string) { return map[string]bool{"value": false}, "" }))
			aw := managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
				if tc == "peer-before-begin" && relay.Method == settings.BeginManagedMove ||
					(tc == "peer-after-begin" || tc == "lost-after-save") && relay.Method == "authorize-start" ||
					tc == "lost-after-restart" && relay.Method == settings.SettleManagedMove {
					select {
					case barrier <- relay:
					case <-ctx.Done():
					}
					return true
				}
				return false
			})
			query := map[string]string{"engine": engine}
			var launch settings.LaunchState
			if b.settingsWorkerCall(ctx, "engine:status", map[string]any{"engine": engine, "port": source}, nil) != nil ||
				b.settingsWorkerCall(ctx, "engine:get-launch", query, &launch) != nil || !launch.Running || launch.EffectivePort != source {
				t.Fatal("real manager did not identify the test engine running at the source")
			}
			_, proxy := peer.b.settingsProxy(engine).Status()
			config := settings.Config{ServerPort: source, ProxyPort: proxy, LaunchText: launch.LaunchText}
			seedRecord(t, b, engine, config)
			baseline := savedRecord(t, b, engine)
			if strings.HasPrefix(tc, "peer-") {
				managedMoveRealManager(t, binary, peer.b, nil)
				if peer.b.settingsWorkerCall(ctx, "engine:status", map[string]any{"engine": engine, "port": source}, nil) != nil ||
					peer.b.settingsWorkerCall(ctx, "engine:get-launch", query, &launch) != nil || launch.EffectivePort != source || !launch.Running {
					t.Fatal("peer manager did not observe the old listener before the move")
				}
			}
			done := make(chan managedJournalOutcome, 1)
			go func() {
				done <- b.journaledManagedMove(ctx, aw, baseline, settings.ManagedPortMove{Engine: engine, ExpectedSourcePort: source, ExpectedListenerPort: source, Port: target})
			}()
			if tc != "success" {
				var callback settings.Relay
				select {
				case callback = <-barrier:
				case <-ctx.Done():
					t.Fatal("managed move did not reach the expected barrier")
				}
				if strings.HasPrefix(tc, "peer-") {
					p := settings.Request{Engine: engine, RequestID: "peer-apply", ExpectedRevision: baseline.Snapshot.Revision, Settings: config}
					dir, err := b.engineSettingsJournalDir()
					if err != nil {
						t.Fatal(err)
					}
					atBarrier := journalOpBytes(t, dir)
					overrideAtBarrier, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if tc == "peer-between-begin-and-save" {
						p.Settings.ProxyPort = reserveLoopbackPort(t)
						active := savedRecord(t, b, engine)
						var saved struct{ Port int }
						if active.Managed == nil || active.Managed.From != source || active.Managed.To != target ||
							fixture.stops.Load() != 1 || fixture.starts.Load() != 0 || !bytes.Equal(before, overrideAtBarrier) ||
							b.settingsWorkerCall(ctx, "engine:saved-port", query, &saved) != nil || saved.Port != source {
							t.Fatal("peer did not reach the barrier after durable begin and before saving")
						}
					}
					if tc == "peer-after-begin" {
						p.Settings.ProxyPort = reserveLoopbackPort(t)
						var saved struct{ Port int }
						if fixture.stops.Load() != 1 || fixture.starts.Load() != 0 || b.settingsWorkerCall(ctx, "engine:saved-port", query, &saved) != nil || saved.Port != target {
							t.Fatal("peer did not attempt apply between the save and restart")
						}
					}
					r, err := peer.b.applyEngineSettings(ctx, p, "")
					if tc == "peer-before-begin" {
						if err != nil || r.Phase != "succeeded" {
							t.Fatalf("peer apply before begin was not accepted: %v", err)
						}
					} else {
						if err == nil || err.Error() != portSetupInProgress {
							t.Fatal("peer apply after begin was not refused")
						}
						requireUnchanged(t, dir, atBarrier)
						if overrideAfter, err := os.ReadFile(path); err != nil || !bytes.Equal(overrideAtBarrier, overrideAfter) {
							t.Fatal("refused peer apply changed the override")
						}
					}
					if tc == "peer-between-begin-and-save" {
						close(resume)
					} else {
						b.forwardEngineNotification("engine:settings-request", settingsJSON(callback))
					}
				} else {
					var saved struct{ Port int }
					if b.settingsWorkerCall(ctx, "engine:saved-port", query, &saved) != nil || saved.Port != target || fixture.stops.Load() != 1 ||
						(fixture.starts.Load() == 1) != (tc == "lost-after-restart") {
						t.Fatal("manager did not reach the stated crash boundary")
					}
					if err := aw.cmd.Process.Kill(); err != nil {
						t.Fatal(err)
					}
				}
			}
			var out managedJournalOutcome
			select {
			case out = <-done:
			case <-ctx.Done():
				t.Fatal("managed operation did not return")
			}
			switch tc {
			case "peer-before-begin":
				after, err := os.ReadFile(path)
				r := savedRecord(t, b, engine)
				if out.disposition != managedJournalRefused || r.Managed != nil || r.Receipts["peer-apply"].Phase != "succeeded" || err != nil || !bytes.Equal(before, after) || !tcpPortAvailable(target) || tcpPortAvailable(source) || fixture.stops.Load() != 0 || fixture.starts.Load() != 0 {
					t.Error("refused begin touched the running engine or the peer journal")
				}
			case "lost-after-save", "lost-after-restart":
				left := savedRecord(t, b, engine)
				if out.disposition != managedJournalUnresolved || left.Managed == nil {
					t.Fatal("crash did not leave an unresolved tagged record")
				}
				saved, err := os.ReadFile(path)
				stat, statErr := os.Stat(path)
				if err != nil || statErr != nil {
					t.Fatal("could not observe the post-crash saved file")
				}
				starts, stops := fixture.starts.Load(), fixture.stops.Load()
				managedMoveRealManager(t, binary, b, nil)
				b.refreshManagedJournalRecoveries(ctx)
				r := savedRecord(t, b, engine)
				if r.Managed != nil || r.Snapshot.Settings.ServerPort != target || fixture.starts.Load() != starts || fixture.stops.Load() != stops {
					t.Error("replacement did not resolve the saved port without lifecycle effects")
				}
				assertManagedResolveDidNotWrite(t, path, saved, stat)
			default:
				r := savedRecord(t, b, engine)
				var saved struct{ Port int }
				if b.settingsWorkerCall(ctx, "engine:saved-port", query, &saved) != nil || saved.Port != target {
					t.Fatal("completed move did not save the target port")
				}
				if out.disposition != managedJournalSettled || out.failure != "" || r.Managed != nil || r.Snapshot.Settings.ServerPort != target ||
					!tcpPortAvailable(source) || tcpPortAvailable(target) || fixture.stops.Load() != 1 || fixture.starts.Load() != 1 {
					t.Errorf("running engine did not move and settle: disposition %d, effect %q, starts %d, stops %d", out.disposition, out.failure, fixture.starts.Load(), fixture.stops.Load())
				}
			}
		})
	}
}
