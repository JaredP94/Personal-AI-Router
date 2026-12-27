// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func lmstudioFixtureBroker(t *testing.T) *settingsHarness {
	t.Helper()
	h := newSettingsHarness(t)
	h.b.ollamaPortReady, h.b.lmstudioPortReady = make(chan struct{}), make(chan struct{})
	h.b.markOllamaPortReady()
	h.b.setSettings(statusWorker(t, func(string) (any, string) { return map[string]bool{"value": true}, "" }))
	return h
}

func writeLMStudioIntent(t *testing.T, on bool) {
	t.Helper()
	base, err := appdir.Path("engine-bin")
	if err != nil || os.MkdirAll(base, 0o700) != nil {
		t.Fatal("prepare desired state directory")
	}
	if err := enginecoord.Update(base, enginecoord.DesiredState, func([]byte) ([]byte, error) {
		return fmt.Appendf(nil, `{"engines":{"lmstudio":%t}}`, on), nil
	}); err != nil {
		t.Fatalf("write desired state: %v", err)
	}
}

// Fence the error worker so a missing warning does not rely on timing.
func capturePlannerWarnings(t *testing.T, b *Broker, warningID string) func() []string {
	t.Helper()
	worker, codec := newTestRPCWorkerPipe(t)
	ep := &errorsProcess{peer: worker.peer}
	b.setErrors(ep)
	done := make(chan []string, 1)
	go func() {
		var warnings []string
		for {
			msg, err := codec.Read()
			if err != nil || msg.Method == "fixture:fence" {
				done <- warnings
				return
			}
			var report struct{ ID, Message string }
			if msg.Method == methodErrorsReport && json.Unmarshal(msg.Params, &report) == nil && report.ID == warningID {
				warnings = append(warnings, report.Message)
			}
		}
	}()
	return func() []string {
		t.Helper()
		if err := ep.Notify("fixture:fence", nil); err != nil {
			t.Fatal(err)
		}
		select {
		case messages := <-done:
			return messages
		case <-time.After(time.Second):
			t.Fatal("error worker did not reach the fixture fence")
			return nil
		}
	}
}

func TestLMStudioPlannerMovesAdoptedListener(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, tc := range []struct {
		name                string
		override, on, stale bool
		busy, uncertain     bool
		leftover            bool
	}{
		{name: "bundled-ON", on: true},
		{name: "bundled-OFF"},
		{name: "override-ON", override: true, on: true},
		{name: "override-OFF", override: true},
		{name: "stale-mirror", stale: true},
		{name: "stale-mirror-lost-ack", stale: true, uncertain: true},
		{name: "busy-target", busy: true, on: true},
		{name: "resolve-then-replan", leftover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const engine, live, saved = "lmstudio", 1234, 1235
			h := lmstudioFixtureBroker(t)
			b := h.b
			fixture := managedMoveCLI(t, live, true)
			path := managedMoveOverride(t, engine)
			if tc.override {
				if err := writeManagedMoveOverride(path, engine, saved); err != nil {
					t.Fatal(err)
				}
			}
			writeLMStudioIntent(t, tc.on)
			target := saved
			if tc.busy {
				ln, err := net.Listen("tcp4", "127.0.0.1:1235")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ln.Close() })
				target++
			}
			var begins, prepares, authorizes, reclaims atomic.Int32
			managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
				switch relay.Method {
				case settings.ReclaimManagedMove:
					reclaims.Add(1)
					if fixture.stops.Load() != 0 || fixture.starts.Load() != 0 {
						t.Error("recovery already touched the listener")
					}
				case settings.BeginManagedMove:
					begins.Add(1)
					if relay.Request.SourcePort != saved || relay.Request.Settings.ServerPort != target {
						t.Errorf("begin endpoints %d → %d, want %d → %d", relay.Request.SourcePort, relay.Request.Settings.ServerPort, saved, target)
					}
				case "prepare-start":
					prepares.Add(1)
				case "authorize-start":
					authorizes.Add(1)
				}
				return false
			})
			p := b.settingsProxy(engine)
			_, proxy := p.Status()
			if tc.stale {
				seedRecord(t, b, engine, settings.Config{ServerPort: live, ProxyPort: proxy})
				if tc.uncertain {
					setSettingsJournalHook(b, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
						rec, err := run()
						if op == "migrate-saved-port" && err == nil {
							return nil, enginecoord.ErrUncertain
						}
						return rec, err
					})
				}
			} else if tc.override || tc.leftover {
				config := settings.Config{ServerPort: saved, ProxyPort: proxy}
				seedRecord(t, b, engine, config)
				if tc.leftover {
					parent, err := b.engineSettingsJournalDir()
					if err != nil {
						t.Fatal(err)
					}
					if _, err := beginManagedMove(parent, b.nodeID, engine, savedRecord(t, b, engine), config, saved, saved+1, "crashed-before-stop"); err != nil {
						t.Fatal(err)
					}
				}
			}
			b.prepareManagedLMStudioFacade()
			if fixture.starts.Load() != 1 || fixture.stops.Load() != 1 || tcpPortAvailable(target) || !tcpPortAvailable(live) {
				t.Errorf("adopted engine did not move from %d to %d (stops %d starts %d)", live, target, fixture.stops.Load(), fixture.starts.Load())
			}
			if begins.Load() != 1 || prepares.Load() != 0 || authorizes.Load() != 1 {
				t.Fatalf("callbacks: begin %d prepare %d authorize %d", begins.Load(), prepares.Load(), authorizes.Load())
			}
			if tc.leftover && reclaims.Load() != 1 {
				t.Fatal("leftover was not resolved before the new move")
			}
			record := savedRecord(t, b, engine)
			if !mirrorsConfiguration(record) || record.Snapshot.Settings.ServerPort != target || (tc.stale || tc.leftover) && record.Snapshot.Revision != 3 {
				t.Fatal("journal did not settle at the new saved port and revision")
			}
			var file struct{ Port int }
			// Persisting the bundled default removes a redundant pin. A
			// different target must exist as an override on disk.
			_, err := os.Stat(path)
			if target == saved && !os.IsNotExist(err) || target != saved && err != nil ||
				b.settingsWorkerCall(t.Context(), "engine:saved-port", map[string]string{"engine": engine}, &file) != nil || file.Port != target {
				t.Fatal("canonical override state does not match the saved port")
			}
			startup := int(b.lmstudioProxyStartupPort.Load())
			if startup != live || !h.trySetProxyPort(engine, p, startup) {
				t.Fatalf("proxy did not acquire compatibility port: %d", startup)
			}
			b.reconcileLMStudioProxyPortOnReady(startup)
			if !isClosed(b.lmstudioPortReady) || localBackendPort(p) != target {
				t.Fatal("ownership gate did not open with the new backend target")
			}
		})
	}
}

func TestLMStudioPlannerVersusPeerApply(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, order := range []string{"before-begin", "after-save"} {
		t.Run(order, func(t *testing.T) {
			const engine, source, target = "lmstudio", 1234, 1235
			a, peer := lmstudioFixtureBroker(t), newSettingsHarness(t)
			// Creating the peer changes HOME for both managers. They share
			// the override and use separate broker/proxy instances.
			b := a.b
			peer.b.clusterDir = b.clusterDir
			fixture := managedMoveCLI(t, source, true)
			path := managedMoveOverride(t, engine)
			if err := writeManagedMoveOverride(path, engine, source); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			auth := make(chan settings.Relay, 1)
			worker := managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
				if order == "after-save" && relay.Method == "authorize-start" {
					auth <- relay
					return true
				}
				return false
			})
			managedMoveRealManager(t, binary, peer.b, nil)
			var observed settings.LaunchState
			if peer.b.settingsWorkerCall(ctx, "engine:status", map[string]any{"engine": engine, "port": source}, nil) != nil ||
				peer.b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": engine}, &observed) != nil || !observed.Running {
				t.Fatal("peer did not see the original listener")
			}
			_, proxy := peer.b.settingsProxy(engine).Status()
			original := settings.Config{ServerPort: source, ProxyPort: proxy, LaunchText: observed.LaunchText}
			seedRecord(t, b, engine, original)
			candidate := original
			candidate.ProxyPort = reserveLoopbackPort(t)
			apply := func() (settingsReceipt, error) {
				return peer.b.applyEngineSettings(ctx, settings.Request{Engine: engine, ExpectedRevision: 1, RequestID: "peer-choice", Settings: candidate}, "")
			}
			if order == "before-begin" {
				warnings := capturePlannerWarnings(t, b, lmstudioPortOwnershipBlockedID)
				var receipt settingsReceipt
				var applyErr error
				var applied bool
				b.prepareManagedLMStudioFacadeWithPortCheck(func(port int) bool {
					if port == target && !applied {
						applied = true
						receipt, applyErr = apply()
					}
					return tcpPortAvailable(port)
				})
				if !applied || applyErr != nil || receipt.Phase != "succeeded" {
					t.Fatalf("peer explicit apply did not commit: phase %s, %v", receipt.Phase, applyErr)
				}
				rec := savedRecord(t, b, engine)
				if !rec.Explicit || rec.Managed != nil || !b.lmstudioExplicitSettings.Load() || !isClosed(b.lmstudioPortReady) || int(b.lmstudioProxyStartupPort.Load()) != candidate.ProxyPort {
					t.Fatalf("refused planner did not adopt the peer explicit proxy port %d", candidate.ProxyPort)
				}
				if fixture.stops.Load() != 0 || fixture.starts.Load() != 0 || tcpPortAvailable(source) {
					t.Fatal("refused planner touched the original listener")
				}
				if got := warnings(); len(got) != 0 {
					t.Fatal("refused planner emitted a fallback warning for a valid explicit port")
				}
				return
			}
			done := make(chan struct{})
			go func() { defer close(done); b.prepareManagedLMStudioFacade() }()
			var relay settings.Relay
			select {
			case relay = <-auth:
			case <-ctx.Done():
				t.Fatal("manager never reached live-op restart authorization")
			}
			parent, err := b.engineSettingsJournalDir()
			if err != nil {
				t.Fatal(err)
			}
			before := journalOpBytes(t, parent)
			if savedRecord(t, b, engine).Managed == nil || fixture.stops.Load() != 1 || fixture.starts.Load() != 0 {
				t.Fatal("peer did not reach the admitted move between save and restart")
			}
			if _, err := apply(); err == nil || err.Error() != portSetupInProgress {
				t.Errorf("apply during an admitted move = %v, want setup refusal", err)
			}
			requireUnchanged(t, parent, before)
			// Break journal reads only during authorization, then restore the
			// durable bytes before letting the manager proceed to settle.
			put := func(data []byte) error {
				return enginecoord.Update(parent, enginecoord.SettingsJournal, func([]byte) ([]byte, error) { return data, nil })
			}
			if err := put([]byte("invalid journal")); err != nil {
				t.Fatal(err)
			}
			authErr := b.authorizeEngineStartFrom(worker, relay.Request)
			if err := put(before); err != nil {
				t.Fatal(err)
			}
			if authErr != nil {
				t.Errorf("live-op authorize-start consulted the unreadable journal: %v", authErr)
			}
			b.forwardEngineNotification("engine:settings-request", settingsJSON(relay))
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("planner did not finish after authorizing restart")
			}
			rec := savedRecord(t, b, engine)
			var file struct{ Port int }
			if !mirrorsConfiguration(rec) || rec.Snapshot.Settings.ServerPort != target || tcpPortAvailable(target) || fixture.starts.Load() != 1 ||
				b.settingsWorkerCall(ctx, "engine:saved-port", map[string]string{"engine": engine}, &file) != nil || file.Port != target {
				t.Fatal("admitted move did not settle journal, listener and file on the target")
			}
		})
	}
}

func TestLMStudioPlannerDoesNotUndoSettledMove(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, fault := range []string{"stop", "newer-OFF", "restart", "compatibility-busy"} {
		t.Run(fault, func(t *testing.T) {
			const live, saved = 1234, 1235
			b := lmstudioFixtureBroker(t).b
			warnings := capturePlannerWarnings(t, b, lmstudioPortOwnershipBlockedID)
			writeLMStudioIntent(t, true)
			var changedIntent atomic.Bool
			fixture := managedMoveCLIWithStop(t, live, true, func() bool {
				if fault == "newer-OFF" {
					base, err := appdir.Path("engine-bin")
					if err == nil {
						err = enginecoord.Update(base, enginecoord.DesiredState, func([]byte) ([]byte, error) {
							return []byte(`{"engines":{"lmstudio":false}}`), nil
						})
					}
					changedIntent.Store(err == nil)
				}
				return fault != "stop"
			})
			var begins atomic.Int32
			var steal net.Listener
			managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
				if relay.Method == settings.BeginManagedMove {
					begins.Add(1)
				}
				if fault == "restart" && relay.Method == "authorize-start" {
					ln, err := net.Listen("tcp4", "127.0.0.1:1235")
					if err != nil {
						t.Error("cannot reserve target before restart")
					} else {
						t.Cleanup(func() { _ = ln.Close() })
					}
				}
				return false
			})
			b.prepareManagedLMStudioFacadeWithPortCheck(func(port int) bool {
				if fault == "compatibility-busy" && port == live {
					var err error
					steal, err = net.Listen("tcp4", "127.0.0.1:1234")
					if err != nil {
						t.Error("cannot reserve compatibility port after move")
					} else {
						t.Cleanup(func() { _ = steal.Close() })
					}
				}
				return tcpPortAvailable(port)
			})
			fallback := int(b.lmstudioProxyStartupPort.Load())
			if begins.Load() != 1 || b.managedLMStudioFacade.Load() || fallback == 0 || fallback == live || fallback == saved {
				t.Fatalf("settled %s did not fall back without another move: begins %d facade %t proxy %d", fault, begins.Load(), b.managedLMStudioFacade.Load(), fallback)
			}
			r := savedRecord(t, b, "lmstudio")
			var file struct{ Port int }
			if !mirrorsConfiguration(r) || r.Snapshot.Settings.ServerPort != saved || b.settingsWorkerCall(t.Context(), "engine:saved-port", map[string]string{"engine": "lmstudio"}, &file) != nil || file.Port != saved {
				t.Fatal("failure changed the settled saved port")
			}
			if fault == "newer-OFF" && (!changedIntent.Load() || fixture.starts.Load() != 0) {
				t.Fatal("newer OFF did not prevent a restart")
			}
			want := "the LM Studio backend could not be restarted"
			if fault == "stop" {
				want = "the LM Studio backend could not be moved"
			} else if fault == "compatibility-busy" {
				want = "the compatibility port is already in use"
			}
			if got := warnings(); len(got) != 1 || !strings.Contains(got[0], want) {
				t.Fatalf("wrong warning for settled %s: %v", fault, got)
			}
			if fault != "stop" && b.lmstudioBackendPort.Load() != saved {
				t.Fatal("failure discarded the settled backend port")
			}
		})
	}
}

func TestLMStudioPlannerLeavesUnverifiableOverrideUntouched(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, foreign := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreign=%t", foreign), func(t *testing.T) {
			b := lmstudioFixtureBroker(t).b
			fixture := managedMoveCLI(t, 1234, true)
			path := managedMoveOverride(t, "lmstudio")
			data := []byte("damaged override")
			if foreign {
				path = filepath.Join(filepath.Dir(path), "other-lmstudio.json")
				data = []byte(`{"engine":"lmstudio","runtime":{"port":1235}}`)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			stat, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			managedMoveRealManager(t, binary, b, nil)
			var file struct{ Port int }
			err = b.settingsWorkerCall(t.Context(), "engine:saved-port", map[string]string{"engine": "lmstudio"}, &file)
			if foreign && (err != nil || file.Port != 0) || !foreign && err == nil {
				t.Fatal("fixture did not produce a damaged or foreign saved-port refusal")
			}
			b.prepareManagedLMStudioFacade()
			if fixture.starts.Load() != 0 || fixture.stops.Load() != 0 || tcpPortAvailable(1234) || b.managedLMStudioFacade.Load() {
				t.Fatal("planner took ownership with an unverifiable override")
			}
			assertManagedResolveDidNotWrite(t, path, data, stat)
		})
	}
}

func TestLMStudioPlannerRejectsUnsafeBaselineOrSavedPort(t *testing.T) {
	for _, guard := range []string{"damaged-override", "foreign-override", "unreadable-journal", "explicit", "managed", "applying", "failed"} {
		t.Run(guard, func(t *testing.T) {
			const engine, listener, saved = "lmstudio", 1234, 1235
			b := lmstudioFixtureBroker(t).b
			parent, err := b.engineSettingsJournalDir()
			if err != nil {
				t.Fatal(err)
			}
			config := settings.Config{ServerPort: listener, ProxyPort: 12345}
			switch guard {
			case "unreadable-journal":
				if err := enginecoord.Update(parent, enginecoord.SettingsJournal, func([]byte) ([]byte, error) { return []byte("damaged"), nil }); err != nil {
					t.Fatal(err)
				}
			case "managed", "applying", "failed", "explicit":
				seedRecord(t, b, engine, config)
				if guard == "managed" {
					baseline := savedRecord(t, b, engine)
					if _, err := beginManagedMove(parent, b.nodeID, engine, baseline, config, listener, saved, "leftover"); err != nil {
						t.Fatal(err)
					}
				} else if _, err := updateSettingsRecord(parent, engine, false, func(r *engineSettingsRecord) (*engineSettingsRecord, error) {
					switch guard {
					case "explicit":
						r.Explicit = true
					case "applying":
						r.Snapshot.Phase, r.Attempt = "applying", "unrelated"
					case "failed":
						r.Snapshot.Phase = "failed"
					}
					return r, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			var moves atomic.Int32
			b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
				switch method {
				case "engine:status":
					return ollamaPortStatus{Port: listener, Running: true}, ""
				case "engine:saved-port":
					if guard == "damaged-override" {
						return nil, "damaged override"
					}
					if guard == "managed" {
						return map[string]int{"port": 1237}, ""
					}
					return map[string]int{"port": 0}, ""
				case "internal:set-port":
					moves.Add(1)
				}
				return nil, "unexpected engine call"
			}))
			b.prepareManagedLMStudioFacadeWithPortCheck(func(int) bool { return true })
			if moves.Load() != 0 || b.managedLMStudioFacade.Load() {
				t.Fatalf("planner attempted a move with %s", guard)
			}
			if guard == "explicit" && (!b.lmstudioExplicitSettings.Load() || b.lmstudioProxyStartupPort.Load() != 12345) {
				t.Fatal("planner discarded the saved explicit proxy port")
			}
			if (guard == "explicit" || guard == "unreadable-journal" || guard == "managed") && !isClosed(b.lmstudioPortReady) {
				t.Fatal("planner did not release startup gate")
			}
		})
	}
}

func TestLMStudioPlannerChecksForManagedBeginAgainUnderPortOperation(t *testing.T) {
	const engine = "lmstudio"
	b := lmstudioFixtureBroker(t).b
	config := settings.Config{ServerPort: 1234, ProxyPort: 12345}
	seedRecord(t, b, engine, config)
	baseline := savedRecord(t, b, engine)
	parent, err := b.engineSettingsJournalDir()
	if err != nil || b.skipPlannerForManagedJournal(engine) {
		t.Fatal("could not pass precheck with a clean mirror")
	}
	if _, err := beginManagedMove(parent, b.nodeID, engine, baseline, config, 1234, 1235, "peer-just-began"); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
		if method == "engine:configured-ports" {
			return map[string][]int{"engines": {}}, "" // safe fallback inventory only
		}
		calls.Add(1)
		return nil, "planner should not use manager"
	}))
	finish := b.beginPortOperation(engine)
	defer finish()
	b.prepareManagedLMStudioFacadeInOperation(func(int) bool {
		t.Error("planner should not check ports while the peer move is applying")
		return true
	})
	b.engineConfigMu.Lock()
	blocked, seen := b.settingsManagedBlocked[engine], b.settingsManagedSeen[engine]
	b.engineConfigMu.Unlock()
	if calls.Load() != 0 || !blocked || !seen || b.lmstudioBackendPort.Load() != 0 || !isClosed(b.lmstudioPortReady) {
		t.Fatal("planner did not stand down for a peer move after its initial precheck")
	}
}

// Poll by connecting, not binding: a bind probe can steal the port as the
// restoring engine tries to listen on it.
func waitForRecoveredEnginePort(ctx context.Context, port int) bool {
	address := fmt.Sprintf("127.0.0.1:%d", port)
	dialer := net.Dialer{}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := dialer.DialContext(ctx, "tcp4", address)
		if err == nil {
			_ = conn.Close()
			return true
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return false
		}
	}
}

func TestLMStudioPlannerRecoversAfterManagerExit(t *testing.T) {
	binary := managedMoveManagerBinary(t)
	for _, afterSave := range []bool{false, true} {
		for _, on := range []bool{false, true} {
			t.Run(fmt.Sprintf("saved=%t/ON=%t", afterSave, on), func(t *testing.T) {
				const engine, live, source, target = "lmstudio", 1234, 1235, 1236
				b := lmstudioFixtureBroker(t).b
				writeLMStudioIntent(t, on)
				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				path := managedMoveOverride(t, engine)
				if err := writeManagedMoveOverride(path, engine, source); err != nil {
					t.Fatal(err)
				}
				barrier := make(chan struct{}, 1)
				stopRelease := make(chan struct{})
				defer close(stopRelease)
				fixture := managedMoveCLIWithStop(t, live, true, func() bool {
					if afterSave {
						return true
					}
					barrier <- struct{}{}
					select {
					case <-stopRelease:
					case <-ctx.Done():
					}
					return false // no late successful effect from the orphan CLI
				})
				w := managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
					if afterSave && relay.Method == "authorize-start" {
						barrier <- struct{}{}
						return true
					}
					return false
				})
				done := make(chan struct{})
				go func() {
					defer close(done)
					b.prepareManagedLMStudioFacadeWithPortCheck(func(port int) bool { return port != source && tcpPortAvailable(port) })
				}()
				select {
				case <-barrier:
				case <-ctx.Done():
					t.Fatal("manager did not reach the intended crash point")
				}
				if r := savedRecord(t, b, engine); r.Managed == nil || r.Managed.From != source || r.Managed.To != target {
					t.Error("manager took effects without an admitted operation")
				}
				if err := w.cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("startup planner did not leave the ownership gate on crash")
				}
				b.engineConfigMu.Lock()
				blocked, seen := b.settingsManagedBlocked[engine], b.settingsManagedSeen[engine]
				b.engineConfigMu.Unlock()
				fallback := int(b.lmstudioProxyStartupPort.Load())
				if !blocked || !seen || b.lmstudioBackendPort.Load() != 0 || b.managedLMStudioFacade.Load() || fallback <= target || !isClosed(b.lmstudioPortReady) {
					t.Fatalf("unresolved planner state: blocked %t seen %t backend %d managed %t fallback %d gate %t manager exited %t", blocked, seen, b.lmstudioBackendPort.Load(), b.managedLMStudioFacade.Load(), fallback, isClosed(b.lmstudioPortReady), w.exited())
				}
				// In the before-save case, finish the external stop after
				// killing the manager to model a stop with no persisted move.
				fixture.close()
				before, err := os.ReadFile(path)
				stat, statErr := os.Stat(path)
				if err != nil || statErr != nil {
					t.Fatal("inspect override at crash boundary")
				}
				want := source
				if afterSave {
					want = target
				}
				var restores atomic.Int32
				managedMoveRealManager(t, binary, b, func(relay settings.Relay) bool {
					if relay.Method == "prepare-start" && relay.Request.Engine == engine {
						restores.Add(1)
					}
					return false
				})
				b.refreshManagedJournalRecoveries(ctx)
				r := savedRecord(t, b, engine)
				b.engineConfigMu.Lock()
				blocked = b.settingsManagedBlocked[engine]
				b.engineConfigMu.Unlock()
				if !mirrorsConfiguration(r) || r.Snapshot.Settings.ServerPort != want || int(b.lmstudioBackendPort.Load()) != want || blocked || fixture.stops.Load() != 1 || fixture.starts.Load() != 0 {
					t.Fatal("refresh did not clear the block and load the saved port without lifecycle effects")
				}
				assertManagedResolveDidNotWrite(t, path, before, stat)
				b.noteLeftOutOfRestore([]string{engine})
				b.refreshManagedJournalRecoveries(ctx)
				b.refreshManagedJournalRecoveries(ctx)
				b.workersMu.Lock()
				claimed := b.engineRestoreClaims[engine]
				b.workersMu.Unlock()
				if !claimed {
					t.Fatal("broker did not offer its deferred restore to the replacement manager")
				}
				if on {
					if !waitForRecoveredEnginePort(ctx, want) {
						t.Fatal("saved ON engine did not restore at the recovered port")
					}
					if restores.Load() != 1 || fixture.starts.Load() != 1 {
						t.Fatal("restored more than once")
					}
				} else if !tcpPortAvailable(want) || restores.Load() != 0 {
					t.Fatal("saved OFF engine restored")
				}
			})
		}
	}
}
