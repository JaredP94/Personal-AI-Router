// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func TestProvisionalSettingsCannotSupplyAnApplyBaseline(t *testing.T) {
	for _, engine := range []string{"ollama", "lmstudio"} {
		for _, tc := range []struct {
			name string
			fail bool
		}{{"success", false}, {"failure", true}} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				h := newSettingsHarness(t)
				gate := make(chan struct{})
				h.b.savedPortsRepaired = gate
				ctx := context.Background()
				base, err := h.b.getEngineSettings(ctx, settings.Request{Engine: engine}, "")
				if err != nil || base.Settings.ServerPort == 0 || hasRecord(t, h.b, engine) {
					t.Fatal("did not get the provisional settings")
				}
				setLaunchPort(h, reserveLoopbackPort(t))
				close(gate)
				ready, err := h.b.getEngineSettings(ctx, settings.Request{Engine: engine}, "")
				if err != nil || !ready.Editable || ready.Revision != 1 || ready.Sequence <= base.Sequence || ready.Settings == base.Settings {
					t.Fatal("the completed pass did not replace the provisional configuration")
				}
				before := savedRecord(t, h.b, engine)
				req := settings.Request{Engine: engine, ExpectedRevision: base.Revision, RequestID: "stale-baseline", Settings: base.Settings}
				req.Settings.ProxyPort = reserveLoopbackPort(t)
				preview, previewErr := h.b.previewEngineSettings(ctx, req, "")
				h.failBeforeStop.Store(tc.fail)
				_, applyErr := h.b.applyEngineSettings(ctx, req, "")
				if previewErr == nil || previewErr.Error() != settingsRevisionChanged || applyErr == nil || applyErr.Error() != settingsRevisionChanged ||
					h.applies.Load() != 0 || !sameDurableRecord(before, savedRecord(t, h.b, engine)) {
					t.Fatalf("the provisional baseline reached settings work: preview valid=%t apply rejected=%t configure calls=%d", previewErr == nil && preview.ValidationError() == nil, applyErr != nil, h.applies.Load())
				}
				if base.Editable || base.Reason == "" || base.Revision != 0 || base.AppliedRevision != 0 {
					t.Fatal("the provisional answer was not marked read-only at revision zero")
				}
			})
		}
	}
}

func TestApplyRejectsDifferentFirstRecordSeededDuringPreview(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{{"success", false}, {"failure", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSettingsHarness(t)
			const engine = "ollama"
			if hasRecord(t, h.b, engine) {
				t.Fatal("record existed before the preview")
			}
			other := settings.Config{ServerPort: reserveLoopbackPort(t), ProxyPort: configuredProxyPort(engine)}
			seeded := make(chan error, 1)
			hook := func() {
				_, err := seedSettings(h.b.clusterManagerConfigDir(), h.b.nodeID, engine, other)
				seeded <- err
			}
			h.onPreviewLaunch.Store(&hook)
			h.failBeforeStop.Store(tc.fail)
			req := settings.Request{Engine: engine, ExpectedRevision: 1, RequestID: "different-winner", Settings: settings.Config{
				ServerPort: h.launch.ServerPort, ProxyPort: other.ProxyPort, LaunchText: "--fixture-change",
			}}
			_, err := h.b.applyEngineSettings(context.Background(), req, "")
			select {
			case seedErr := <-seeded:
				if seedErr != nil {
					t.Fatal("the competing first seed failed")
				}
			default:
				t.Fatal("the apply did not reach preview")
			}
			saved := savedRecord(t, h.b, engine)
			if !errors.Is(err, errSettingsConflict) || h.applies.Load() != 0 || !sameDurableRecord(saved, firstSettingsRecord(h.b.nodeID, engine, other)) {
				t.Fatalf("the competing baseline was used: conflict=%t configure calls=%d", errors.Is(err, errSettingsConflict), h.applies.Load())
			}
		})
	}
}

func TestRepairFollowsConfirmedMoveFromBusyCustomPort(t *testing.T) {
	for _, tc := range []struct {
		engine string
		plan   func(bool, ollamaPortStatus, func(int) bool) managedPortPlan
		want   int
	}{{"ollama", planManagedOllamaPorts, 11435}, {"lmstudio", planManagedLMStudioPorts, 1235}} {
		t.Run(tc.engine, func(t *testing.T) {
			h := newSettingsHarness(t)
			b := h.b
			const source = 15123
			plan := tc.plan(true, ollamaPortStatus{Port: source}, func(port int) bool { return port != source })
			if plan.Blocked != "" || plan.BackendPort != tc.want {
				t.Fatal("the custom busy port did not result in a managed move")
			}
			seedRecord(t, b, tc.engine, settings.Config{ServerPort: source, ProxyPort: 12345})
			b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
				switch method {
				case "engine:get-launch":
					// A replacement manager's memory has not adopted the saved move.
					return settings.LaunchState{Engine: tc.engine, ServerPort: source}, ""
				case "engine:saved-port":
					return map[string]int{"port": plan.BackendPort}, ""
				default:
					return nil, "unexpected fixture method"
				}
			}))
			// Make the write fail after the manager has saved the destination.
			// Preserve the seed; a directory in place of the journal makes the
			// follow fail regardless of the uid running the test.
			path := filepath.Join(b.clusterManagerConfigDir(), journalFileName)
			if os.Rename(path, path+".held") != nil || os.Mkdir(path, 0o700) != nil {
				t.Fatal("could not withhold the journal")
			}
			if b.followManagedMove(tc.engine, source, plan.BackendPort) {
				t.Fatal("the immediate follow did not fail")
			}
			if os.Remove(path) != nil || os.Rename(path+".held", path) != nil {
				t.Fatal("could not restore the journal")
			}
			if got := savedRecord(t, b, tc.engine).Snapshot.Settings.ServerPort; got != source {
				t.Fatal("the record was already repaired before the repair pass")
			}
			b.repairSavedPorts(context.Background())
			if got := savedRecord(t, b, tc.engine).Snapshot.Settings.ServerPort; got != tc.want {
				t.Fatalf("repair did not follow the confirmed move: port = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestRepairDoesNotUseStaleManagerMemory(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	const engine, oldPort, savedPort = "ollama", 11434, 11435
	seedRecord(t, b, engine, settings.Config{ServerPort: oldPort, ProxyPort: 12345})
	b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
		switch method {
		case "engine:get-launch":
			return settings.LaunchState{Engine: engine, ServerPort: oldPort}, ""
		case "engine:saved-port":
			return map[string]int{"port": savedPort}, ""
		default:
			return nil, "unexpected fixture method"
		}
	}))
	b.repairSavedPorts(context.Background())
	if got := savedRecord(t, b, engine).Snapshot.Settings.ServerPort; got != savedPort {
		t.Fatal("stale memory prevented the move from being repaired")
	}
}

func TestManagedPortAuthorizationReadsTheRecordAgain(t *testing.T) {
	for _, engine := range []string{"ollama", "lmstudio"} {
		for _, phase := range []string{"unchanged", "explicit same port", "applying", "failed", "attempt"} {
			t.Run(engine+"/"+phase, func(t *testing.T) {
				h := newSettingsHarness(t)
				b := h.b
				parent := b.clusterManagerConfigDir()
				initial := settings.Config{ServerPort: h.launch.ServerPort, ProxyPort: configuredProxyPort(engine)}
				seedRecord(t, b, engine, initial)
				b.engineConfigMu.Lock()
				finish := b.registerManagedPortOperation("planned", managedPortAuthorization{
					Engine: engine, Worker: b.getEngineMgr(), State: b.ollamaPortReconcileStateLocked(),
				})
				b.engineConfigMu.Unlock()
				defer finish()
				token, err := b.prepareEngineStart(context.Background(), engine, "planned")
				if err != nil {
					t.Fatal("a mirror did not allow planning a managed move")
				}
				if phase == "attempt" {
					_, err = updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
						record.Attempt = "present"
						return record, nil
					})
				} else if phase != "unchanged" {
					candidate := initial
					candidate.LaunchText = "--explicit-choice"
					_, err = acceptSettings(parent, engine, "competing-apply", "fixture-hash", 1, candidate, false, "other-attempt")
					if err == nil && phase != "applying" {
						failure := ""
						if phase == "failed" {
							failure = "the port change failed"
						}
						_, err = settleAttempt(parent, engine, "other-attempt", failure)
					}
				}
				if err != nil || savedRecord(t, b, engine).Snapshot.Settings.ServerPort != initial.ServerPort {
					t.Fatal("could not create the competing record without changing the server port")
				}
				if err := b.authorizeEngineStart(settings.Request{Engine: engine, RequestID: token}); (err == nil) != (phase == "unchanged") {
					t.Fatal("managed authorization did not honor the competing record")
				}
			})
		}
	}
}

func TestDeferredAndFullRestoreShareClaim(t *testing.T) {
	for _, deferredFirst := range []bool{true, false} {
		name := "full-first"
		if deferredFirst {
			name = "deferred-first"
		}
		t.Run(name, func(t *testing.T) {
			h := newSettingsHarness(t)
			b := h.b
			const engine = "ollama"
			b.engineConfigMu.Lock()
			b.restoreLeftOut = map[string]bool{engine: true}
			b.engineConfigMu.Unlock()
			worker, codec := newTestRPCWorkerPipe(t)
			b.setEngineMgr(worker)
			// The delayed full caller and the refresh can both reach the
			// replacement generation. Exercise both orders with a wire fence.
			counts := make(chan map[string]int, 1)
			go func() {
				restored := map[string]int{}
				for {
					msg, err := codec.Read()
					if err != nil || msg.Method == "fixture:fence" {
						counts <- restored
						return
					}
					if msg.Method != restoreEnabledEnginesMethod {
						continue
					}
					var restore settings.RestoreEnabled
					if json.Unmarshal(msg.Params, &restore) != nil {
						counts <- nil
						return
					}
					for _, name := range managedSettingsEngines {
						if !slices.Contains(restore.ExcludedEngines, name) {
							restored[name]++
						}
					}
				}
			}()
			if deferredFirst {
				b.restoreLeftOutEngine(engine)
				b.requestEngineRestore(worker, nil)
			} else {
				b.requestEngineRestore(worker, nil)
				b.restoreLeftOutEngine(engine)
			}
			if worker.Notify("fixture:fence", nil) != nil {
				t.Fatal("could not send the restore fence")
			}
			select {
			case restored := <-counts:
				for _, engine := range managedSettingsEngines {
					if restored[engine] != 1 {
						t.Fatalf("%s was requested %d times in one generation", engine, restored[engine])
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the manager did not reach the restore fence")
			}
		})
	}
}

func TestFailedRestoreReturnsTheCurrentGenerationClaim(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	ready := b.getEngineMgr()
	failed, _ := newTestRPCWorkerPipe(t)
	failed.peer.Close()
	b.setEngineMgr(failed)
	b.engineConfigMu.Lock()
	b.restoreLeftOut = map[string]bool{"ollama": true}
	b.engineConfigMu.Unlock()
	b.restoreLeftOutEngine("ollama")
	b.workersMu.Lock()
	claimed := b.engineRestoreClaims["ollama"]
	b.workersMu.Unlock()
	b.engineConfigMu.Lock()
	pending := b.restoreLeftOut["ollama"]
	b.engineConfigMu.Unlock()
	if claimed || !pending {
		t.Fatal("the unsuccessful send consumed the pending restore")
	}
	b.setEngineMgr(ready)
	b.restoreLeftOutEngine("ollama")
	if excluded := settingsRestoreNotification(t, h); slices.Contains(excluded, "ollama") || len(excluded) != len(managedSettingsEngines)-1 {
		t.Fatal("the replacement did not receive the pending restore")
	}
}

func TestObsoleteBindFailureDoesNotBlockOrConverge(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "replaced"
		if shutdown {
			name = "shutdown"
		}
		t.Run(name, func(t *testing.T) {
			h := newSettingsHarness(t)
			b := h.b
			const engine = "lmstudio"
			stop := make(chan struct{})
			b.stopping = stop
			breakJournal(t, b)
			// Hold the store until the handler owns port-op. Its read cannot
			// decide anything before we publish replacement or shutdown.
			held, err := enginecoord.TryLock(b.clusterManagerConfigDir(), enginecoord.SettingsJournal)
			if err != nil {
				t.Fatal("could not hold the journal for the bind decision")
			}
			defer held.Close()
			op := b.portOperation(engine)
			generation := b.lmstudioProxyGeneration.Load()
			done := make(chan struct{})
			go func() { defer close(done); b.recoverProxyBindFailure(engine, generation, 23456) }()
			eventuallyTrue(t, "bind decision owning port-op", op.active.Load)
			if shutdown {
				close(stop)
			} else {
				b.lmstudioProxyGeneration.Add(1)
			}
			_ = held.Close()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("the obsolete bind handler did not leave its operation")
			}
			b.engineConfigMu.Lock()
			blocked := b.settingsReadBlocked[engine] || b.settingsRecoveryBlocked[engine]
			b.engineConfigMu.Unlock()
			if blocked || b.lmstudioProxyStartupPort.Load() != 0 || len(h.recordedPortAttempts()) != 0 {
				t.Fatal("the obsolete bind handler blocked or converged the engine")
			}
		})
	}
}

func TestConfirmationDiscardsStatusFromReplacedManager(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	b.ollamaBackendPort.Store(11434)
	b.ollamaBackendUnconfirmed.Store(true)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	old := statusWorker(t, func(method string) (any, string) {
		if method != "engine:status" {
			return nil, "unexpected fixture method"
		}
		close(entered)
		select {
		case <-release:
			return ollamaPortStatus{Port: 11435}, ""
		case <-time.After(3 * time.Second):
			return nil, "fixture did not release status"
		}
	})
	b.setEngineMgr(old)
	go func() { defer close(done); b.confirmOllamaBackend() }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("confirmation did not ask for status")
	}
	b.setEngineMgr(statusWorker(t, func(string) (any, string) { return ollamaPortStatus{Port: 11436}, "" }))
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("confirmation did not finish")
	}
	if b.ollamaBackendPort.Load() != 11434 || !b.ollamaBackendUnconfirmed.Load() {
		t.Fatal("a stale status confirmed a port for the replacement manager")
	}
}

func TestCommitConfirmedOllamaBackendRequiresCurrentManager(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	old := b.getEngineMgr()
	current, _ := newTestRPCWorkerPipe(t)
	b.setEngineMgr(current)
	b.ollamaBackendPort.Store(11434)
	b.ollamaBackendUnconfirmed.Store(true)
	if b.commitConfirmedOllamaBackend(old, 11435) || b.ollamaBackendPort.Load() != 11434 || !b.ollamaBackendUnconfirmed.Load() {
		t.Fatal("the old manager confirmed a port")
	}
	if !b.commitConfirmedOllamaBackend(current, 11436) || b.ollamaBackendPort.Load() != 11436 || b.ollamaBackendUnconfirmed.Load() {
		t.Fatal("the current manager did not confirm its port")
	}
}

func TestPortRPCDoesNotApplyProvisionalSettings(t *testing.T) {
	for _, proxy := range []string{"", "ollama"} {
		name := "engine"
		if proxy != "" {
			name = "proxy"
		}
		t.Run(name, func(t *testing.T) {
			h := newSettingsHarness(t)
			gate := make(chan struct{})
			h.b.savedPortsRepaired = gate
			var wire lockedBuffer
			h.b.codec = NewCodec(writeOnlyReadWriter{&wire})
			port := reserveLoopbackPort(t)
			call := func() Message {
				t.Helper()
				params := settingsJSON(map[string]any{"engine": "ollama", "port": port})
				id := json.RawMessage(`1`)
				h.b.handleSettingsPortRPC(&Message{ID: &id, Params: params}, proxy)
				dec := json.NewDecoder(bytes.NewReader(wire.Bytes()))
				wire.Reset()
				for {
					var reply Message
					if dec.Decode(&reply) != nil {
						t.Fatal("missing port response")
					}
					if reply.ID != nil {
						return reply
					}
				}
			}
			if reply := call(); reply.Error == nil || reply.Error.Message != portSetupInProgress || h.applies.Load() != 0 || hasRecord(t, h.b, "ollama") {
				t.Fatal("the port call used provisional settings")
			}
			close(gate)
			if reply := call(); reply.Error != nil {
				t.Fatal("the completed setup still refused a port edit")
			}
			saved := savedRecord(t, h.b, "ollama").Snapshot.Settings
			if (proxy == "" && saved.ServerPort != port) || (proxy != "" && saved.ProxyPort != port) {
				t.Fatal("the requested port was not saved after setup")
			}
		})
	}
}
