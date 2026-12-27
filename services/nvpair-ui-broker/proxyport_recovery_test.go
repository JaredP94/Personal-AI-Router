// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/appdir"
	settings "nvpair-shared/enginesettings"
)

// Use the actual worker to exercise settings callbacks while ready-time
// reconciliation waits for the enclosing manager response.
func recoveryWorker(t *testing.T, intercept func(string, json.RawMessage) bool) (*settingsHarness, *rpcWorker) {
	t.Helper()
	// This is a fresh broker lifetime, independent of earlier Serve tests.
	// Do not let their process-global shutdown budget expire during real RPCs.
	resetTeardownClock()
	t.Cleanup(resetTeardownClock)
	binary := filepath.Join(t.TempDir(), "engine-manager")
	build := exec.Command("go", "build", "-race", "-o", binary, ".")
	build.Dir = "../nvpair-engine-manager"
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build worker: %v\n%s", err, output)
	}
	home, config := t.TempDir(), t.TempDir()
	for key, value := range map[string]string{"HOME": home, "APPDATA": config, "LOCALAPPDATA": config, "XDG_CONFIG_HOME": config} {
		t.Setenv(key, value)
	}
	h := newSettingsHarness(t)
	// The harness set its own folders. The engine lock refuses a folder reached
	// through a link, as the temporary folder of macOS is.
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME"} {
		dir, err := filepath.EvalSymlinks(os.Getenv(key))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, dir)
	}
	b := h.b
	b.ollamaPortReady = make(chan struct{})
	b.managedOllamaFacade.Store(true)
	b.managedOllamaBackend.Store(11436)
	b.ollamaBackendPort.Store(11435)
	// The planned source must match what the real manager loaded.
	overrides, err := appdir.Path("engines")
	if err != nil || os.MkdirAll(overrides, 0o700) != nil ||
		os.WriteFile(filepath.Join(overrides, "ollama.json"), []byte(`{"engine":"ollama","runtime":{"port":11435}}`), 0o600) != nil {
		t.Fatal("initialize the manager's synthetic saved port")
	}
	worker, err := startRPCWorker("engine-manager", binary, []string{"--loaded-poll-interval=0"}, func(method string, raw json.RawMessage) {
		if intercept != nil && intercept(method, raw) {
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
	t.Cleanup(func() { _ = worker.stdin.Close(); _ = worker.cmd.Process.Kill(); <-worker.done })
	return h, worker
}

func TestJournaledMoveAndResolveWithManager(t *testing.T) {
	for _, killAfterBegin := range []bool{false, true} {
		name := "stopped"
		if killAfterBegin {
			name = "manager-lost-after-begin"
		}
		t.Run(name, func(t *testing.T) {
			h, worker := recoveryWorker(t, nil)
			b := h.b
			const engine, source, target = "ollama", 11435, 11436
			folder, err := appdir.Path("engines")
			if err != nil {
				t.Fatal(err)
			}
			override := filepath.Join(folder, engine+".json")
			before, err := os.ReadFile(override)
			if err != nil {
				t.Fatal(err)
			}
			if killAfterBegin {
				setSettingsJournalHook(b, func(op, _ string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
					r, err := run()
					if op == settings.BeginManagedMove && err == nil {
						if err := worker.cmd.Process.Kill(); err != nil {
							t.Error("could not stop manager before acknowledging begin")
						}
						select {
						case <-worker.Done():
						case <-time.After(5 * time.Second):
							t.Error("manager did not exit")
						}
					}
					return r, err
				})
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			out := b.journaledManagedMove(ctx, worker, nil, settings.ManagedPortMove{Engine: engine, ExpectedSourcePort: source, Port: target})
			if !killAfterBegin {
				if out.disposition != managedJournalSettled || out.savedPort != target || out.failure != "" || workerServerPort(t, worker) != target {
					t.Fatal("the stopped manager did not save and settle the target")
				}
				return
			}
			if out.disposition != managedJournalUnresolved {
				t.Fatalf("lost manager outcome = %d, want unresolved", out.disposition)
			}
			left := savedRecord(t, b, engine)
			if left.Managed == nil {
				t.Fatal("manager loss removed the begun record")
			}
			setSettingsJournalHook(b, nil)
			replacement, err := b.launchEngineManager(func(notify func(string, json.RawMessage)) (*rpcWorker, error) {
				return startRPCWorker("engine-manager", worker.cmd.Path, []string{"--loaded-poll-interval=0"}, notify)
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(replacement.Stop)
			resolved := b.journaledManagedResolve(ctx, replacement, left)
			r := savedRecord(t, b, engine)
			if resolved.disposition != managedJournalSettled || resolved.savedPort != source || r.Managed != nil || r.Snapshot.Settings.ServerPort != source || workerServerPort(t, replacement) != source {
				t.Fatal("replacement did not settle the saved source")
			}
			if after, err := os.ReadFile(override); err != nil || string(after) != string(before) {
				t.Error("resolve changed the override file")
			}
		})
	}
}

func TestMigrationUsesBundledPortWithoutOverrideOnlyForMirror(t *testing.T) {
	for _, tc := range []struct {
		name     string
		explicit bool
		want     int
	}{{"mirror", false, 11434}, {"explicit", true, 11435}} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := recoveryWorker(t, nil)
			b := h.b
			const engine = "ollama"
			folder, err := appdir.Path("engines")
			if err != nil || os.Remove(filepath.Join(folder, engine+".json")) != nil {
				t.Fatal("could not remove the saved override")
			}
			seedRecord(t, b, engine, settings.Config{ServerPort: 11435, ProxyPort: 11436})
			if tc.explicit {
				_, err := updateSettingsRecord(b.clusterManagerConfigDir(), engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
					record.Explicit = true
					return record, nil
				})
				if err != nil {
					t.Fatal("could not save explicit port")
				}
			}
			before := savedRecord(t, b, engine)
			openPortGates(b)
			b.initSavedPortMigration()
			b.checkSavedPort(context.Background(), engine)
			after := savedRecord(t, b, engine)
			if !b.portMigrationOver(engine) || after.Snapshot.Settings.ServerPort != tc.want {
				t.Fatalf("migration pending=%t, port = %d, want %d", !b.portMigrationOver(engine), after.Snapshot.Settings.ServerPort, tc.want)
			}
			if tc.explicit && !sameDurableRecord(before, after) {
				t.Fatal("migration changed an explicit record")
			}
		})
	}
}

func workerServerPort(t *testing.T, worker *rpcWorker) int {
	t.Helper()
	raw, rpcErr, err := worker.Call(context.Background(), "engine:get-launch", settingsJSON(map[string]string{"engine": "ollama"}))
	var launch settings.LaunchState
	if err != nil || rpcErr != nil || json.Unmarshal(raw, &launch) != nil {
		t.Fatal("could not read the worker's launch port")
	}
	return launch.ServerPort
}

func waitPortReconcile(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(12 * time.Second):
		t.Fatal("managed reconciliation did not finish")
	}
}

func TestUnconfirmedManagedPortCancellationKeepsGateClosed(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	b.ollamaPortReady = make(chan struct{})
	b.managedOllamaFacade.Store(true)
	b.managedOllamaBackend.Store(11436)
	b.setEngineMgr(droppedOllamaMoveWorker(t, false))
	b.reconcileProxyPortOnReady(11434)
	b.reconcileProxyPortOnReady(11434) // a duplicate ready must not release it
	select {
	case <-b.ollamaPortReady:
		t.Fatal("unconfirmed cancellation released ownership gate")
	default:
	}
}

func TestManagedOllamaRecoveryRelay(t *testing.T) {
	begun := make(chan struct{}, 1)
	var begins, settles, prepares atomic.Int32
	h, worker := recoveryWorker(t, func(method string, raw json.RawMessage) bool {
		var relay settings.Relay
		if method == "engine:settings-request" && json.Unmarshal(raw, &relay) == nil {
			switch relay.Method {
			case settings.BeginManagedMove:
				if begins.Add(1) == 1 {
					begun <- struct{}{}
				}
			case settings.SettleManagedMove:
				settles.Add(1)
			case "prepare-start":
				prepares.Add(1)
			}
		}
		return false
	})
	b := h.b
	done := make(chan struct{})
	started := time.Now()
	go func() { defer close(done); b.reconcileProxyPortOnReady(11434) }()
	select {
	case <-begun:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not request journal admission")
	}
	waitPortReconcile(t, done)
	if begins.Load() != 1 || settles.Load() != 1 || prepares.Load() != 0 {
		t.Fatalf("begin %d, settle %d, prepare %d", begins.Load(), settles.Load(), prepares.Load())
	}
	elapsed := time.Since(started)
	t.Logf("reverse recovery completed in %v (excluding worker build)", elapsed)
	if elapsed > 3*time.Second {
		t.Errorf("reverse recovery hit the worker timeout: %v", elapsed)
	}
	if !b.managedOllamaFacade.Load() || b.ollamaBackendPort.Load() != 11436 {
		t.Fatalf("managed move took fallback: managed=%v backend=%d", b.managedOllamaFacade.Load(), b.ollamaBackendPort.Load())
	}
	select {
	case <-b.ollamaPortReady:
	default:
		t.Fatal("successful move left ownership gate closed")
	}
	if port := workerServerPort(t, worker); port != 11436 {
		t.Fatalf("worker port = %d", port)
	}
}

func TestManagedOllamaRefusalFinishesOwnershipGate(t *testing.T) {
	intercept, held := holdFirstOllamaBegin(t)
	h, worker := recoveryWorker(t, intercept)
	b := h.b
	parent := b.clusterManagerConfigDir()
	baseline := settings.Config{ServerPort: 11435, ProxyPort: 11434}
	seedRecord(t, b, "ollama", baseline)
	done := make(chan struct{})
	go func() { defer close(done); b.reconcileProxyPortOnReady(11434) }()
	var delayed json.RawMessage
	select {
	case delayed = <-held:
	case <-time.After(3 * time.Second):
		t.Fatal("the move did not request begin under the engine lock")
	}
	// A peer's settled record with the same server port cannot be detected
	// by comparing the expected source to the manager's saved port.
	baseline.LaunchText = "--explicit-choice"
	baseline.ProxyPort = reserveLoopbackPort(t)
	if _, err := acceptSettings(parent, "ollama", "peer", "peer-hash", 1, baseline, false, "peer-attempt"); err != nil {
		t.Fatal("could not accept the peer's choice")
	}
	if _, err := settleAttempt(parent, "ollama", "peer-attempt", ""); err != nil {
		t.Fatal("could not settle the peer's choice")
	}
	b.forwardEngineNotification("engine:settings-request", delayed)
	waitPortReconcile(t, done)
	if !isClosed(b.ollamaPortReady) || b.ollamaMoveIsPending() {
		t.Fatal("a refused move left port ownership pending")
	}
	if workerServerPort(t, worker) != 11435 {
		t.Fatal("the refused move changed the engine port")
	}
	if _, port := b.getProxy().Status(); port != baseline.ProxyPort || !b.ollamaExplicitSettings.Load() {
		t.Fatal("the refused move did not adopt the peer's explicit proxy")
	}
}

func holdFirstOllamaBegin(t *testing.T) (func(string, json.RawMessage) bool, <-chan json.RawMessage) {
	held := make(chan json.RawMessage, 1)
	var seen atomic.Bool
	return func(method string, raw json.RawMessage) bool {
		var relay settings.Relay
		if method != "engine:settings-request" || json.Unmarshal(raw, &relay) != nil {
			return false
		}
		if relay.Method == "prepare-start" {
			t.Error("managed move used legacy prepare-start")
		}
		if relay.Method == settings.BeginManagedMove {
			if !seen.CompareAndSwap(false, true) {
				t.Error("managed move tried another begin")
				return false
			}
			held <- raw
			return true
		}
		return false
	}, held
}

func TestManagedOllamaTimeoutFencesLatePortMove(t *testing.T) {
	intercept, held := holdFirstOllamaBegin(t)
	h, worker := recoveryWorker(t, intercept)
	defer func(budget time.Duration) { managedJournalMoveBudget = budget }(managedJournalMoveBudget)
	managedJournalMoveBudget = 2 * time.Second
	done := make(chan struct{})
	go func() { defer close(done); h.b.reconcileProxyPortOnReady(11434) }()
	var delayed json.RawMessage
	select {
	case delayed = <-held:
	case <-time.After(3 * time.Second):
		t.Fatal("no begin-managed-move")
	}
	// The move must time out and join cancellation without effects or an inverse.
	waitPortReconcile(t, done)
	if h.b.managedOllamaFacade.Load() {
		t.Fatal("timed-out move did not take safe fallback")
	}
	if port := workerServerPort(t, worker); port != 11435 {
		t.Fatalf("saved port after timeout = %d", port)
	}
	h.b.forwardEngineNotification("engine:settings-request", delayed)
	// The old begin request can arrive after the broker has abandoned the move;
	// the cancellation join guarantees it cannot persist 11436 afterwards.
	if port := workerServerPort(t, worker); port != 11435 {
		t.Fatalf("late move changed the saved port: %d", port)
	}
	select {
	case <-h.b.ollamaPortReady:
	default:
		t.Fatal("fenced fallback did not finish")
	}
}

func TestManagedOllamaMoveRevalidatesNewSettings(t *testing.T) {
	intercept, held := holdFirstOllamaBegin(t)
	h, worker := recoveryWorker(t, intercept)
	defer func(budget time.Duration) { managedJournalMoveBudget = budget }(managedJournalMoveBudget)
	managedJournalMoveBudget = 2 * time.Second
	// Saved before the move starts, so the refused apply changes nothing under it.
	request := h.request(t)
	request.Settings.ServerPort = reserveLoopbackPort(t)
	saved := savedRecord(t, h.b, "ollama").Snapshot
	done := make(chan struct{})
	go func() { defer close(done); h.b.reconcileProxyPortOnReady(11434) }()
	var delayed json.RawMessage
	select {
	case delayed = <-held:
	case <-time.After(3 * time.Second):
		t.Fatal("no begin-managed-move")
	}
	if _, err := h.b.applyEngineSettings(context.Background(), request, ""); err == nil || err.Error() != portSetupInProgress {
		t.Fatalf("apply during the move was not refused: %v", err != nil)
	}
	if now := savedRecord(t, h.b, "ollama").Snapshot; now.Revision != saved.Revision || now.Settings != saved.Settings {
		t.Fatal("a refused apply changed the saved record")
	}
	eventuallyTrue(t, "the end of the move", func() bool { return !h.b.ollamaMoveIsPending() })
	waitPortReconcile(t, done)
	current, err := h.b.getEngineSettings(context.Background(), request, "")
	if err != nil {
		t.Fatal(err)
	}
	request.ExpectedRevision = current.Revision
	receipt, err := h.b.applyEngineSettings(context.Background(), request, "")
	if err != nil || receipt.Phase != "succeeded" {
		t.Fatalf("apply after the move: phase %s failed %v", receipt.Phase, err != nil)
	}
	h.b.forwardEngineNotification("engine:settings-request", delayed)
	if port := workerServerPort(t, worker); port != request.Settings.ServerPort {
		t.Fatalf("stale managed move overwrote explicit settings: port=%d want=%d", port, request.Settings.ServerPort)
	}
	if h.b.ollamaBackendPort.Load() != int32(request.Settings.ServerPort) {
		t.Fatal("stale result overwrote authoritative broker cache")
	}
	if h.b.managedOllamaFacade.Load() {
		t.Fatal("stale result re-enabled managed ownership")
	}
}
