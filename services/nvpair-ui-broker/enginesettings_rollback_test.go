// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"nvpair-shared/clustertrusttest"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
	"nvpair-ui-broker/relay"
)

func TestSettingsForeignLoopbackPortRejectedWithoutMutation(t *testing.T) {
	h := newSettingsHarness(t)
	request := h.request(t)
	before := request.Settings
	request.Settings.ProxyPort = listenLoopbackPort(t)
	if tcpPortAvailable(request.Settings.ProxyPort) {
		t.Error("broker probe accepted foreign loopback owner")
	}
	_, err := h.b.applyEngineSettings(context.Background(), request, "")
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatal("apply did not reject the occupied proxy port")
	}
	if h.applies.Load() != 0 {
		t.Fatal("occupied-port apply mutated engine")
	}
	snapshot, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
	if err != nil || snapshot.Settings != before {
		t.Fatal("could not confirm the previous settings after occupied-port rejection")
	}
	if ready, port := h.b.getProxy().Status(); !ready || port != before.ProxyPort {
		t.Fatalf("previous proxy binding lost: %v %d", ready, port)
	}
}

func TestSettingsRollbackRelayRestoresOnlyCapturedProxyPort(t *testing.T) {
	h := newSettingsHarness(t)
	worker, replies := newTestRPCWorkerPipe(t)
	h.b.setEngineMgr(worker)
	_, previous := h.b.getOMLXProxy().Status()
	_, candidate := h.b.getLMStudioProxy().Status()
	if err := h.b.rebindSettingsProxy(context.Background(), "omlx", candidate); err != nil {
		t.Fatal("could not set the initial proxy binding for rollback")
	}
	h.b.activeSettings = map[string]activeSettingsOperation{"operation": {Engine: "omlx", Port: candidate, PreviousPort: previous, Proxy: h.b.getOMLXProxy()}}
	for _, tc := range []struct {
		name, token, engine string
		port                int
		rejected            bool
	}{
		{"unknown operation", "unknown", "omlx", candidate, true},
		{"wrong engine", "operation", "ollama", candidate, true},
		{"nominated rollback port", "operation", "omlx", previous, true},
		{"captured previous port", "operation", "omlx", candidate, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.b.handleEngineSettingsRead(settingsJSON(settings.Relay{ID: tc.name, Method: "rollback", Request: settings.Request{Engine: tc.engine, RequestID: tc.token, Settings: settings.Config{ProxyPort: tc.port}}}))
			done := make(chan bool, 1)
			go func() {
				msg, err := replies.Read()
				var reply struct{ ID, Error string }
				if err != nil || json.Unmarshal(msg.Params, &reply) != nil || reply.ID != tc.name {
					done <- false
					return
				}
				done <- (reply.Error != "") == tc.rejected
			}()
			select {
			case ok := <-done:
				if !ok {
					t.Fatal("incorrect rollback relay outcome")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("rollback relay did not complete")
			}
			want := candidate
			if !tc.rejected {
				want = previous
			}
			ready, port := h.b.getOMLXProxy().Status()
			if !ready || port != want {
				t.Fatal("rollback changed an unauthorized port or failed to restore the captured binding")
			}
			if !tc.rejected && int(h.b.omlxProxyStartupPort.Load()) != previous {
				t.Fatal("startup would replay the failed candidate port")
			}
		})
	}
}

func TestSettingsFailedRecoveryCannotReplayCandidateOrChangeReceipt(t *testing.T) {
	h := newSettingsHarness(t)
	request := h.request(t)
	previous := request.Settings
	request.Settings.LaunchText += " --invalid"
	h.fail.Store(true)
	receipt, err := h.b.applyEngineSettings(context.Background(), request, "")
	if err != nil || receipt.Phase != "failed" {
		t.Fatal("expected a failed operation")
	}
	if len(h.b.recoverEngineSettings()) == 0 {
		t.Fatal("failed compensation allowed automatic engine restoration")
	}
	h.fail.Store(false)
	if len(h.b.recoverEngineSettings()) != 0 {
		t.Fatal("previous configuration could not be reconciled")
	}
	if h.applies.Load() != 3 {
		t.Fatal("failed component stores were not reconciled before automatic startup")
	}
	record := h.b.engineSettings["ollama"]
	if record.Snapshot.Settings != previous || record.Snapshot.Phase != "failed" || record.Receipts[request.RequestID] != receipt {
		t.Fatal("recovery replayed candidate settings or rewrote the failed receipt")
	}
}

func TestSettingsFailedRevisionPersistsRestoredConfiguration(t *testing.T) {
	h := newSettingsHarness(t)
	request := h.request(t)
	previous := request.Settings
	request.Settings.LaunchText += " --invalid"
	h.fail.Store(true)
	receipt, err := h.b.applyEngineSettings(context.Background(), request, "")
	if err != nil || receipt.Phase != "failed" {
		t.Fatal("failed apply did not produce a failed receipt")
	}
	duplicate, err := h.b.applyEngineSettings(context.Background(), request, "")
	if err != nil || duplicate != receipt || h.applies.Load() != 1 {
		t.Fatal("retry repeated the failed operation")
	}
	view, err := readSettingsJournal(h.b.clusterManagerConfigDir())
	if err != nil {
		t.Fatal("could not reload the failed settings journal")
	}
	snapshot := view["ollama"].Snapshot
	if running := h.b.engineSettings["ollama"].Snapshot.Running; snapshot.Settings != previous || !running || snapshot.Phase != "failed" || snapshot.Error == "" {
		t.Fatal("journal did not retain restoration outcome and previous configuration")
	}
	if config, ok, err := h.b.explicitEngineSettings("ollama"); err != nil || !ok || config != previous {
		t.Fatal("startup would replay the failed launch settings")
	}
}

// fixturePorts holds the loopback ports that running tests use. A reserved
// port is closed again, so the system may give it to the next listener; a test
// whose engine then got the port of another fixture proxy saw a real conflict.
var fixturePorts = struct {
	sync.Mutex
	used map[int]bool
}{used: map[int]bool{}}

// fixtureListener opens a loopback listener on a port that no running test
// has. The port stays taken for others until the test ends.
func fixtureListener(t *testing.T) (net.Listener, int) {
	t.Helper()
	fixturePorts.Lock()
	defer fixturePorts.Unlock()
	for range 100 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal("could not open a loopback fixture listener")
		}
		port := ln.Addr().(*net.TCPAddr).Port
		if fixturePorts.used[port] {
			// Held until this function returns, so the next try gets another.
			defer ln.Close()
			continue
		}
		fixturePorts.used[port] = true
		t.Cleanup(func() {
			fixturePorts.Lock()
			defer fixturePorts.Unlock()
			delete(fixturePorts.used, port)
		})
		return ln, port
	}
	t.Fatal("no free loopback fixture port")
	return nil, 0
}

func reserveLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, port := fixtureListener(t)
	_ = ln.Close()
	return port
}

func listenLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, port := fixtureListener(t)
	t.Cleanup(func() { _ = ln.Close() })
	return port
}

func callSettingsRelay[T any](t *testing.T, h *settingsHarness, method, caller string, req settings.Request) (T, string) {
	t.Helper()
	var out T
	id := fmt.Sprintf("%s-%s", method, settingsID())
	h.b.handleEngineSettingsRead(settingsJSON(settings.Relay{ID: id, Method: method, Caller: caller, Request: req}))
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg := <-h.notifications:
			if msg.Method != "engine:settings-reply" {
				continue
			}
			var reply struct {
				ID     string          `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  string          `json:"error"`
			}
			if err := json.Unmarshal(msg.Params, &reply); err != nil {
				t.Fatal("could not decode settings relay reply")
			}
			if reply.ID != id {
				continue
			}
			if reply.Error == "" && len(reply.Result) > 0 && string(reply.Result) != "null" {
				if err := json.Unmarshal(reply.Result, &out); err != nil {
					t.Fatal("could not decode settings relay result")
				}
			}
			return out, reply.Error
		case <-timer.C:
			t.Fatal("timed out waiting for settings relay reply")
		}
	}
}

func TestSettingsHarnessPortHistory(t *testing.T) {
	const (
		engine       = "ollama"
		enginePort   = 32781 // Candidate proxy port, representing the vacated engine listener.
		previousPort = 32782
	)
	for _, tc := range []struct {
		name    string
		refused bool
		want    [2]settingsProxyPortAttempt
	}{
		{name: "refused", refused: true, want: [2]settingsProxyPortAttempt{
			{engine: "ollama", port: enginePort, refused: true},
			{engine: "ollama", port: previousPort, refused: false},
		}},
		{name: "late_failure", want: [2]settingsProxyPortAttempt{
			{engine: "ollama", port: enginePort, refused: false},
			{engine: "ollama", port: previousPort, refused: false},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h settingsHarness
			proxy := &proxyProcess{ready: true, port: previousPort}
			wantCandidatePort := enginePort
			if tc.refused {
				h.rejectSetPort.Store(enginePort)
				wantCandidatePort = previousPort
			}
			if accepted := h.trySetProxyPort(engine, proxy, enginePort); accepted == tc.refused {
				t.Fatal("proxy fixture returned the wrong candidate decision")
			}
			if ready, port := proxy.Status(); !ready || port != wantCandidatePort {
				t.Fatal("proxy fixture had the wrong listener after the candidate decision")
			}
			if !h.trySetProxyPort(engine, proxy, previousPort) {
				t.Fatal("proxy fixture refused compensation")
			}
			if ready, port := proxy.Status(); !ready || port != previousPort {
				t.Fatal("proxy fixture did not retain the previous ready listener")
			}
			got := h.recordedPortAttempts()
			if len(got) == 0 {
				t.Fatal("proxy fixture lost port attempt history")
			}
			if len(got) != len(tc.want) || got[0] != tc.want[0] || got[1] != tc.want[1] {
				t.Fatal("proxy fixture recorded the wrong port attempts or order")
			}
		})
	}
}

func TestSettingsListenerMoveMatrix(t *testing.T) {
	for _, mode := range []string{"local", "relayed"} {
		t.Run(mode, func(t *testing.T) {
			setup := func(t *testing.T) (*settingsHarness, string) {
				t.Helper()
				h := newSettingsHarness(t)
				caller := ""
				if mode == "relayed" {
					caller = "peer"
					clustertrusttest.Join(t, h.b.clusterDir, "fixture-cluster", "target", caller)
				}
				return h, caller
			}
			previewCall := func(t *testing.T, h *settingsHarness, caller string, req settings.Request) (settings.Preview, string) {
				t.Helper()
				if caller == "" {
					p, err := h.b.previewEngineSettings(context.Background(), req, "")
					if err != nil {
						return p, err.Error()
					}
					return p, ""
				}
				return callSettingsRelay[settings.Preview](t, h, "preview", caller, req)
			}
			applyCall := func(t *testing.T, h *settingsHarness, caller string, req settings.Request) (settingsReceipt, string) {
				t.Helper()
				if caller == "" {
					r, err := h.b.applyEngineSettings(context.Background(), req, "")
					if err != nil {
						return r, err.Error()
					}
					return r, ""
				}
				return callSettingsRelay[settingsReceipt](t, h, "apply", caller, req)
			}

			t.Run("unchanged engine listener stays valid", func(t *testing.T) {
				h, caller := setup(t)
				listenerPort := listenLoopbackPort(t)
				h.launchMu.Lock()
				h.launch.ServerPort = listenerPort
				h.launch.EffectivePort = listenerPort
				h.launchMu.Unlock()
				req := h.request(t)
				req.Settings.ProxyPort = reserveLoopbackPort(t)

				preview, errMsg := previewCall(t, h, caller, req)
				if errMsg != "" || preview.Restart || len(preview.Errors) != 0 {
					_, conflict := preview.Errors["ports"]
					t.Fatalf("unchanged engine listener preview did not allow the proxy move without restart: failed %v restart %v port conflict %v", errMsg != "", preview.Restart, conflict)
				}
				receipt, errMsg := applyCall(t, h, caller, req)
				if errMsg != "" || receipt.Phase != "succeeded" {
					t.Fatal("proxy move with unchanged engine listener did not succeed")
				}
				dup, errMsg := applyCall(t, h, caller, req)
				if errMsg != "" || dup != receipt || h.applies.Load() != 1 {
					t.Fatal("duplicate proxy move changed the receipt or replayed the apply")
				}
			})

			t.Run("proxy-only move onto differing effective listener rejected", func(t *testing.T) {
				h, caller := setup(t)
				effectivePort := listenLoopbackPort(t)
				h.setEffectivePort(effectivePort)
				req := h.request(t)
				before := req.Settings
				req.Settings.ProxyPort = effectivePort

				preview, errMsg := previewCall(t, h, caller, req)
				if errMsg != "" || preview.Restart || !strings.Contains(preview.Errors["ports"], "already in use") {
					t.Fatal("preview did not reject a proxy-only move onto the occupied effective listener")
				}
				if _, errMsg := applyCall(t, h, caller, req); !strings.Contains(errMsg, "already in use") {
					t.Fatal("apply did not reject the occupied effective listener")
				}
				if h.applies.Load() != 0 || len(h.recordedApplies()) != 0 {
					t.Fatal("occupied-listener rejection mutated runtime")
				}
				if len(h.recordedPortAttempts()) != 0 {
					t.Fatal("occupied-listener rejection attempted a proxy port write")
				}
				if ready, port := h.b.getProxy().Status(); !ready || port != before.ProxyPort {
					t.Fatalf("proxy binding changed: ready=%v port=%d want=%d", ready, port, before.ProxyPort)
				}
				snapshot, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
				if err != nil || snapshot.Settings != before {
					t.Fatal("could not confirm persisted settings after occupied-listener rejection")
				}
			})

			t.Run("proxy-only move onto reported unbound effective listener rejected", func(t *testing.T) {
				h, caller := setup(t)
				effectivePort := reserveLoopbackPort(t)
				if !tcpPortAvailable(effectivePort) {
					t.Fatalf("expected unbound effective listener port %d to be bindable", effectivePort)
				}
				h.setEffectivePort(effectivePort)
				req := h.request(t)
				before := req.Settings
				req.Settings.ProxyPort = effectivePort

				preview, errMsg := previewCall(t, h, caller, req)
				if errMsg != "" || preview.Restart || !strings.Contains(preview.Errors["ports"], "already in use") {
					t.Fatal("preview did not reject a proxy-only move onto the reported running listener")
				}
				if _, errMsg := applyCall(t, h, caller, req); !strings.Contains(errMsg, "already in use") {
					t.Fatal("apply did not reject the reported running listener")
				}
				if h.applies.Load() != 0 || len(h.recordedApplies()) != 0 {
					t.Fatal("reported-listener rejection mutated runtime")
				}
				if len(h.recordedPortAttempts()) != 0 {
					t.Fatal("reported-listener rejection attempted a proxy port write")
				}
				if ready, port := h.b.getProxy().Status(); !ready || port != before.ProxyPort {
					t.Fatalf("proxy binding changed: ready=%v port=%d want=%d", ready, port, before.ProxyPort)
				}
				snapshot, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
				if err != nil || snapshot.Settings != before {
					t.Fatal("could not confirm persisted settings after reported-listener rejection")
				}
			})

			t.Run("free proxy-only move keeps routing to differing effective listener", func(t *testing.T) {
				h, caller := setup(t)
				effectivePort := listenLoopbackPort(t)
				h.setEffectivePort(effectivePort)
				req := h.request(t)
				configured := req.Settings.ServerPort
				if configured == effectivePort {
					t.Fatal("FF-ASSERT: fixture configured and effective ports must differ")
				}
				req.Settings.ProxyPort = reserveLoopbackPort(t)

				preview, errMsg := previewCall(t, h, caller, req)
				if errMsg != "" || preview.Restart || len(preview.Errors) != 0 {
					t.Fatalf("FF-ASSERT: free proxy-only preview rejected: restart=%v errors=%d", preview.Restart, len(preview.Errors))
				}
				receipt, errMsg := applyCall(t, h, caller, req)
				if errMsg != "" || receipt.Phase != "succeeded" {
					t.Fatal("FF-ASSERT: free proxy-only apply did not succeed")
				}
				snapshot, _, ok := h.snapshot("ollama")
				if !ok || !snapshot.Running || snapshot.EffectiveServerPort != effectivePort || snapshot.Settings.ServerPort != configured {
					t.Fatalf("FF-ASSERT: snapshot running=%v effective=%d configured=%d, want effective=%d configured=%d", snapshot.Running, snapshot.EffectiveServerPort, snapshot.Settings.ServerPort, effectivePort, configured)
				}
				proxy := h.b.getProxy()
				if ready, port := proxy.Status(); !ready || port != req.Settings.ProxyPort {
					t.Fatalf("FF-ASSERT: proxy ready=%v port=%d, want %d", ready, port, req.Settings.ProxyPort)
				}
				if routed := localBackendPort(proxy); routed != effectivePort {
					t.Fatalf("FF-ASSERT: proxy routes to %d, want effective listener %d", routed, effectivePort)
				}
				if backend := int(h.b.ollamaBackendPort.Load()); backend != effectivePort {
					t.Fatalf("FF-ASSERT: backend port %d, want %d", backend, effectivePort)
				}
				reread, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
				if err != nil || reread.EffectiveServerPort != effectivePort {
					t.Fatalf("FF-ASSERT: later read effective=%d, want %d", reread.EffectiveServerPort, effectivePort)
				}
				dup, errMsg := applyCall(t, h, caller, req)
				if errMsg != "" || dup != receipt || h.applies.Load() != 1 {
					t.Fatalf("FF-ASSERT: repeated requestId reapplied: same=%v applies=%d", dup == receipt, h.applies.Load())
				}
			})

			t.Run("valid coordinated move restarts off effective listener", func(t *testing.T) {
				h, caller := setup(t)
				effectivePort := listenLoopbackPort(t)
				h.setEffectivePort(effectivePort)
				req := h.request(t)
				req.Settings.ServerPort = reserveLoopbackPort(t)
				req.Settings.ProxyPort = effectivePort

				preview, errMsg := previewCall(t, h, caller, req)
				if errMsg != "" || !preview.Restart || len(preview.Errors) != 0 {
					t.Fatal("coordinated move preview did not allow the move with restart")
				}
				receipt, errMsg := applyCall(t, h, caller, req)
				if errMsg != "" || receipt.Phase != "succeeded" {
					t.Fatal("coordinated move did not succeed")
				}
				dup, errMsg := applyCall(t, h, caller, req)
				if errMsg != "" || dup != receipt || h.applies.Load() != 1 {
					t.Fatal("duplicate coordinated move changed the receipt or replayed the apply")
				}
				if ready, port := h.b.getProxy().Status(); !ready || port != effectivePort {
					t.Fatalf("proxy did not move onto vacated listener: ready=%v port=%d want=%d", ready, port, effectivePort)
				}
			})

			t.Run("proxy-only oMLX rejects effective listener and allows free port", func(t *testing.T) {
				h, caller := setup(t)
				effectivePort := listenLoopbackPort(t)
				h.launchMu.Lock()
				h.launch.Engine = "omlx"
				h.launch.LaunchText = ""
				h.launch.EffectivePort = effectivePort
				h.launchMu.Unlock()
				snap, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "omlx"}, "")
				if err != nil {
					t.Fatal("could not read oMLX settings before testing the occupied listener")
				}
				before := snap.Settings
				rejected := settings.Request{Engine: "omlx", ExpectedRevision: snap.Revision, RequestID: settingsID(), Settings: before}
				rejected.Settings.ProxyPort = effectivePort

				preview, errMsg := previewCall(t, h, caller, rejected)
				if errMsg != "" || preview.Restart || !strings.Contains(preview.Errors["ports"], "already in use") {
					t.Fatal("oMLX preview did not reject the occupied effective listener")
				}
				if _, errMsg := applyCall(t, h, caller, rejected); !strings.Contains(errMsg, "already in use") {
					t.Fatal("oMLX apply did not reject the occupied effective listener")
				}
				if h.applies.Load() != 0 {
					t.Fatalf("oMLX rejected apply mutated runtime: %d", h.applies.Load())
				}
				if len(h.recordedPortAttempts()) != 0 {
					t.Fatal("oMLX occupied-listener rejection attempted a proxy port write")
				}
				if ready, port := h.b.getOMLXProxy().Status(); !ready || port != before.ProxyPort {
					t.Fatalf("oMLX proxy changed after rejection: ready=%v port=%d want=%d", ready, port, before.ProxyPort)
				}

				valid := rejected
				valid.RequestID = settingsID()
				valid.Settings.ProxyPort = reserveLoopbackPort(t)
				preview, errMsg = previewCall(t, h, caller, valid)
				if errMsg != "" || preview.Restart || len(preview.Errors) != 0 {
					t.Fatal("oMLX preview did not allow the free proxy-only move")
				}
				receipt, errMsg := applyCall(t, h, caller, valid)
				if errMsg != "" || receipt.Phase != "succeeded" {
					t.Fatal("oMLX free proxy-only move did not succeed")
				}
				dup, errMsg := applyCall(t, h, caller, valid)
				if errMsg != "" || dup != receipt || h.applies.Load() != 1 {
					t.Fatal("duplicate oMLX proxy move changed the receipt or replayed the apply")
				}
			})

			t.Run("proxy-only oMLX rejects reported unbound effective listener", func(t *testing.T) {
				h, caller := setup(t)
				effectivePort := reserveLoopbackPort(t)
				if !tcpPortAvailable(effectivePort) {
					t.Fatalf("expected unbound effective listener port %d to be bindable", effectivePort)
				}
				h.launchMu.Lock()
				h.launch.Engine = "omlx"
				h.launch.LaunchText = ""
				h.launch.EffectivePort = effectivePort
				h.launchMu.Unlock()
				snap, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "omlx"}, "")
				if err != nil {
					t.Fatal("could not read oMLX settings before testing the reported listener")
				}
				before := snap.Settings
				rejected := settings.Request{Engine: "omlx", ExpectedRevision: snap.Revision, RequestID: settingsID(), Settings: before}
				rejected.Settings.ProxyPort = effectivePort

				preview, errMsg := previewCall(t, h, caller, rejected)
				if errMsg != "" || preview.Restart || !strings.Contains(preview.Errors["ports"], "already in use") {
					t.Fatal("oMLX preview did not reject the reported running listener")
				}
				if _, errMsg := applyCall(t, h, caller, rejected); !strings.Contains(errMsg, "already in use") {
					t.Fatal("oMLX apply did not reject the reported running listener")
				}
				if h.applies.Load() != 0 || len(h.recordedApplies()) != 0 {
					t.Fatal("oMLX reported-listener rejection mutated runtime")
				}
				if len(h.recordedPortAttempts()) != 0 {
					t.Fatal("oMLX reported-listener rejection attempted a proxy port write")
				}
				if ready, port := h.b.getOMLXProxy().Status(); !ready || port != before.ProxyPort {
					t.Fatalf("oMLX proxy changed after rejection: ready=%v port=%d want=%d", ready, port, before.ProxyPort)
				}
				reloaded, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "omlx"}, "")
				if err != nil || reloaded.Settings != before {
					t.Fatal("could not confirm persisted oMLX settings after reported-listener rejection")
				}
			})

			// Drive a failed apply through the fixture's inline rebind and compensation,
			// then reload the broker journal and reconcile without restarting a process.
			failedApplyFollowedByRestart := func(t *testing.T, wantRefusal bool, edit func(*settings.Config, int), fail func(*settingsHarness, settings.Config), disarm func(*settingsHarness)) {
				h, caller := setup(t)
				h.b.regCache = relay.NewRegistrationCache()
				effectivePort := listenLoopbackPort(t)
				h.setEffectivePort(effectivePort)
				req := h.request(t)
				previous := req.Settings
				edit(&req.Settings, effectivePort)
				candidate := req.Settings
				if candidate.ProxyPort == previous.ProxyPort {
					t.Fatal("FF-ASSERT: fixture candidate and previous proxy ports must differ")
				}
				assertRegistration := func() {
					t.Helper()
					regs := h.b.regCache.Snapshot()
					if len(regs) != 1 || regs[0].Service != noderec.ServiceOllama || regs[0].Port != previous.ProxyPort {
						t.Fatal("FF-ASSERT: registration did not identify the previous proxy")
					}
				}
				fail(h, candidate)

				receipt, errMsg := applyCall(t, h, caller, req)
				if errMsg != "" || receipt.Phase != "failed" || receipt.Revision != req.ExpectedRevision+1 {
					t.Fatal("FF-ASSERT: expected a failed receipt for the candidate revision")
				}
				proxy := h.b.getProxy()
				if ready, port := proxy.Status(); !ready || port != previous.ProxyPort {
					t.Fatalf("FF-ASSERT: previous proxy unavailable after compensation: ready=%v port=%d want=%d", ready, port, previous.ProxyPort)
				}
				snapshot, receipts, ok := h.snapshot("ollama")
				if !ok || snapshot.Settings != previous || snapshot.Phase != "failed" ||
					snapshot.Revision != receipt.Revision || snapshot.AppliedRevision != req.ExpectedRevision ||
					!snapshot.Running || snapshot.EffectiveServerPort != effectivePort || snapshot.EffectiveProxyPort != previous.ProxyPort ||
					receipts[req.RequestID] != receipt {
					t.Fatal("FF-ASSERT: failed snapshot did not preserve the previous running settings and failed receipt")
				}
				if localBackendPort(proxy) != effectivePort {
					t.Fatal("FF-ASSERT: compensation did not restore the usable route")
				}
				assertRegistration()

				appliesBeforeDuplicate := h.applies.Load()
				initialApplies := h.recordedApplies()
				initialAttempts := h.recordedPortAttempts()
				if appliesBeforeDuplicate != 1 || len(initialApplies) != 1 ||
					initialApplies[0].Engine != "ollama" || initialApplies[0].Settings != candidate {
					t.Fatal("FF-ASSERT: expected exactly one configure of the candidate")
				}
				wantCandidate := settingsProxyPortAttempt{engine: "ollama", port: candidate.ProxyPort, refused: wantRefusal}
				wantPrevious := settingsProxyPortAttempt{engine: "ollama", port: previous.ProxyPort}
				if len(initialAttempts) != 2 || initialAttempts[0] != wantCandidate || initialAttempts[1] != wantPrevious {
					t.Fatal("FF-ASSERT: expected the candidate decision followed by successful compensation")
				}
				dup, errMsg := applyCall(t, h, caller, req)
				if errMsg != "" || dup != receipt || h.applies.Load() != appliesBeforeDuplicate ||
					len(h.recordedApplies()) != len(initialApplies) || len(h.recordedPortAttempts()) != len(initialAttempts) {
					t.Fatal("FF-ASSERT: duplicate before reload changed the receipt or performed more writes")
				}

				disarm(h)
				if excluded := h.b.recoverEngineSettings(); len(excluded) != 0 {
					t.Fatal("FF-ASSERT: journal recovery excluded an engine")
				}
				recoveryApplies := h.recordedApplies()
				if len(recoveryApplies) <= len(initialApplies) {
					t.Fatal("FF-ASSERT: journal recovery did not reconcile the failed engine")
				}
				for _, call := range recoveryApplies[len(initialApplies):] {
					if call.Engine != "ollama" || call.Settings == candidate || call.Settings != previous || call.Resume {
						t.Fatal("FF-ASSERT: journal recovery did not converge only previous settings without resume")
					}
				}
				recoveryAttempts := h.recordedPortAttempts()
				if len(recoveryAttempts) <= len(initialAttempts) {
					t.Fatal("FF-ASSERT: journal recovery did not write the previous proxy port")
				}
				for _, attempt := range recoveryAttempts[len(initialAttempts):] {
					if attempt != wantPrevious {
						t.Fatal("FF-ASSERT: journal recovery attempted something other than an accepted previous proxy binding")
					}
				}
				restored, receipts, ok := h.snapshot("ollama")
				if !ok || restored.Settings != previous || restored.Phase != "failed" || receipts[req.RequestID] != receipt ||
					restored.Revision != snapshot.Revision || restored.AppliedRevision != snapshot.AppliedRevision ||
					!restored.Running || restored.EffectiveServerPort != effectivePort || restored.EffectiveProxyPort != previous.ProxyPort {
					t.Fatal("FF-ASSERT: journal recovery changed the failed receipt, revisions, or restored settings and listeners")
				}
				if ready, port := proxy.Status(); !ready || port != previous.ProxyPort {
					t.Fatalf("FF-ASSERT: previous proxy unavailable after recovery: ready=%v port=%d want=%d", ready, port, previous.ProxyPort)
				}
				if len(h.b.regCache.Snapshot()) != 0 {
					t.Fatal("FF-ASSERT: recovery registered the proxy before health refresh")
				}
				if localBackendPort(proxy) != 0 {
					t.Fatal("FF-ASSERT: recovery exposed a usable route before health refresh")
				}
				transport := &recoveryHealthTransport{
					url:    fmt.Sprintf("http://localhost:%d/", effectivePort),
					status: http.StatusOK,
				}
				h.b.reconcileAdvertise(&http.Client{Transport: transport, Timeout: time.Second})
				if transport.calls.Load() != 1 || transport.unexpected.Load() {
					t.Fatal("FF-ASSERT: health refresh did not probe exactly the effective listener")
				}
				if localBackendPort(proxy) != effectivePort {
					t.Fatal("FF-ASSERT: health refresh did not restore the effective local route")
				}

				assertRegistration()

				appliesBeforeDuplicate = h.applies.Load()
				recordedBeforeDuplicate := len(h.recordedApplies())
				portsBeforeDuplicate := len(h.recordedPortAttempts())
				dupAfterRecovery, errMsg := applyCall(t, h, caller, req)
				if errMsg != "" || dupAfterRecovery != receipt || h.applies.Load() != appliesBeforeDuplicate ||
					len(h.recordedApplies()) != recordedBeforeDuplicate || len(h.recordedPortAttempts()) != portsBeforeDuplicate {
					t.Fatal("FF-ASSERT: duplicate after recovery changed the receipt or performed more writes")
				}
			}

			// The fixture accepts the candidate port, then simulates a later
			// apply failure and compensates to the previous port inline.
			t.Run("failure after successful rebind followed by restart never replays candidate", func(t *testing.T) {
				failedApplyFollowedByRestart(t, false,
					func(c *settings.Config, effectivePort int) {
						c.ServerPort = reserveLoopbackPort(t)
						c.ProxyPort = effectivePort
					},
					func(h *settingsHarness, _ settings.Config) { h.fail.Store(true) },
					func(h *settingsHarness) { h.fail.Store(false) })
			})

			// The proxy itself refuses the candidate port: the rebind fails at
			// set-port and the proxy never leaves its previous listener.
			t.Run("rejected proxy set-port followed by restart never replays candidate", func(t *testing.T) {
				failedApplyFollowedByRestart(t, true,
					func(c *settings.Config, _ int) { c.ProxyPort = reserveLoopbackPort(t) },
					func(h *settingsHarness, candidate settings.Config) { h.rejectSetPort.Store(int32(candidate.ProxyPort)) },
					func(*settingsHarness) {})
			})
		})
	}
}
