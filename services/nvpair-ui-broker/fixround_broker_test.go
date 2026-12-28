// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	settings "nvpair-shared/enginesettings"
)

const pendingRefusal = "Ollama port setup is still reconciling; retry"

func seedRecord(t *testing.T, b *Broker, engine string, config settings.Config) {
	t.Helper()
	if _, err := seedSettings(b.clusterManagerConfigDir(), "target", engine, config); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func savedRecord(t *testing.T, b *Broker, engine string) *engineSettingsRecord {
	t.Helper()
	view, err := readSettingsJournal(b.clusterManagerConfigDir())
	if err != nil || view[engine] == nil {
		t.Fatalf("journal record: %v", err)
	}
	return view[engine]
}

func breakJournal(t *testing.T, b *Broker) string {
	t.Helper()
	dir := b.clusterManagerConfigDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal("could not initialize the test journal directory")
	}
	path := filepath.Join(dir, journalFileName)
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal("could not write the damaged test journal")
	}
	return path
}

func eventuallyTrue(t *testing.T, what string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !check(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s never happened", what)
		}
	}
}

func blockedEngine(b *Broker, engine string) bool {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	return b.settingsRecoveryBlocked[engine]
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestManagedMoveUpdatesSeededOllamaRecord(t *testing.T) {
	h, _ := recoveryWorker(t, nil)
	seedRecord(t, h.b, "ollama", settings.Config{ServerPort: 11435, ProxyPort: managedOllamaFacadePort})
	h.b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	record := savedRecord(t, h.b, "ollama")
	if got := record.Snapshot.Settings.ServerPort; got != 11436 {
		t.Fatalf("saved server port after the managed move = %d, want 11436", got)
	}
	if record.Snapshot.Revision != 2 || record.Snapshot.AppliedRevision != 2 || record.Explicit {
		t.Fatalf("record revision %d applied %d explicit %v", record.Snapshot.Revision, record.Snapshot.AppliedRevision, record.Explicit)
	}
}

func TestManagedMoveUpdatesSeededLMStudioRecord(t *testing.T) {
	worker, workerCodec := newTestRPCWorkerPipe(t)
	engine, engineCodec := newTestRPCWorkerPipe(t)
	b := &Broker{codec: NewCodec(&bytes.Buffer{}), nodeID: "target", lmstudioPortReady: make(chan struct{}),
		clusterDir: filepath.Join(privateDir(t), "cluster")}
	b.setSettings(worker)
	b.setEngineMgr(engine)
	seedRecord(t, b, "lmstudio", settings.Config{ServerPort: managedLMStudioFacadePort, ProxyPort: 12345})
	go func() {
		if msg, err := workerCodec.Read(); err == nil {
			_ = workerCodec.Respond(msg.ID, map[string]bool{"value": true})
		}
	}()
	go func() {
		status, err := engineCodec.Read()
		if err != nil {
			return
		}
		_ = engineCodec.Respond(status.ID, ollamaPortStatus{Running: true, Port: managedLMStudioFacadePort})
		saved, err := engineCodec.Read()
		if err != nil {
			return
		}
		_ = engineCodec.Respond(saved.ID, map[string]int{"port": managedLMStudioFacadePort})
		if move, err := engineCodec.Read(); err == nil {
			respondLMStudioJournaledMove(t, b, engine, engineCodec, move)
		}
	}()
	b.prepareManagedLMStudioFacadeWithPortCheck(func(port int) bool {
		return port == managedLMStudioFacadePort || port == managedLMStudioBackendStart
	})
	r := savedRecord(t, b, "lmstudio")
	if !mirrorsConfiguration(r) || r.Snapshot.Revision != 2 || r.Snapshot.AppliedRevision != 2 || r.Snapshot.Settings.ServerPort != managedLMStudioBackendStart {
		t.Fatal("seeded LM Studio journal did not settle as a mirror at the new port and revision")
	}
}

func TestStartupMigrationChangesOnlyMirrorRecords(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*engineSettingsRecord)
		repairs bool
	}{
		"idle":      {func(*engineSettingsRecord) {}, true},
		"succeeded": {func(r *engineSettingsRecord) { r.Snapshot.Phase = "succeeded" }, true},
		"explicit":  {func(r *engineSettingsRecord) { r.Explicit = true }, false},
		"applying":  {func(r *engineSettingsRecord) { r.Snapshot.Phase, r.Attempt = "applying", "attempt" }, false},
		"attempt":   {func(r *engineSettingsRecord) { r.Attempt = "attempt" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSettingsHarness(t)
			b := h.b
			b.ollamaPortReady, b.lmstudioPortReady = make(chan struct{}), make(chan struct{})
			close(b.ollamaPortReady)
			close(b.lmstudioPortReady)
			stale := managedOllamaFacadePort
			record := &engineSettingsRecord{Snapshot: settings.Snapshot{NodeID: "target", Engine: "ollama", Revision: 1, AppliedRevision: 1, Phase: "idle",
				Settings: settings.Config{ServerPort: stale, ProxyPort: configuredProxyPort("ollama")}}, Receipts: map[string]settingsReceipt{}}
			record.Previous = record.Snapshot.Settings
			tc.change(record)
			b.engineSettings = map[string]*engineSettingsRecord{"ollama": record}
			saveSettings(t, b)
			b.engineSettings = nil
			h.savedPort.Store(int32(h.launch.ServerPort))
			b.initSavedPortMigration()
			b.migrateSavedPorts(context.Background())
			want := stale
			if tc.repairs {
				want = h.launch.ServerPort
			}
			if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != want {
				t.Fatalf("saved server port = %d, want %d", got, want)
			}
		})
	}
}

func TestStartupMigratesStaleRecordAfterPortGate(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	b.ollamaPortReady, b.lmstudioPortReady = make(chan struct{}), make(chan struct{})
	close(b.ollamaPortReady)
	close(b.lmstudioPortReady)
	seedRecord(t, b, "ollama", settings.Config{ServerPort: managedOllamaFacadePort, ProxyPort: configuredProxyPort("ollama")})
	h.savedPort.Store(int32(h.launch.ServerPort))
	b.initSavedPortMigration()
	b.restoreEnabledEnginesAfterPortGate(context.Background())
	if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != h.launch.ServerPort {
		t.Fatalf("saved server port = %d, want the configured %d", got, h.launch.ServerPort)
	}
}

func TestStartupMigrationKeepsANewerChoice(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	stale, newer := managedOllamaFacadePort, h.launch.ServerPort%60000+1
	seedRecord(t, b, "ollama", settings.Config{ServerPort: stale, ProxyPort: configuredProxyPort("ollama")})
	record := savedRecord(t, b, "ollama")
	// Another process saves between the migration's read and write.
	hook := func() {
		record.Snapshot.Settings.ServerPort = newer
		record.Snapshot.Revision, record.Snapshot.AppliedRevision = 2, 2
		b.engineSettings = map[string]*engineSettingsRecord{"ollama": record}
		saveSettings(t, b)
		b.engineSettings = nil
	}
	h.onSavedPort.Store(&hook)
	h.savedPort.Store(int32(h.launch.ServerPort))
	b.initSavedPortMigration()
	b.migrateSavedPorts(context.Background())
	if got := savedRecord(t, b, "ollama").Snapshot.Settings.ServerPort; got != newer {
		t.Fatalf("saved server port = %d, want the newer %d", got, newer)
	}
}

func pendingOllama(t *testing.T) (*settingsHarness, *proxyProcess) {
	t.Helper()
	h := newSettingsHarness(t)
	b := h.b
	b.ollamaPortReady = make(chan struct{})
	b.managedOllamaFacade.Store(true)
	b.managedOllamaBackend.Store(11436)
	b.ollamaBackendPort.Store(managedOllamaFacadePort)
	proxy := b.getProxy()
	proxy.readyMu.Lock()
	proxy.port = managedOllamaFacadePort
	proxy.readyMu.Unlock()
	return h, proxy
}

func assertBlockedOllama(t *testing.T, b *Broker, proxy *proxyProcess) {
	t.Helper()
	if !isClosed(b.ollamaPortReady) {
		t.Fatal("the ownership gate stayed closed")
	}
	if b.managedOllamaBackend.Load() != 0 || b.managedOllamaFacade.Load() {
		t.Fatal("the pending backend was not cleared")
	}
	if _, port := proxy.Status(); port == managedOllamaFacadePort {
		t.Fatal("the proxy stayed on the compatibility port")
	}
}

func TestUnreadableJournalEndsInTheBlockedPath(t *testing.T) {
	for name, run := range map[string]func(*Broker){
		"ready":     func(b *Broker) { b.reconcileProxyPortOnReady(managedOllamaFacadePort) },
		"reconcile": func(b *Broker) { b.reconcileCurrentOllamaPorts(managedOllamaFacadePort) },
	} {
		t.Run(name, func(t *testing.T) {
			h, proxy := pendingOllama(t)
			breakJournal(t, h.b)
			run(h.b)
			assertBlockedOllama(t, h.b, proxy)
		})
	}
}

func TestShortJournalErrorRecovers(t *testing.T) {
	h, worker := recoveryWorker(t, nil)
	path := breakJournal(t, h.b)
	timer := time.AfterFunc(250*time.Millisecond, func() { _ = os.WriteFile(path, []byte("{}"), 0o600) })
	defer timer.Stop()
	h.b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	if !h.b.managedOllamaFacade.Load() || h.b.ollamaBackendPort.Load() != 11436 {
		t.Fatalf("a short read error stopped the move: managed=%v backend=%d", h.b.managedOllamaFacade.Load(), h.b.ollamaBackendPort.Load())
	}
	if port := workerServerPort(t, worker); port != 11436 {
		t.Fatalf("worker port = %d", port)
	}
}

func TestExplicitChoiceClearsPendingBackend(t *testing.T) {
	h, _ := pendingOllama(t)
	b := h.b
	seedRecord(t, b, "ollama", settings.Config{ServerPort: 11435, ProxyPort: 11437})
	b.engineSettings = map[string]*engineSettingsRecord{"ollama": savedRecord(t, b, "ollama")}
	b.engineSettings["ollama"].Explicit = true
	saveSettings(t, b)
	b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	if b.managedOllamaBackend.Load() != 0 {
		t.Fatal("the pending backend stayed for an explicit choice")
	}
}

func TestPendingOllamaRefusesApplyAndSetPort(t *testing.T) {
	h, _ := pendingOllama(t)
	b := h.b
	request := settings.Request{Engine: "ollama", ExpectedRevision: 1, RequestID: "pending",
		Settings: settings.Config{ServerPort: h.launch.ServerPort, ProxyPort: configuredProxyPort("ollama"), LaunchText: "--changed"}}
	if _, err := b.applyEngineSettings(context.Background(), request, ""); err == nil || err.Error() != pendingRefusal {
		t.Fatalf("apply while pending = %v", err)
	}
	var out bytes.Buffer
	b.codec = NewCodec(&out)
	id := json.RawMessage(`1`)
	b.handleSettingsPortRPC(&Message{ID: &id, Method: "engine:set-port", Params: json.RawMessage(`{"engine":"ollama","port":23456}`)}, "")
	if !strings.Contains(out.String(), pendingRefusal) {
		t.Fatal("set-port while pending was not refused")
	}
	if _, err := os.Lstat(filepath.Join(b.clusterManagerConfigDir(), journalFileName)); !os.IsNotExist(err) {
		t.Fatal("a refused change wrote the journal")
	}
	if h.applies.Load() != 0 {
		t.Fatal("a refused change reached the engine manager")
	}
	b.managedOllamaBackend.Store(0)
	b.ollamaBackendPort.Store(int32(h.launch.ServerPort))
	if receipt, err := b.applyEngineSettings(context.Background(), request, ""); err != nil || receipt.Phase != "succeeded" {
		t.Fatalf("apply after the move = %q %v", receipt.Phase, err)
	}
}

func TestLeftOnFacadePortStillAcceptsAWayOut(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	h.launch.ServerPort, h.launch.EffectivePort = managedOllamaFacadePort, managedOllamaFacadePort
	b.ollamaBackendPort.Store(managedOllamaFacadePort)
	proxy := b.getProxy()
	proxy.readyMu.Lock()
	proxy.port = managedOllamaFacadePort
	proxy.readyMu.Unlock()
	config := settings.Config{ServerPort: managedOllamaFacadePort, ProxyPort: managedOllamaFacadePort}
	b.engineSettings = map[string]*engineSettingsRecord{"ollama": {Explicit: true, Previous: config, Receipts: map[string]settingsReceipt{},
		Snapshot: settings.Snapshot{NodeID: "target", Engine: "ollama", Revision: 1, AppliedRevision: 1, Phase: "idle", Settings: config}}}
	saveSettings(t, b)
	if !b.ollamaFacadeIsPendingBackend() {
		t.Fatal("the start check does not hold this state")
	}
	request := settings.Request{Engine: "ollama", ExpectedRevision: 1, RequestID: "out",
		Settings: settings.Config{ServerPort: reserveLoopbackPort(t), ProxyPort: reserveLoopbackPort(t)}}
	if receipt, err := b.applyEngineSettings(context.Background(), request, ""); err != nil || receipt.Phase != "succeeded" {
		t.Fatalf("apply with different ports: phase %s failed %v", receipt.Phase, err != nil)
	}
	if b.ollamaFacadeIsPendingBackend() {
		t.Fatal("Ollama still cannot start")
	}
}

func runRefresh(t *testing.T, b *Broker) (stop func()) {
	t.Helper()
	b.ollamaPortReady, b.lmstudioPortReady = make(chan struct{}), make(chan struct{})
	close(b.ollamaPortReady)
	close(b.lmstudioPortReady)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); b.refreshEngineSettings(ctx) }()
	stop = func() {
		cancel()
		<-done
		b.managedHandoffWork.Wait()
	}
	t.Cleanup(stop)
	return stop
}

func TestRefreshShutdownJoinsReadBlockedRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &Broker{clusterDir: filepath.Join(privateDir(t), "cluster")}
		b.blockUnreadableSettingsLocked("llamacpp")
		// Recovery takes the port operation before trying settingsApplyMu
		// ahead of its journal read. Keep it there during refresh shutdown.
		b.settingsApplyMu.Lock()
		release := sync.OnceFunc(b.settingsApplyMu.Unlock)
		defer release()
		stop := runRefresh(t, b)
		synctest.Wait()
		op := b.portOperation("llamacpp")
		if op.mu.TryLock() {
			op.mu.Unlock()
			t.Fatal("read-blocked recovery did not take the port operation")
		}

		joined := make(chan struct{})
		go func() { stop(); close(joined) }()
		synctest.Wait()
		select {
		case <-joined:
			t.Error("refresh shutdown returned while journal recovery was still in flight")
		default:
		}
		release()
		<-joined
		// Drain the operation even on red; a blocking Mutex.Lock would stall
		// the virtual clock while recovery waits on its admission ticker.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := lockSettingsWithin(ctx, &op.mu); err != nil {
			t.Fatal("read-blocked recovery did not release the port operation")
		}
		op.mu.Unlock()
	})
}

func TestRefreshRecoversReadBlockedEngine(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	path := breakJournal(t, b)
	_ = b.finishPortOperationWithin(context.Background(), "ollama", portFenceTimeout)
	b.engineConfigMu.Lock()
	b.finishSettingsRecoveryLocked("lmstudio", false)
	b.engineConfigMu.Unlock()
	// A later failed read must not turn that block into one a read can lift.
	b.recoverEngineSettingsInOperation("lmstudio")
	if !blockedEngine(b, "ollama") {
		t.Fatal("an unreadable journal did not block the engine")
	}
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRefresh(t, b)
	eventuallyTrue(t, "recovery of the read-blocked engine", func() bool { return !blockedEngine(b, "ollama") })
	time.Sleep(200 * time.Millisecond)
	if !blockedEngine(b, "lmstudio") {
		t.Fatal("an engine blocked for another reason was released")
	}
	if h.starts.Load() != 0 {
		t.Fatal("recovery started an engine")
	}
}

func TestRefreshRecoversEnginesBlockedAtStart(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	path := breakJournal(t, b)
	if excluded := b.recoverEngineSettings(); len(excluded) != len(managedSettingsEngines) {
		t.Fatalf("excluded = %v", excluded)
	}
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRefresh(t, b)
	eventuallyTrue(t, "recovery of all engines", func() bool {
		for _, engine := range managedSettingsEngines {
			if blockedEngine(b, engine) {
				return false
			}
		}
		return true
	})
}

func TestUnreadableJournalKeepsTheProxyPortOnBindFailure(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	breakJournal(t, b)
	b.recoverProxyBindFailure("lmstudio", b.lmstudioProxyGeneration.Load(), 23456)
	if got := b.lmstudioProxyStartupPort.Load(); got != 0 {
		t.Fatalf("chose fallback port %d without knowing the saved one", got)
	}
	if !blockedEngine(b, "lmstudio") {
		t.Fatal("the engine was not blocked and reported")
	}
}

func lastPush(h *settingsHarness) (proxyLocalBackend, bool) {
	h.pushMu.Lock()
	defer h.pushMu.Unlock()
	for i := len(h.pushes) - 1; i >= 0; i-- {
		if h.pushes[i].Engine == "ollama" {
			return h.pushes[i], true
		}
	}
	return proxyLocalBackend{}, false
}

func TestLateUnavailableDoesNotReplaceNewerAvailable(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	reached, release, pushed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	b.testBeforeBackendPush = func(bool) {
		close(reached)
		<-release
		close(pushed)
	}
	b.engineConfigMu.Lock()
	b.finishSettingsRecoveryLocked("ollama", false)
	b.engineConfigMu.Unlock()
	<-reached
	b.engineConfigMu.Lock()
	b.finishSettingsRecoveryLocked("ollama", true)
	b.engineConfigMu.Unlock()
	b.setProxyLocalBackend(b.getProxy(), "ollama", 23456, true)
	close(release)
	<-pushed
	time.Sleep(200 * time.Millisecond)
	if last, ok := lastPush(h); !ok || !last.Healthy {
		t.Fatalf("last push healthy=%v found=%v", last.Healthy, ok)
	}
}

func TestLateAvailableDoesNotReplaceNewerBlock(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	first := true
	b.testBeforeBackendPush = func(healthy bool) {
		if !healthy || !first {
			return
		}
		first = false
		b.engineConfigMu.Lock()
		b.finishSettingsRecoveryLocked("ollama", false)
		b.engineConfigMu.Unlock()
		eventuallyTrue(t, "the unavailable push", func() bool {
			last, ok := lastPush(h)
			return ok && !last.Healthy && last.Port == 0
		})
	}
	// An equal server port would leave nothing to push.
	current := cutoverGet(t, h)
	current.Settings.ServerPort = h.launch.EffectivePort
	request := settings.Request{Engine: "ollama", ExpectedRevision: current.Revision, RequestID: "late",
		Settings: current.Settings}
	request.Settings.LaunchText = "--changed"
	if _, err := b.applyEngineSettings(context.Background(), request, ""); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if first {
		t.Fatal("the available push was never decided")
	}
	time.Sleep(200 * time.Millisecond)
	if last, ok := lastPush(h); !ok || last.Healthy {
		t.Fatalf("last push healthy=%v found=%v", last.Healthy, ok)
	}
}

// statusWorker answers each request with what reply returns. A nil result with
// no error closes the connection instead.
func statusWorker(t *testing.T, reply func(method string) (any, string)) *rpcWorker {
	t.Helper()
	worker, codec := newTestRPCWorkerPipe(t)
	worker.done = make(chan struct{})
	go func() {
		for {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			if !msg.IsRequest() {
				continue
			}
			result, failure := reply(msg.Method)
			switch {
			case failure != "":
				_ = codec.RespondError(msg.ID, -32000, failure)
			case result != nil:
				_ = codec.Respond(msg.ID, result)
			default:
				worker.peer.Close()
				return
			}
		}
	}()
	return worker
}

func assertSettledOllama(t *testing.T, b *Broker, proxy *proxyProcess, backend int) {
	t.Helper()
	assertBlockedOllama(t, b, proxy)
	if b.ollamaMoveInFlight.Load() || b.ollamaFacadeIsPendingBackend() {
		t.Fatal("the move stayed under way")
	}
	if _, port := proxy.Status(); port == backend || port == int(b.ollamaBackendPort.Load()) {
		t.Fatal("the proxy took an engine port")
	}
}

// restoredAndStartable runs the start of restore with a manager that lives.
func restoredAndStartable(t *testing.T, h *settingsHarness, respawned *rpcWorker) {
	t.Helper()
	b := h.b
	b.setEngineMgr(respawned)
	b.lmstudioPortReady = make(chan struct{})
	close(b.lmstudioPortReady)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !b.restoreEnabledEnginesAfterPortGate(ctx) {
		t.Fatal("the other engines were not restored")
	}
	for deadline := time.After(5 * time.Second); ; {
		select {
		case msg := <-h.notifications:
			if msg.Method != restoreEnabledEnginesMethod {
				continue
			}
		case <-deadline:
			t.Fatal("no restore request reached the manager")
		}
		break
	}
	if _, err := b.prepareEngineStart(ctx, "ollama", ""); err != nil {
		t.Fatalf("Ollama cannot start with the respawned manager: %v", err)
	}
}

// Answer the advisory read before dropping the actual move RPC.
func droppedOllamaMoveWorker(t *testing.T, exited bool) *rpcWorker {
	t.Helper()
	worker := statusWorker(t, func(method string) (any, string) {
		if method == "engine:saved-port" {
			return map[string]int{"port": 11435}, ""
		}
		if method != "internal:set-port" {
			t.Errorf("unexpected move fixture method %s", method)
		}
		return nil, ""
	})
	if exited {
		close(worker.done)
	}
	return worker
}

func TestUncanceledMoveSettlesOnceTheManagerIsGone(t *testing.T) {
	h, proxy := pendingOllama(t)
	b := h.b
	b.ollamaBackendPort.Store(11435)
	respawned := b.getEngineMgr()
	b.setEngineMgr(droppedOllamaMoveWorker(t, true))
	b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	assertSettledOllama(t, b, proxy, 11436)
	restoredAndStartable(t, h, respawned)
}

func TestRefusedOllamaMoveDoesNotDispatchAnInverse(t *testing.T) {
	h, proxy := pendingOllama(t)
	b := h.b
	b.ollamaBackendPort.Store(11435)
	parent := b.clusterManagerConfigDir()
	seedRecord(t, b, "ollama", settings.Config{ServerPort: 11435, ProxyPort: 11434})
	before := journalOpBytes(t, parent)
	var moves atomic.Int32
	b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
		switch method {
		case "engine:saved-port":
			return map[string]int{"port": 11435}, ""
		case "internal:set-port":
			moves.Add(1)
			return settings.ManagedPortResult{Reason: "fixture refused the move"}, ""
		case "engine:configured-ports":
			return map[string]any{"engines": []map[string]int{{"port": 11435}}}, ""
		default:
			t.Errorf("unexpected move fixture method %s", method)
			return nil, "unexpected"
		}
	}))
	b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	if moves.Load() != 1 {
		t.Fatalf("moves = %d, want one forward move and no inverse", moves.Load())
	}
	assertSettledOllama(t, b, proxy, 11436)
	if b.ollamaBackendPort.Load() != 11435 {
		t.Fatal("refused move changed the cached source port")
	}
	requireUnchanged(t, parent, before)
}

func TestUncanceledMoveWaitsForTheManagerToExit(t *testing.T) {
	defer func(wait time.Duration) { ollamaExitWait = wait }(ollamaExitWait)
	ollamaExitWait = 50 * time.Millisecond
	h, proxy := pendingOllama(t)
	b := h.b
	b.ollamaBackendPort.Store(11435)
	hung := droppedOllamaMoveWorker(t, false)
	b.setEngineMgr(hung)
	b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	if isClosed(b.ollamaPortReady) || !b.ollamaMoveInFlight.Load() || !b.managedOllamaFacade.Load() {
		t.Fatal("the move was given up while the manager still ran")
	}
	close(hung.done)
	eventuallyTrue(t, "the opening of the gate", func() bool { return isClosed(b.ollamaPortReady) })
	assertSettledOllama(t, b, proxy, 11436)
}

func TestRespawnedManagerFinishesThePendingMove(t *testing.T) {
	h, first := recoveryWorker(t, nil)
	b := h.b
	proxy := b.getProxy()
	proxy.readyMu.Lock()
	proxy.port = managedOllamaFacadePort
	proxy.readyMu.Unlock()
	b.engineMgrPath = first.cmd.Path
	b.setEngineMgr(nil)
	b.reconcileCurrentOllamaPorts(managedOllamaFacadePort)
	if isClosed(b.ollamaPortReady) || !b.managedOllamaFacade.Load() {
		t.Fatal("managed setup was given up without a manager")
	}
	if _, err := b.spawnEngineMgr(); err != nil {
		t.Fatal(err)
	}
	respawned := b.getEngineMgr()
	t.Cleanup(func() { _ = respawned.stdin.Close(); _ = respawned.cmd.Process.Kill(); <-respawned.done })
	eventuallyTrue(t, "the pending move", func() bool { return isClosed(b.ollamaPortReady) })
	port := workerServerPort(t, respawned)
	if !b.managedOllamaFacade.Load() || port == managedOllamaFacadePort || int(b.ollamaBackendPort.Load()) != port {
		t.Fatalf("managed %v backend %d engine port %d", b.managedOllamaFacade.Load(), b.ollamaBackendPort.Load(), port)
	}
}

func stoppedOnFacade() map[string]any {
	return map[string]any{"running": false, "port": managedOllamaFacadePort}
}

func TestLastingStatusErrorEndsInTheBlockedPath(t *testing.T) {
	h, proxy := pendingOllama(t)
	b := h.b
	b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
		if method == "engine:status" {
			return nil, "fixture has no status"
		}
		return map[string]any{}, ""
	}))
	b.reconcileCurrentOllamaPorts(managedOllamaFacadePort)
	assertBlockedOllama(t, b, proxy)
}

func TestShortStatusErrorRecovers(t *testing.T) {
	h, _ := pendingOllama(t)
	b := h.b
	var asked atomic.Int32
	serveOllamaJournaledMove(t, b, 11434, func() (any, string) {
		if asked.Add(1) <= 2 {
			return nil, "fixture has no status yet"
		}
		return stoppedOnFacade(), ""
	})
	b.reconcileCurrentOllamaPorts(managedOllamaFacadePort)
	if !isClosed(b.ollamaPortReady) || !b.managedOllamaFacade.Load() || b.ollamaBackendPort.Load() == managedOllamaFacadePort {
		t.Fatalf("managed %v backend %d", b.managedOllamaFacade.Load(), b.ollamaBackendPort.Load())
	}
}

func TestRespawnAfterAGivenUpMoveReadsTheEnginePort(t *testing.T) {
	h, _ := pendingOllama(t)
	b := h.b
	b.ollamaBackendPort.Store(11435)
	b.setEngineMgr(droppedOllamaMoveWorker(t, true))
	b.reconcileProxyPortOnReady(managedOllamaFacadePort)
	b.setEngineMgr(statusWorker(t, func(string) (any, string) {
		return map[string]any{"running": false, "port": 11436}, ""
	}))
	b.reconcileOllamaAfterEngineManagerReady()
	eventuallyTrue(t, "the read of the engine port", func() bool { return b.ollamaBackendPort.Load() == 11436 })
}
