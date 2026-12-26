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
	// It succeeded once, so a later difference is left alone.
	b.engineConfigMu.Lock()
	delete(b.engineSettings, "ollama")
	b.engineConfigMu.Unlock()
	repairJournal(t, path)
	seedRecord(t, b, "ollama", settings.Config{ServerPort: managedOllamaFacadePort, ProxyPort: 12345})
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
