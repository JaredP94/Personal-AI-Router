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
		t.Fatal("could not restore the test journal")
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

func TestRepairFollowsOnlyAnAuthoritativeSavedPort(t *testing.T) {
	for name, tc := range map[string]struct {
		engine                              string
		record, memory, savedOverride, want int
	}{
		"ollama moved":          {"ollama", 11434, 11434, 11435, 11435},
		"ollama memory stale":   {"ollama", 11435, 11434, 11435, 11435},
		"ollama no override":    {"ollama", 11436, 11435, 0, 11436},
		"lmstudio moved":        {"lmstudio", 1234, 1234, 1235, 1235},
		"lmstudio memory stale": {"lmstudio", 1235, 1234, 1235, 1235},
		"lmstudio no override":  {"lmstudio", 1234, 1235, 0, 1234},
		"omlx":                  {"omlx", 11434, 8001, 8001, 11434},
		"llamacpp":              {"llamacpp", 1234, 8001, 8001, 1234},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSettingsHarness(t)
			setLaunchPort(h, tc.memory)
			h.savedPort.Store(int32(tc.savedOverride))
			seedRecord(t, h.b, tc.engine, settings.Config{ServerPort: tc.record, ProxyPort: 12345})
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
	b.initSavedPortMigration()
	setLaunchPort(h, 11435)
	h.savedPort.Store(11435)
	path := breakJournal(t, b)
	b.restoreEnabledEnginesAfterPortGate(context.Background())
	if b.portMigrationOver("ollama") {
		t.Fatal("an unreadable journal completed migration")
	}
	repairJournal(t, path)
	seedRecord(t, b, "ollama", settings.Config{ServerPort: managedOllamaFacadePort, ProxyPort: 12345})
	if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != managedOllamaFacadePort {
		t.Fatal("the stale record was not seeded before repair")
	}
	b.repeatSavedPortRepair(context.Background())
	if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != 11435 {
		t.Fatal("the repeated repair did not update the record")
	}
	// It succeeded once, so a later difference is left alone. The record changes
	// in one step: a refresh that met an empty journal would save its own first.
	if back, err := followServerPort(b.clusterManagerConfigDir(), "ollama", 11435, managedOllamaFacadePort); err != nil || !back {
		t.Fatalf("put the old port back: changed %v failed %v", back, err != nil)
	}
	b.repeatSavedPortRepair(context.Background())
	if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != managedOllamaFacadePort {
		t.Fatalf("a finished repair ran again: saved server port = %d", got)
	}
}

func TestRepairIsRepeatedAfterAFailedOverrideRead(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	openPortGates(b)
	b.initSavedPortMigration()
	var answers atomic.Bool
	b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
		if method != "engine:saved-port" {
			return map[string]any{}, ""
		}
		if !answers.Load() {
			return nil, "fixture could not read the override"
		}
		return map[string]int{"port": 11435}, ""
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
	b.initSavedPortMigration()
	setLaunchPort(h, managedOllamaFacadePort)
	if got := cutoverGet(t, h); got.Settings.ServerPort != managedOllamaFacadePort || got.Revision != 0 {
		t.Fatalf("answer before the pass: port %d revision %d", got.Settings.ServerPort, got.Revision)
	}
	if hasRecord(t, b, "ollama") {
		t.Fatal("a first record was saved before the first repair pass was over")
	}
	// The pass ends between the read of the port and the save.
	hook := func() { b.repairSavedPorts(context.Background()) }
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
func lateLaunchManager(t *testing.T, b *Broker, port int) (worker *rpcWorker, asked, release chan struct{}) {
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
					select {
					case <-release:
						_ = codec.Respond(msg.ID, launch)
					case <-time.After(5 * time.Second):
						_ = codec.RespondError(msg.ID, -32000, "held launch reply timed out")
					}
				}()
				continue
			case "internal:set-port":
				out := fixtureOllamaJournaledMove(t, b, worker, port, msg.Params)
				if out.Settled {
					port = out.SavedPort
				}
				_ = codec.Respond(msg.ID, out)
				continue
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
	b.initSavedPortMigration()
	worker, asked, release := lateLaunchManager(t, b, managedOllamaFacadePort)
	b.setEngineMgr(worker)
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	type heldReply struct {
		snapshot settings.Snapshot
		err      error
	}
	answered := make(chan heldReply, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		snapshot, err := b.getEngineSettings(ctx, settings.Request{Engine: "ollama"}, "")
		answered <- heldReply{snapshot, err}
	}()
	select {
	case <-asked:
	case <-ctx.Done():
		t.Fatal("the first get did not ask for launch settings")
	}
	b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	if !isClosed(b.ollamaPortReady) || b.ollamaBackendPort.Load() != 11436 {
		t.Fatalf("the managed move did not finish: backend %d", b.ollamaBackendPort.Load())
	}
	b.restoreEnabledEnginesAfterPortGate(context.Background())
	if !b.portMigrationOver("ollama") {
		t.Fatal("Ollama migration did not finish")
	}
	close(release)
	released = true
	select {
	case reply := <-answered:
		// Startup recovery now sees the move's durable record even before
		// the first read returns. The generation check must prefer it to
		// the held provisional answer; the old answer can never seed.
		if reply.err != nil || reply.snapshot.Revision != 2 || reply.snapshot.Settings.ServerPort != 11436 {
			t.Fatalf("the held read did not return the settled revision: revision %d, port %d", reply.snapshot.Revision, reply.snapshot.Settings.ServerPort)
		}
	case <-ctx.Done():
		t.Fatal("the first get did not return")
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
			b.initSavedPortMigration()
			setLaunchPort(h, 11435)
			h.savedPort.Store(11435)
			b.restoreEnabledEnginesAfterPortGate(context.Background())
			if !b.portMigrationOver("ollama") || hasRecord(t, b, "ollama") {
				t.Fatal("the first repair pass did not end without a record")
			}
			seedRecord(t, b, "ollama", settings.Config{ServerPort: managedOllamaFacadePort, ProxyPort: 12345})
			if explicit {
				if _, err := updateSettingsRecord(b.clusterManagerConfigDir(), "ollama", false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
					record.Explicit = true
					return record, nil
				}); err != nil {
					t.Fatal("could not mark the record explicit")
				}
			}
			if record := savedRecord(t, b, "ollama"); record.Snapshot.Settings.ServerPort != managedOllamaFacadePort || record.Explicit != explicit {
				t.Fatal("the stale record was not seeded before refresh")
			}
			runRefresh(t, b)
			eventuallyTrue(t, "the completed repair pass", func() bool {
				b.engineConfigMu.Lock()
				defer b.engineConfigMu.Unlock()
				return !b.savedPortsUnrepaired["ollama"]
			})
			want := 11435
			if explicit {
				want = managedOllamaFacadePort
			}
			if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != want {
				t.Fatalf("the completed repair pass saved port %d, want %d", got, want)
			}
		})
	}
}

func noRestorePending(t *testing.T, h *settingsHarness, wantRequests int32) {
	t.Helper()
	b := h.b
	b.engineConfigMu.Lock()
	pending := len(b.restoreLeftOut)
	b.engineConfigMu.Unlock()
	if pending != 0 {
		t.Fatal("a restore is still pending")
	}
	// The fixture reads requests and notifications in order. Wait for a
	// reply so all preceding restore frames have been counted.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": "ollama"}, nil); err != nil {
		t.Fatal("could not confirm delivery of prior manager requests")
	}
	if got := h.restoreRequests.Load(); got != wantRequests {
		t.Fatalf("sent %d restore requests, want %d", got, wantRequests)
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
	eventuallyTrue(t, "the end of deferred restoration", func() bool {
		b.engineConfigMu.Lock()
		defer b.engineConfigMu.Unlock()
		return len(b.restoreLeftOut) == 0
	})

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
	noRestorePending(t, h, 1+int32(len(managedSettingsEngines)))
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
	b.setEngineMgr(droppedOllamaMoveWorker(t, true))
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
