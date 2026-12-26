// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/appdir"
	settings "nvpair-shared/enginesettings"
)

func setLaunchPort(h *settingsHarness, port int) {
	h.launchMu.Lock()
	defer h.launchMu.Unlock()
	h.launch.ServerPort, h.launch.EffectivePort = port, port
}

func openPortGates(b *Broker) {
	b.ollamaPortReady, b.lmstudioPortReady = make(chan struct{}), make(chan struct{})
	close(b.ollamaPortReady)
	close(b.lmstudioPortReady)
}

func repairJournal(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hasRecord(t *testing.T, b *Broker, engine string) bool {
	t.Helper()
	view, err := readSettingsJournal(b.clusterManagerConfigDir())
	if err != nil {
		t.Fatalf("journal: %v", err)
	}
	return view[engine] != nil
}

func TestRepairFollowsOnlyAMoveAwayFromTheManagedPort(t *testing.T) {
	for name, tc := range map[string]struct {
		engine                  string
		saved, configured, want int
	}{
		"ollama moved":            {"ollama", managedOllamaFacadePort, 11435, 11435},
		"ollama saved elsewhere":  {"ollama", 11435, managedOllamaFacadePort, 11435},
		"ollama two other ports":  {"ollama", 11436, 11435, 11436},
		"lmstudio moved":          {"lmstudio", managedLMStudioFacadePort, 1235, 1235},
		"lmstudio elsewhere":      {"lmstudio", 1235, managedLMStudioFacadePort, 1235},
		"ollama port on lmstudio": {"lmstudio", managedOllamaFacadePort, 1235, managedOllamaFacadePort},
		"omlx":                    {"omlx", managedOllamaFacadePort, 8001, managedOllamaFacadePort},
		"llamacpp":                {"llamacpp", managedLMStudioFacadePort, 8001, managedLMStudioFacadePort},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSettingsHarness(t)
			setLaunchPort(h, tc.configured)
			seedRecord(t, h.b, tc.engine, settings.Config{ServerPort: tc.saved, ProxyPort: 12345})
			h.b.repairSavedPorts(context.Background())
			if got := savedRecord(t, h.b, tc.engine).Snapshot.Settings.ServerPort; got != tc.want {
				t.Fatalf("saved server port = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestRepairIsRepeatedAfterAFailedJournalRead(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	openPortGates(b)
	b.savedPortsRepaired = make(chan struct{})
	setLaunchPort(h, 11435)
	path := breakJournal(t, b)
	b.restoreEnabledEnginesAfterPortGate(context.Background())
	if !isClosed(b.savedPortsRepaired) {
		t.Fatal("the first repair pass did not end")
	}
	repairJournal(t, path)
	seedRecord(t, b, "ollama", settings.Config{ServerPort: managedOllamaFacadePort, ProxyPort: 12345})
	runRefresh(t, b)
	eventuallyTrue(t, "the repeated repair", func() bool {
		return savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort == 11435
	})
	// It succeeded once, so a later difference is left alone. The record changes
	// in one step: a refresh that met an empty journal would save its own first.
	if back, err := followServerPort(b.clusterManagerConfigDir(), "ollama", 11435, managedOllamaFacadePort); err != nil || !back {
		t.Fatalf("put the old port back: changed %v failed %v", back, err != nil)
	}
	b.wakeEngineRefresh("settings")
	time.Sleep(300 * time.Millisecond)
	if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != managedOllamaFacadePort {
		t.Fatalf("a finished repair ran again: saved server port = %d", got)
	}
}

func TestRepairIsRepeatedAfterAFailedLaunchRead(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	openPortGates(b)
	b.savedPortsRepaired = make(chan struct{})
	var answers atomic.Bool
	b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
		if method != "engine:get-launch" {
			return map[string]any{}, ""
		}
		if !answers.Load() {
			return nil, "fixture has no launch yet"
		}
		return settings.LaunchState{Engine: "ollama", ServerPort: 11435, EffectivePort: 11435, Editable: true, Format: "pair-arguments-v1"}, ""
	}))
	seedRecord(t, b, "ollama", settings.Config{ServerPort: managedOllamaFacadePort, ProxyPort: 12345})
	b.restoreEnabledEnginesAfterPortGate(context.Background())
	if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != managedOllamaFacadePort {
		t.Fatalf("saved server port without an answer = %d", got)
	}
	answers.Store(true)
	runRefresh(t, b)
	eventuallyTrue(t, "the repeated repair", func() bool {
		return savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort == 11435
	})
}

func TestNoFirstRecordBeforeTheFirstRepairPass(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	b.savedPortsRepaired = make(chan struct{})
	setLaunchPort(h, managedOllamaFacadePort)
	if got := cutoverGet(t, h); got.Settings.ServerPort != managedOllamaFacadePort || got.Revision != 1 {
		t.Fatalf("answer before the pass: port %d revision %d", got.Settings.ServerPort, got.Revision)
	}
	if hasRecord(t, b, "ollama") {
		t.Fatal("a first record was saved before the first repair pass was over")
	}
	// The pass ends between the read of the port and the save.
	hook := func() { close(b.savedPortsRepaired) }
	h.onGetLaunch.Store(&hook)
	cutoverGet(t, h)
	h.onGetLaunch.Store(nil)
	if hasRecord(t, b, "ollama") {
		t.Fatal("a port read before the end of the pass was saved")
	}
	setLaunchPort(h, 11435)
	if got := cutoverGet(t, h); got.Settings.ServerPort != 11435 {
		t.Fatalf("answer after the pass: port %d", got.Settings.ServerPort)
	}
	if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != 11435 {
		t.Fatalf("first record has port %d", got)
	}
}

// lateLaunchManager answers the first get-launch with the port of that moment,
// but only once release is closed.
func lateLaunchManager(t *testing.T, port int) (worker *rpcWorker, asked, release chan struct{}) {
	t.Helper()
	worker, codec := newTestRPCWorkerPipe(t)
	worker.done = make(chan struct{})
	asked, release = make(chan struct{}), make(chan struct{})
	go func() {
		first := true
		for {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			if !msg.IsRequest() {
				continue
			}
			var params struct {
				Engine string `json:"engine"`
				Port   int    `json:"port"`
			}
			_ = json.Unmarshal(msg.Params, &params)
			switch msg.Method {
			case "engine:get-launch":
				launch := settings.LaunchState{Engine: params.Engine, ServerPort: port, EffectivePort: port, Editable: true, Format: "pair-arguments-v1"}
				if !first {
					_ = codec.Respond(msg.ID, launch)
					continue
				}
				first = false
				go func() {
					close(asked)
					<-release
					_ = codec.Respond(msg.ID, launch)
				}()
				continue
			case "internal:set-port":
				port = params.Port
			}
			_ = codec.Respond(msg.ID, map[string]any{"running": false, "port": port})
		}
	}()
	return worker, asked, release
}

// The answer to a get-settings can be older than the managed move and the first
// repair pass. It must not become the first record.
func TestLateFirstReadDoesNotSaveTheOldPort(t *testing.T) {
	h, _ := pendingOllama(t)
	b := h.b
	saveSettingsHarnessProxyPort(t, "ollama", managedOllamaFacadePort)
	b.lmstudioPortReady = make(chan struct{})
	close(b.lmstudioPortReady)
	b.savedPortsRepaired = make(chan struct{})
	worker, asked, release := lateLaunchManager(t, managedOllamaFacadePort)
	b.setEngineMgr(worker)
	answered := make(chan error, 1)
	go func() {
		_, err := b.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
		answered <- err
	}()
	<-asked
	b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	if !isClosed(b.ollamaPortReady) || b.ollamaBackendPort.Load() != 11436 {
		t.Fatalf("the managed move did not finish: backend %d", b.ollamaBackendPort.Load())
	}
	b.restoreEnabledEnginesAfterPortGate(context.Background())
	if !isClosed(b.savedPortsRepaired) {
		t.Fatal("the first repair pass did not end")
	}
	close(release)
	if err := <-answered; err != nil {
		t.Fatalf("the held get-settings failed: %v", err)
	}
	seen := cutoverGet(t, h)
	if seen.Settings.ServerPort != 11436 {
		t.Fatalf("%s editable %v saved %d/%d effective %d/%d", seen.Phase, seen.Editable, seen.Settings.ServerPort,
			seen.Settings.ProxyPort, seen.EffectiveServerPort, seen.EffectiveProxyPort)
	}
	if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != 11436 {
		t.Fatalf("first record has port %d", got)
	}
}

// Another PAIR process, whose manager still has the port of before the move,
// can save the first record after this process finished its first pass.
func TestLateFirstRecordOfAnotherProcessIsRepaired(t *testing.T) {
	for name, explicit := range map[string]bool{"first record": false, "explicit record": true} {
		t.Run(name, func(t *testing.T) {
			h := newSettingsHarness(t)
			b := h.b
			openPortGates(b)
			b.savedPortsRepaired = make(chan struct{})
			setLaunchPort(h, 11435)
			b.restoreEnabledEnginesAfterPortGate(context.Background())
			if !isClosed(b.savedPortsRepaired) || hasRecord(t, b, "ollama") {
				t.Fatal("the first repair pass did not end without a record")
			}
			if !explicit {
				runRefresh(t, b)
			}
			seedRecord(t, b, "ollama", settings.Config{ServerPort: managedOllamaFacadePort, ProxyPort: 12345})
			if explicit {
				if _, err := updateSettingsRecord(b.clusterManagerConfigDir(), "ollama", false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
					record.Explicit = true
					return record, nil
				}); err != nil {
					t.Fatalf("mark the record: %v", err)
				}
				runRefresh(t, b)
			}
			saved := func() int {
				b.wakeEngineRefresh("settings")
				return savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort
			}
			if !explicit {
				eventuallyTrue(t, "the repair of the late first record", func() bool { return saved() == 11435 })
				return
			}
			for range 10 {
				if got := saved(); got != managedOllamaFacadePort {
					t.Fatalf("an explicit choice was changed to %d", got)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

func noRestoreRequest(t *testing.T, h *settingsHarness) {
	t.Helper()
	for quiet := time.After(500 * time.Millisecond); ; {
		select {
		case msg := <-h.notifications:
			if msg.Method == restoreEnabledEnginesMethod {
				t.Fatal("an unexpected restore request reached the manager")
			}
		case <-quiet:
			return
		}
	}
}

func TestEnginesLeftOutAtStartAreRestoredOnce(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	openPortGates(b)
	path := breakJournal(t, b)
	b.restoreEnabledEnginesAfterPortGate(context.Background())
	if excluded := settingsRestoreNotification(t, h); len(excluded) != len(managedSettingsEngines) {
		t.Fatalf("%d engines left out at start", len(excluded))
	}
	repairJournal(t, path)
	runRefresh(t, b)
	restored := map[string]bool{}
	for range managedSettingsEngines {
		excluded := settingsRestoreNotification(t, h)
		if len(excluded) != len(managedSettingsEngines)-1 {
			t.Fatalf("a later request leaves out %d engines", len(excluded))
		}
		for _, engine := range managedSettingsEngines {
			if !slices.Contains(excluded, engine) {
				restored[engine] = true
			}
		}
	}
	if len(restored) != len(managedSettingsEngines) {
		t.Fatalf("%d different engines restored", len(restored))
	}
	noRestoreRequest(t, h)

	// A block during the session starts nothing.
	breakJournal(t, b)
	_ = b.finishPortOperationWithin(context.Background(), "ollama", portFenceTimeout)
	if !blockedEngine(b, "ollama") {
		t.Fatal("an unreadable journal did not block the engine")
	}
	repairJournal(t, path)
	eventuallyTrue(t, "the end of the later block", func() bool {
		b.wakeEngineRefresh("settings")
		return !blockedEngine(b, "ollama")
	})
	noRestoreRequest(t, h)
}

func TestReplacedProxyEndsItsBindFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		after time.Duration
		limit time.Duration
	}{
		"before":     {0, time.Second},
		"in between": {200 * time.Millisecond, 2 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSettingsHarness(t)
			b := h.b
			breakJournal(t, b)
			generation := b.lmstudioProxyGeneration.Load()
			if tc.after == 0 {
				b.lmstudioProxyGeneration.Add(1)
			} else {
				defer time.AfterFunc(tc.after, func() { b.lmstudioProxyGeneration.Add(1) }).Stop()
			}
			started := time.Now()
			b.recoverProxyBindFailure("lmstudio", generation, 23456)
			if took := time.Since(started); took > tc.limit {
				t.Fatalf("the replaced proxy held the port operation for %s", took.Round(time.Millisecond))
			}
			if b.lmstudioProxyStartupPort.Load() != 0 {
				t.Fatal("a replaced proxy chose a port")
			}
		})
	}
}

func TestUnreadableJournalLeavesASettledOllamaAlone(t *testing.T) {
	entries := map[string]func(*Broker){
		"ready":     func(b *Broker) { b.reconcileProxyPortOnReady(managedOllamaFacadePort) },
		"reconcile": func(b *Broker) { b.reconcileCurrentOllamaPorts(managedOllamaFacadePort) },
	}
	for name, run := range entries {
		t.Run(name, func(t *testing.T) {
			h, proxy := pendingOllama(t)
			b := h.b
			b.managedOllamaBackend.Store(0)
			b.ollamaBackendPort.Store(11435)
			breakJournal(t, b)
			run(b)
			if !isClosed(b.ollamaPortReady) {
				t.Fatal("the ownership gate stayed closed")
			}
			if !b.managedOllamaFacade.Load() {
				t.Fatal("managed mode ended without a need to move")
			}
			if _, port := proxy.Status(); port != managedOllamaFacadePort {
				t.Fatalf("the proxy left the compatibility port for %d", port)
			}
			if !blockedEngine(b, "ollama") {
				t.Fatal("the read error was not reported")
			}
		})
		t.Run(name+" on the compatibility port", func(t *testing.T) {
			h, proxy := pendingOllama(t)
			h.b.managedOllamaBackend.Store(0)
			breakJournal(t, h.b)
			run(h.b)
			assertBlockedOllama(t, h.b, proxy)
		})
	}
}

// With an unreadable journal a saved proxy port may be an explicit choice, so
// the proxy keeps it, busy or not. Without one the engine's port is avoided.
func TestUnreadableJournalAtStartKeepsASavedProxyPort(t *testing.T) {
	for name, tc := range map[string]struct{ saved, busy bool }{
		"saved":          {saved: true},
		"saved and busy": {saved: true, busy: true},
		"not saved":      {},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSettingsHarness(t)
			b := h.b
			b.ollamaPortReady = make(chan struct{})
			breakJournal(t, b)
			saved := persistedProxyPort("ollama")
			if saved == 0 {
				t.Fatal("the fixture has no saved proxy port")
			}
			if tc.busy {
				ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(saved)))
				if err != nil {
					t.Fatal("hold the saved port")
				}
				defer ln.Close()
			}
			if !tc.saved {
				path, err := appdir.Path("proxy-port.json")
				if err != nil || os.Remove(path) != nil {
					t.Fatal("remove the saved port")
				}
			}
			b.prepareManagedOllamaFacade()
			if !isClosed(b.ollamaPortReady) {
				t.Fatal("the ownership gate stayed closed")
			}
			chosen := int(b.ollamaProxyStartupPort.Load())
			if tc.saved && chosen != 0 {
				t.Fatalf("port %d stands in for the saved port", chosen)
			}
			if !tc.saved && chosen <= managedOllamaBackendStart {
				t.Fatalf("startup port without a saved port = %d", chosen)
			}
		})
	}
}

func givenUpOllamaMove(t *testing.T) *Broker {
	t.Helper()
	h, _ := pendingOllama(t)
	b := h.b
	b.ollamaBackendPort.Store(11435)
	gone := statusWorker(t, func(string) (any, string) { return nil, "" })
	gone.peer.Close()
	close(gone.done)
	b.setEngineMgr(gone)
	b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	if !b.ollamaBackendUnconfirmed.Load() {
		t.Fatal("the given-up move left a confirmed port")
	}
	return b
}

// respawnOllamaManager sets a manager whose first status calls fail.
func respawnOllamaManager(t *testing.T, b *Broker, failures int32) *atomic.Int32 {
	t.Helper()
	asked := new(atomic.Int32)
	b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
		if method == "engine:status" && asked.Add(1) <= failures {
			return nil, "fixture has no status yet"
		}
		return map[string]any{"running": false, "port": 11436}, ""
	}))
	b.reconcileOllamaAfterEngineManagerReady()
	return asked
}

func TestEnginePortAfterAGivenUpMoveSurvivesAFailedStatus(t *testing.T) {
	b := givenUpOllamaMove(t)
	respawnOllamaManager(t, b, 1)
	eventuallyTrue(t, "the read of the engine port", func() bool {
		return b.ollamaBackendPort.Load() == 11436 && !b.ollamaBackendUnconfirmed.Load()
	})
}

func TestEnginePortStaysUnconfirmedWithoutAnAnswer(t *testing.T) {
	b := givenUpOllamaMove(t)
	asked := respawnOllamaManager(t, b, 1000)
	eventuallyTrue(t, "the last status call", func() bool { return asked.Load() > int32(len(journalRetryDelays)) })
	b.beginPortOperation("ollama")() // the read has ended
	if !b.ollamaBackendUnconfirmed.Load() {
		t.Fatal("a failed read confirmed the port")
	}
	respawnOllamaManager(t, b, 0)
	eventuallyTrue(t, "the read by the next manager", func() bool {
		return b.ollamaBackendPort.Load() == 11436 && !b.ollamaBackendUnconfirmed.Load()
	})
}

func lastLMStudioPush(h *settingsHarness) (last proxyLocalBackend, ok bool) {
	h.pushMu.Lock()
	defer h.pushMu.Unlock()
	for _, push := range h.pushes {
		if push.Engine == "lmstudio" {
			last, ok = push, true
		}
	}
	return last, ok
}

func blockLMStudio(t *testing.T, h *settingsHarness) {
	t.Helper()
	h.b.engineConfigMu.Lock()
	h.b.finishSettingsRecoveryLocked("lmstudio", false)
	h.b.engineConfigMu.Unlock()
	eventuallyTrue(t, "the unavailable push", func() bool {
		last, ok := lastLMStudioPush(h)
		return ok && !last.Healthy && last.Port == 0
	})
}

func runningLMStudio(t *testing.T) (*settingsHarness, int) {
	t.Helper()
	h := newSettingsHarness(t)
	h.b.lmstudioPortReady = make(chan struct{})
	h.b.setEngineMgr(statusWorker(t, func(string) (any, string) {
		return map[string]any{"running": true, "port": 23456}, ""
	}))
	_, port := h.b.getLMStudioProxy().Status()
	return h, port
}

func TestReadyLMStudioProxyRespectsABlock(t *testing.T) {
	h, port := runningLMStudio(t)
	blockLMStudio(t, h)
	h.b.reconcileLMStudioProxyPortOnReady(port)
	if last, ok := lastLMStudioPush(h); !ok || last.Healthy {
		t.Fatalf("last push healthy=%v found=%v", last.Healthy, ok)
	}
	if !isClosed(h.b.lmstudioPortReady) {
		t.Fatal("the ownership gate stayed closed")
	}
}

func TestLateReadyLMStudioProxyDoesNotReplaceNewerBlock(t *testing.T) {
	h, port := runningLMStudio(t)
	first := true
	h.b.testBeforeBackendPush = func(healthy bool) {
		if healthy && first {
			first = false
			blockLMStudio(t, h)
		}
	}
	h.b.reconcileLMStudioProxyPortOnReady(port)
	if first {
		t.Fatal("the available push was never decided")
	}
	if last, ok := lastLMStudioPush(h); !ok || last.Healthy {
		t.Fatalf("last push healthy=%v found=%v", last.Healthy, ok)
	}
}
