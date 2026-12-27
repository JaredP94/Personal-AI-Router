// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func ollamaJournalFixture(t *testing.T) *settingsHarness {
	t.Helper()
	h := newSettingsHarness(t)
	h.b.ollamaPortReady = make(chan struct{})
	h.b.setSettings(statusWorker(t, func(string) (any, string) { return map[string]bool{"value": true}, "" }))
	return h
}

func readyOllamaJournalProxy(t *testing.T, h *settingsHarness) {
	t.Helper()
	if !h.trySetProxyPort("ollama", h.b.getProxy(), 11434) {
		t.Fatal("could not bind fixture proxy to the compatibility port")
	}
	h.b.reconcileProxyPortOnReady(11434)
}

func TestOllamaJournaledStartupMove(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, tc := range []struct {
		name              string
		mirror, target    int
		wantRevision      uint64
		lostAck, leftover bool
	}{
		{name: "absent", target: 11435, wantRevision: 2},
		{name: "seeded", mirror: 11434, target: 11435, wantRevision: 2},
		{name: "stale", mirror: 11437, target: 11435, wantRevision: 3},
		{name: "stale-lost-ack", mirror: 11437, target: 11435, wantRevision: 3, lostAck: true},
		{name: "busy-target", target: 11436, wantRevision: 2},
		{name: "resolve-before-planning", mirror: 11434, target: 11435, wantRevision: 3, leftover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const engine = "ollama"
			h := ollamaJournalFixture(t)
			b := h.b
			if tc.target == 11436 {
				ln, err := net.Listen("tcp4", "127.0.0.1:11435")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
			}
			parent := b.clusterManagerConfigDir()
			if tc.mirror != 0 {
				config := settings.Config{ServerPort: tc.mirror, ProxyPort: 11434}
				seedRecord(t, b, engine, config)
				if tc.leftover {
					if _, err := beginManagedMove(parent, b.nodeID, engine, savedRecord(t, b, engine), config, 11434, 11435, "crash"); err != nil {
						t.Fatal(err)
					}
				}
			}
			setSettingsJournalHook(b, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
				rec, err := run()
				if op == "migrate-saved-port" && tc.lostAck && err == nil {
					return nil, enginecoord.ErrUncertain
				}
				if op == settings.SettleManagedMove && err == nil && rec.Snapshot.Settings.ServerPort == tc.target {
					// Model the settings refresh that reads and caches our own new
					// revision before the manager answers the enclosing move RPC.
					fresh, readErr := readSettingsJournal(parent)
					if readErr != nil {
						t.Error(readErr)
						return rec, err
					}
					b.engineConfigMu.Lock()
					b.storeCachedSettingsIfUnchangedLocked(engine, fresh[engine], b.engineSettingsGenLocked(engine))
					b.engineConfigMu.Unlock()
				}
				return rec, err
			})
			var begin, settle, prepare, reclaim atomic.Int32
			worker := managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
				switch relay.Method {
				case settings.BeginManagedMove:
					begin.Add(1)
					if relay.Request.SourcePort != 11434 || relay.Request.Settings.ServerPort != tc.target {
						t.Error("begin used the wrong saved endpoints")
					}
				case settings.SettleManagedMove:
					settle.Add(1)
				case settings.ReclaimManagedMove:
					reclaim.Add(1)
				case "prepare-start":
					prepare.Add(1)
				}
				return false
			})
			b.prepareManagedOllamaFacade()
			if plan := int(b.managedOllamaBackend.Load()); plan != tc.target {
				t.Fatalf("planned port = %d, want %d", plan, tc.target)
			}
			readyOllamaJournalProxy(t, h)
			wantSettles := int32(1)
			if tc.leftover {
				wantSettles++
			}
			if begin.Load() != 1 || settle.Load() != wantSettles || prepare.Load() != 0 || reclaim.Load() != wantSettles-1 {
				t.Errorf("callback counts: begin %d, settle %d, prepare %d, reclaim %d", begin.Load(), settle.Load(), prepare.Load(), reclaim.Load())
			}
			var file struct{ Port int }
			_, proxy := b.getProxy().Status()
			fresh, err := readSettingsJournal(parent)
			rec := fresh[engine]
			if err != nil || !mirrorsConfiguration(rec) || rec.Snapshot.Settings.ServerPort != tc.target || rec.Snapshot.Revision != tc.wantRevision {
				t.Error("journal did not settle once at the target revision and saved port")
			}
			if b.settingsWorkerCall(t.Context(), "engine:saved-port", map[string]string{"engine": engine}, &file) != nil || file.Port != tc.target || workerServerPort(t, worker) != tc.target {
				t.Error("manager's saved configuration did not move")
			}
			if proxy != 11434 || b.ollamaBackendPort.Load() != int32(tc.target) || !isClosed(b.ollamaPortReady) || b.ollamaMoveIsPending() {
				t.Error("ready move did not finish facade ownership with the new backend")
			}
		})
	}
}

func TestOllamaJournaledReadyVersusPeerApply(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, afterBegin := range []bool{false, true} {
		name := "peer-wins-before-begin"
		if afterBegin {
			name = "peer-refused-after-save"
		}
		t.Run(name, func(t *testing.T) {
			const engine, source, target = "ollama", 11435, 11436
			h := ollamaJournalFixture(t)
			peer := newSettingsHarness(t)
			b := h.b
			peer.b.clusterDir = b.clusterDir
			b.managedOllamaFacade.Store(true)
			b.ollamaProxyStartupPort.Store(11434)
			b.managedOllamaBackend.Store(target)
			b.ollamaBackendPort.Store(source)
			path := managedMoveOverride(t, engine)
			if err := writeManagedMoveOverride(path, engine, source); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var begins, prepares atomic.Int32
			held := make(chan settings.Relay, 1)
			worker := managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
				switch relay.Method {
				case settings.BeginManagedMove:
					begins.Add(1)
				case "prepare-start":
					prepares.Add(1)
				case settings.SettleManagedMove:
					if afterBegin {
						held <- relay
						return true
					}
				}
				return false
			})
			managedMoveRealManager(t, binary, peer.b, nil)
			var launch settings.LaunchState
			if err := peer.b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": engine}, &launch); err != nil || launch.Running {
				t.Fatal("peer did not observe a stopped source")
			}
			_, proxy := peer.b.getProxy().Status()
			original := settings.Config{ServerPort: source, ProxyPort: proxy, LaunchText: launch.LaunchText}
			candidate := original
			candidate.ProxyPort = reserveLoopbackPort(t)
			apply := func(revision uint64) (settingsReceipt, error) {
				return peer.b.applyEngineSettings(ctx, settings.Request{Engine: engine, ExpectedRevision: revision, RequestID: "peer-choice", Settings: candidate}, "")
			}
			if !afterBegin {
				original.ServerPort = 11437 // force the compare before dispatch, outside the engine lock
				seedRecord(t, b, engine, original)
				warnings := capturePlannerWarnings(t, b, portOwnershipBlockedID)
				var receipt settingsReceipt
				var applyErr error
				setSettingsJournalHook(b, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
					record, err := run()
					if op == "migrate-saved-port" && err == nil {
						receipt, applyErr = apply(record.Snapshot.Revision)
					}
					return record, err
				})
				readyOllamaJournalProxy(t, h)
				if applyErr != nil || receipt.Phase != "succeeded" {
					t.Fatalf("peer apply failed: phase %s, %v", receipt.Phase, applyErr)
				}
				record := savedRecord(t, b, engine)
				_, actual := b.getProxy().Status()
				if !record.Explicit || record.Managed != nil || record.Snapshot.Settings != candidate || !b.ollamaExplicitSettings.Load() ||
					!isClosed(b.ollamaPortReady) || actual != candidate.ProxyPort || b.ollamaBackendPort.Load() != source {
					t.Error("refused move did not converge directly to the explicit peer choice")
				}
				if got := warnings(); len(got) != 0 {
					t.Error("explicit peer winner triggered a false fallback warning")
				}
				if begins.Load() != 1 || prepares.Load() != 0 || workerServerPort(t, worker) != source {
					t.Error("refused move retried, used legacy preparation, or changed the source")
				}
				return
			}
			seedRecord(t, b, engine, original)
			done := make(chan struct{})
			go func() { defer close(done); readyOllamaJournalProxy(t, h) }()
			var relay settings.Relay
			select {
			case relay = <-held:
			case <-ctx.Done():
				t.Fatal("manager did not reach settlement")
			}
			parent := b.clusterManagerConfigDir()
			before := journalOpBytes(t, parent)
			active := savedRecord(t, b, engine)
			var saved struct{ Port int }
			if active.Managed == nil || b.settingsWorkerCall(ctx, "engine:saved-port", map[string]string{"engine": engine}, &saved) != nil || saved.Port != target {
				t.Error("peer did not overlap the admitted, saved move")
			}
			if _, err := apply(1); err == nil || err.Error() != portSetupInProgress {
				t.Errorf("peer apply was not refused by managed ownership: %v", err)
			}
			requireUnchanged(t, parent, before)
			b.forwardEngineNotification("engine:settings-request", settingsJSON(relay))
			waitPortReconcile(t, done)
			rec := savedRecord(t, b, engine)
			var file struct{ Port int }
			if begins.Load() != 1 || prepares.Load() != 0 || !mirrorsConfiguration(rec) || rec.Snapshot.Settings.ServerPort != target ||
				b.settingsWorkerCall(ctx, "engine:saved-port", map[string]string{"engine": engine}, &file) != nil || file.Port != target ||
				b.ollamaBackendPort.Load() != target || !isClosed(b.ollamaPortReady) {
				t.Error("admitted move did not settle journal, override and broker cache at the target")
			}
		})
	}
}

func TestOllamaJournaledReadySaveFailureKeepsSource(t *testing.T) {
	h := ollamaJournalFixture(t)
	b := h.b
	worker, codec := newTestRPCWorkerPipe(t)
	b.setEngineMgr(worker)
	var moves atomic.Int32
	go func() {
		for {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			switch msg.Method {
			case "engine:saved-port":
				_ = codec.Respond(msg.ID, map[string]int{"port": 11435})
			case "engine:configured-ports":
				_ = codec.Respond(msg.ID, map[string]any{"engines": []map[string]int{{"port": 11435}}})
			case "internal:set-port":
				if moves.Add(1) != 1 {
					_ = codec.Respond(msg.ID, settings.ManagedPortResult{Reason: "unexpected retry"})
					continue
				}
				result := fixtureOllamaJournaledResult(t, b, worker, 11435, msg.Params, settings.ManagedPortSaveFailed)
				_ = codec.Respond(msg.ID, result)
			}
		}
	}()
	b.managedOllamaFacade.Store(true)
	b.ollamaProxyStartupPort.Store(11434)
	b.managedOllamaBackend.Store(11436)
	b.ollamaBackendPort.Store(11435)
	readyOllamaJournalProxy(t, h)
	rec := savedRecord(t, b, "ollama")
	if moves.Load() != 1 || !mirrorsConfiguration(rec) || rec.Snapshot.Revision != 2 || rec.Snapshot.Settings.ServerPort != 11435 || b.ollamaBackendPort.Load() != 11435 {
		t.Error("save failure retried or did not settle the original port")
	}
	assertSettledOllama(t, b, b.getProxy(), 11436)
}

func TestOllamaReadyDoesNotMoveWithoutSavedPort(t *testing.T) {
	for _, name := range []string{"foreign-override", "damaged-override"} {
		t.Run(name, func(t *testing.T) {
			h, proxy := pendingOllama(t)
			b := h.b
			b.ollamaBackendPort.Store(11435)
			var moves, savedReads atomic.Int32
			b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
				switch method {
				case "engine:saved-port":
					savedReads.Add(1)
					if name == "damaged-override" {
						return nil, "cannot read saved override"
					}
					return map[string]int{"port": 0}, ""
				case "internal:set-port":
					moves.Add(1)
					return settings.ManagedPortResult{Reason: "unexpected move"}, ""
				case "engine:configured-ports":
					return map[string]any{"engines": []map[string]int{{"port": 11435}}}, ""
				default:
					t.Errorf("unexpected method %s", method)
					return nil, "unexpected"
				}
			}))
			b.reconcileProxyPortOnReady(11434)
			if savedReads.Load() != 1 || moves.Load() != 0 {
				t.Fatalf("saved reads %d, move requests %d", savedReads.Load(), moves.Load())
			}
			assertSettledOllama(t, b, proxy, 11436)
		})
	}
}

func TestOllamaJournalGuardDoesNotPlanAnotherMove(t *testing.T) {
	for _, name := range []string{"managed-before-skip", "managed-after-skip", "managed-before-ready", "applying-at-plan", "failed-at-ready"} {
		t.Run(name, func(t *testing.T) {
			h := ollamaJournalFixture(t)
			b := h.b
			var moves, statuses atomic.Int32
			b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
				switch method {
				case "engine:status":
					statuses.Add(1)
					return stoppedOnFacade(), ""
				case "engine:saved-port":
					return map[string]int{"port": 0}, "" // unresolved before the planner
				case "engine:configured-ports":
					return map[string]any{"engines": []map[string]int{{"port": 11434}}}, ""
				case "internal:set-port":
					moves.Add(1)
					return settings.ManagedPortResult{Reason: "unexpected move"}, ""
				default:
					t.Errorf("unexpected guard fixture method %s", method)
					return nil, "unexpected"
				}
			}))
			if name == "managed-after-skip" && b.skipPlannerForManagedJournal("ollama") {
				t.Fatal("empty journal blocked the planner")
			}
			const engine = "ollama"
			parent := b.clusterManagerConfigDir()
			config := settings.Config{ServerPort: 11434, ProxyPort: 11800}
			seedRecord(t, b, engine, config)
			if name == "applying-at-plan" || name == "failed-at-ready" {
				if _, err := updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
					record.Previous = record.Snapshot.Settings
					record.Snapshot.Revision++
					record.Snapshot.Phase = "applying"
					record.Attempt = "applying"
					if name == "failed-at-ready" {
						record.Snapshot.Phase, record.Attempt = "failed", ""
					}
					return record, nil
				}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := beginManagedMove(parent, b.nodeID, engine, savedRecord(t, b, engine), config, 11434, 11435, "peer-move"); err != nil {
				t.Fatal(err)
			}
			before := journalOpBytes(t, parent)
			switch name {
			case "managed-after-skip":
				finish := b.beginPortOperation(engine)
				b.prepareManagedOllamaFacadeInOperation(tcpPortAvailable)
				finish()
			case "managed-before-ready", "failed-at-ready":
				b.managedOllamaFacade.Store(true)
				b.ollamaBackendPort.Store(11434)
				b.managedOllamaBackend.Store(11435)
				readyOllamaJournalProxy(t, h)
				if _, port := b.getProxy().Status(); port == 11434 || port == 11435 {
					t.Error("ready guard did not vacate the facade safely")
				}
			default:
				b.prepareManagedOllamaFacade()
			}
			if moves.Load() != 0 || (name != "applying-at-plan" && statuses.Load() != 0) || b.managedOllamaBackend.Load() != 0 || !isClosed(b.ollamaPortReady) {
				t.Error("guard planned a move or did not release ownership")
			}
			requireUnchanged(t, parent, before)
		})
	}
}

func installOllamaRestoreFixture(t *testing.T, program []byte, on bool) string {
	t.Helper()
	root, err := appdir.Path("engine-bin")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "ollama", "bin", "ollama")
	if runtime.GOOS == "darwin" {
		bin = filepath.Join(root, "ollama", "Ollama.app", "Contents", "Resources", "ollama")
	}
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, program, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := enginecoord.Update(root, enginecoord.DesiredState, func([]byte) ([]byte, error) {
		return fmt.Appendf(nil, `{"engines":{"ollama":%t}}`, on), nil
	}); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "starts")
	t.Setenv("FAKE_START_LOG", log)
	return log
}

func TestOllamaJournaledReadyUnresolved(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	if _, err := os.Stat("/Applications/Ollama.app"); err == nil {
		t.Skip("a real Ollama installation would take precedence over the synthetic restore fixture")
	}
	fixture := filepath.Join(t.TempDir(), "ollama-fixture")
	buildCtx, stopBuild := context.WithTimeout(t.Context(), time.Minute)
	defer stopBuild()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", fixture, "./testdata/fakeengine")
	build.Dir = "../nvpair-engine-manager"
	if err := build.Run(); err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, at string
		kill, on bool
		wantPort int
	}{
		{"lost-before-save-OFF", settings.BeginManagedMove, true, false, 11434},
		{"lost-after-save-OFF", settings.SettleManagedMove, true, false, 11435},
		{"lost-before-save-ON", settings.BeginManagedMove, true, true, 11434},
		{"lost-after-save-ON", settings.SettleManagedMove, true, true, 11435},
		{"joined-settle-error", settings.SettleManagedMove, false, false, 11435},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := ollamaJournalFixture(t)
			b := h.b
			b.lmstudioPortReady = make(chan struct{})
			b.markLMStudioPortReady()
			startLog := installOllamaRestoreFixture(t, program, tc.on)
			worker := managedMoveRealManager(t, binary, b, nil)
			setSettingsJournalHook(b, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
				if op != tc.at {
					return run()
				}
				if !tc.kill {
					return nil, errors.New("fixture settle write error")
				}
				if op == settings.BeginManagedMove {
					if _, err := run(); err != nil {
						t.Error(err)
						return nil, err
					}
				}
				if err := worker.cmd.Process.Kill(); err != nil {
					t.Error(err)
				}
				select {
				case <-worker.Done():
				case <-time.After(4 * time.Second):
					t.Error("manager did not exit")
				}
				return nil, enginecoord.ErrUncertain
			})
			b.prepareManagedOllamaFacade()
			readyOllamaJournalProxy(t, h)
			b.engineConfigMu.Lock()
			blocked, seen := b.settingsManagedBlocked["ollama"], b.settingsManagedSeen["ollama"]
			b.engineConfigMu.Unlock()
			_, proxy := b.getProxy().Status()
			if !blocked || !seen || !isClosed(b.ollamaPortReady) || b.ollamaMoveInFlight.Load() || !b.ollamaBackendUnconfirmed.Load() || proxy == 11434 || proxy == 11435 {
				t.Fatalf("unresolved move did not block and vacate safely: blocked %t, seen %t, port %d", blocked, seen, proxy)
			}
			left := savedRecord(t, b, "ollama")
			if left.Managed == nil {
				t.Fatal("unresolved move lost its durable record")
			}
			setSettingsJournalHook(b, nil)
			var prepares atomic.Int32
			if tc.kill {
				replacement := managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
					if relay.Method == "prepare-start" && relay.Request.Engine == "ollama" {
						prepares.Add(1)
					}
					return false
				})
				// Let the replacement stop its synthetic Ollama on EOF before the
				// regular fixture cleanup's emergency kill.
				t.Cleanup(func() {
					_ = replacement.stdin.Close()
					select {
					case <-replacement.Done():
					case <-time.After(5 * time.Second):
						t.Error("restored engine did not shut down cleanly")
					}
				})
			}
			path := managedMoveOverride(t, "ollama")
			before, fileErr := os.ReadFile(path)
			stat, statErr := os.Stat(path)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			b.refreshManagedJournalRecoveries(ctx)
			record := savedRecord(t, b, "ollama")
			b.engineConfigMu.Lock()
			blocked = b.settingsManagedBlocked["ollama"]
			b.engineConfigMu.Unlock()
			if !mirrorsConfiguration(record) || record.Snapshot.Settings.ServerPort != tc.wantPort || b.ollamaBackendPort.Load() != int32(tc.wantPort) || b.ollamaBackendUnconfirmed.Load() || blocked {
				t.Error("recovery did not settle and confirm the authoritative saved port")
			}
			if tc.wantPort == 11434 {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Error("resolve wrote a bundled-port override")
				}
			} else if fileErr != nil || statErr != nil {
				t.Error("move did not save its target before settlement")
			} else {
				assertManagedResolveDidNotWrite(t, path, before, stat)
			}
			if _, err := os.Stat(startLog); !os.IsNotExist(err) || prepares.Load() != 0 {
				t.Error("resolve-only attempted a lifecycle effect")
			}
			if !tc.kill {
				return
			}
			b.noteLeftOutOfRestore([]string{"ollama"})
			b.refreshManagedJournalRecoveries(ctx)
			b.refreshManagedJournalRecoveries(ctx)
			b.workersMu.Lock()
			claimed := b.engineRestoreClaims["ollama"]
			b.workersMu.Unlock()
			if !claimed {
				t.Fatal("recovery did not hand off the deferred restore")
			}
			if tc.on {
				ticker := time.NewTicker(20 * time.Millisecond)
				defer ticker.Stop()
				for tcpPortAvailable(tc.wantPort) {
					select {
					case <-ticker.C:
					case <-ctx.Done():
						t.Fatal("saved ON engine did not restore on the recovered port")
					}
				}
				raw, err := os.ReadFile(startLog)
				if err != nil || strings.Count(string(raw), "\n") != 1 || prepares.Load() != 1 {
					t.Error("restore did not start the engine exactly once")
				}
			} else if _, err := os.Stat(startLog); !os.IsNotExist(err) || prepares.Load() != 0 {
				t.Error("saved OFF engine was restored")
			}
		})
	}
}
