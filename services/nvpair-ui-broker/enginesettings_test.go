// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
	"nvpair-ui-broker/relay"
)

func TestRefreshEngineSettingsOnProxyChange(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	b.ollamaPortReady = make(chan struct{})
	b.lmstudioPortReady = make(chan struct{})
	close(b.ollamaPortReady)
	close(b.lmstudioPortReady)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); b.refreshEngineSettings(ctx) }()
	defer func() { cancel(); <-done }()
	projectedPort := func() int {
		t.Helper()
		select {
		case msg := <-h.notifications:
			var all []settings.Snapshot
			if msg.Method != "engine:settings-projection" || json.Unmarshal(msg.Params, &all) != nil {
				t.Fatal("unexpected or malformed settings projection")
			}
			for _, st := range all {
				if st.Engine == "omlx" {
					return st.EffectiveProxyPort
				}
			}
			t.Fatal("missing oMLX projection")
		case <-time.After(time.Second):
			t.Fatal("settings projection waited for periodic poll")
		}
		return -1
	}
	if projectedPort() == 0 {
		t.Fatal("missing initial proxy port")
	}
	b.setOMLXProxy(nil)
	if projectedPort() != 0 {
		t.Fatal("projection retained removed proxy")
	}
}

func TestRefreshCachedSettingsPublishesFourthEngine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const oldPort, newPort = 12345, 12346
		b := &Broker{
			nodeID:         "target",
			clusterDir:     filepath.Join(privateDir(t), "cluster"),
			engineSettings: make(map[string]*engineSettingsRecord),
		}
		for _, engine := range []string{"ollama", "lmstudio", "omlx", "llamacpp"} {
			record := firstSettingsRecord(b.nodeID, engine, settings.Config{ServerPort: oldPort, ProxyPort: 12347})
			record.Snapshot.EffectiveServerPort = oldPort
			b.engineSettings[engine] = record
		}
		saveSettings(t, b)
		worker, codec := newTestRPCWorkerPipe(t)
		b.setEngineMgr(worker)
		published := make(chan *Message, 1)
		go func() {
			for {
				msg, err := codec.Read()
				if err != nil {
					return
				}
				switch msg.Method {
				case "engine:get-launch":
					var req settings.Request
					if err := json.Unmarshal(msg.Params, &req); err != nil {
						t.Error("invalid fixture launch request")
						return
					}
					delay := 1500 * time.Millisecond
					if req.Engine == "llamacpp" {
						delay = 700 * time.Millisecond
					}
					time.Sleep(delay) // Simulate worker latency using the bubble's virtual clock.
					_ = codec.Respond(msg.ID, settings.LaunchState{Engine: req.Engine, ServerPort: oldPort, EffectivePort: newPort, Running: true, Adopted: true})
				case "engine:settings-projection":
					published <- msg
					return
				}
			}
		}()

		b.refreshCachedSettings()
		select {
		case msg := <-published:
			var snapshots []settings.Snapshot
			if err := json.Unmarshal(msg.Params, &snapshots); err != nil {
				t.Fatal("invalid settings publication")
			}
			for _, snapshot := range snapshots {
				if snapshot.Engine == "llamacpp" {
					if got := snapshot.EffectiveServerPort; got != newPort {
						t.Fatalf("fourth engine published port %d, want %d", got, newPort)
					}
					return
				}
			}
			t.Fatal("fourth engine missing from settings publication")
		case <-time.After(time.Second):
			t.Fatal("settings projection was not published")
		}
	})
}

type settingsHarness struct {
	pushMu          sync.Mutex
	pushes          []proxyLocalBackend
	onGetLaunch     atomic.Pointer[func()] // runs before the fixture answers
	onPreviewLaunch atomic.Pointer[func()] // runs before the fixture answers
	onSavedPort     atomic.Pointer[func()] // runs before the fixture answers
	savedPort       atomic.Int32
	b               *Broker
	notifications   chan *Message
	restoreRequests atomic.Int32
	applies         atomic.Int32
	starts          atomic.Int32
	fail            atomic.Bool
	failOllamaOnly  atomic.Bool
	failBeforeStop  atomic.Bool
	loseProxyOnStop atomic.Bool
	failResultSave  atomic.Bool
	otherEngineName string
	otherEnginePort atomic.Int32
	// rejectSetPort makes the proxy fixtures refuse a set-port to this port
	// (as a proxy that cannot bind it would), leaving their listener unchanged.
	rejectSetPort    atomic.Int32
	portAttemptsMu   sync.Mutex
	portAttempts     []settingsProxyPortAttempt
	entered, release chan struct{}
	// launchMu guards the fixture's launch state, which a suspended
	// engine:configure-launch mutates while the reader loop keeps serving.
	launchMu        sync.Mutex
	launch          settings.LaunchState
	appliedSettings []settings.Configure
}

type settingsProxyPortAttempt struct {
	engine  string
	port    int
	refused bool
}

func (h *settingsHarness) recordedPortAttempts() []settingsProxyPortAttempt {
	h.portAttemptsMu.Lock()
	defer h.portAttemptsMu.Unlock()
	return append([]settingsProxyPortAttempt(nil), h.portAttempts...)
}

func (h *settingsHarness) trySetProxyPort(engine string, proxy *proxyProcess, port int) bool {
	h.portAttemptsMu.Lock()
	defer h.portAttemptsMu.Unlock()
	rejected := h.rejectSetPort.Load()
	refused := rejected != 0 && int32(port) == rejected
	if !refused {
		proxy.readyMu.Lock()
		proxy.port = port
		proxy.readyMu.Unlock()
	}
	h.portAttempts = append(h.portAttempts, settingsProxyPortAttempt{engine: engine, port: port, refused: refused})
	return !refused
}

func (h *settingsHarness) setEffectivePort(port int) {
	h.launchMu.Lock()
	h.launch.EffectivePort = port
	h.launchMu.Unlock()
}

// snapshot reads an engine's journal snapshot under engineConfigMu, the lock
// every broker path that mutates it holds.
func (h *settingsHarness) snapshot(engine string) (settings.Snapshot, map[string]settingsReceipt, bool) {
	h.b.engineConfigMu.Lock()
	defer h.b.engineConfigMu.Unlock()
	record := h.b.engineSettings[engine]
	if record == nil {
		return settings.Snapshot{}, nil, false
	}
	receipts := make(map[string]settingsReceipt, len(record.Receipts))
	for id, receipt := range record.Receipts {
		receipts[id] = receipt
	}
	return record.Snapshot, receipts, true
}

// localBackendPort returns the acknowledged healthy local engine port, or zero if unavailable.
func localBackendPort(p *proxyProcess) int {
	p.backendMu.Lock()
	defer p.backendMu.Unlock()
	if p.appliedBackend == nil || !p.appliedBackend.Healthy {
		return 0
	}
	return p.appliedBackend.Port
}

func (h *settingsHarness) recordedApplies() []settings.Configure {
	h.launchMu.Lock()
	defer h.launchMu.Unlock()
	out := make([]settings.Configure, len(h.appliedSettings))
	copy(out, h.appliedSettings)
	return out
}

func newSettingsHarness(t *testing.T) *settingsHarness {
	t.Helper()
	isolateOllamaHostTestConfig(t)
	ports := make([]int, 5)
	for i := range ports {
		ports[i] = reserveLoopbackPort(t)
	}
	h := &settingsHarness{b: &Broker{codec: NewCodec(&bytes.Buffer{}), nodeID: "target", clusterDir: filepath.Join(privateDir(t), "cluster")}, notifications: make(chan *Message, 100)}
	worker, codec := newTestRPCWorkerPipe(t)
	h.b.setEngineMgr(worker)
	for i, engine := range []string{"ollama", "lmstudio", "omlx", "llamacpp"} {
		saveSettingsHarnessProxyPort(t, engine, ports[i+1])
		proxyWorker, proxyCodec := newTestRPCWorkerPipe(t)
		proxy := &proxyProcess{peer: proxyWorker.peer, ready: true, port: ports[i+1]}
		switch engine {
		case "ollama":
			h.b.setProxy(proxy)
		case "lmstudio":
			h.b.setLMStudioProxy(proxy)
		case "omlx":
			h.b.setOMLXProxy(proxy)
		case "llamacpp":
			h.b.setLlamaCPPProxy(proxy)
		}
		go func() {
			for {
				msg, err := proxyCodec.Read()
				if err != nil {
					return
				}
				if !msg.IsRequest() {
					continue
				}
				if msg.Method == "node/set-local-backend" {
					var p proxyLocalBackend
					_ = json.Unmarshal(msg.Params, &p)
					h.pushMu.Lock()
					h.pushes = append(h.pushes, p)
					h.pushMu.Unlock()
				}
				if msg.Method == "set-port" {
					var p struct {
						Port int `json:"port"`
					}
					_ = json.Unmarshal(msg.Params, &p)
					if !h.trySetProxyPort(engine, proxy, p.Port) {
						_ = proxyCodec.RespondError(msg.ID, -32000, "fixture proxy could not bind the requested port")
						continue
					}
					_ = proxyCodec.Respond(msg.ID, map[string]int{"port": p.Port})
				} else {
					_ = proxyCodec.Respond(msg.ID, map[string]bool{"ok": true})
				}
			}
		}()
	}
	h.launch = settings.LaunchState{Engine: "ollama", ServerPort: ports[0], EffectivePort: ports[0], LaunchText: "--fixture-option", Running: true, Editable: true, Format: "pair-arguments-v1"}
	go func() {
		for {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			if !msg.IsRequest() {
				if msg.Method == restoreEnabledEnginesMethod {
					h.restoreRequests.Add(1)
				}
				h.notifications <- msg
				continue
			}
			switch msg.Method {
			case "engine:start", "engine:restart":
				go func(msg *Message) {
					var p settings.Request
					_ = json.Unmarshal(msg.Params, &p)
					token, err := h.b.prepareEngineStart(context.Background(), p.Engine, "")
					if err == nil {
						err = h.b.authorizeEngineStart(settings.Request{Engine: p.Engine, RequestID: token})
					}
					if err != nil {
						_ = codec.RespondError(msg.ID, -32000, err.Error())
						return
					}
					h.starts.Add(1)
					_ = codec.Respond(msg.ID, map[string]bool{"running": true})
				}(msg)
			case "engine:saved-port":
				if hook := h.onSavedPort.Load(); hook != nil {
					(*hook)()
				}
				_ = codec.Respond(msg.ID, map[string]int{"port": int(h.savedPort.Load())})
			case "engine:get-launch":
				if hook := h.onGetLaunch.Load(); hook != nil {
					(*hook)()
				}
				h.launchMu.Lock()
				current := h.launch
				h.launchMu.Unlock()
				var request settings.Request
				_ = json.Unmarshal(msg.Params, &request)
				current.Engine = request.Engine
				_ = codec.Respond(msg.ID, current)
			case "engine:status":
				var request struct {
					Engine string `json:"engine"`
				}
				if json.Unmarshal(msg.Params, &request) != nil || request.Engine != "ollama" {
					_ = codec.RespondError(msg.ID, -32601, "unsupported fixture method")
					continue
				}
				h.launchMu.Lock()
				running, port := h.launch.Running, h.launch.EffectivePort
				h.launchMu.Unlock()
				_ = codec.Respond(msg.ID, struct {
					Running bool `json:"running"`
					Port    int  `json:"port"`
				}{Running: running, Port: port})
			case "engine:configured-ports":
				other := h.otherEngineName
				if other == "" {
					other = "lmstudio"
				}
				_ = codec.Respond(msg.ID, map[string]any{"engines": []any{map[string]any{"engine": other, "port": h.otherEnginePort.Load()}}})
			case "engine:preview-launch":
				if hook := h.onPreviewLaunch.Load(); hook != nil {
					(*hook)()
				}
				var p settings.Request
				_ = json.Unmarshal(msg.Params, &p)
				h.launchMu.Lock()
				restart := h.launch.Running && (p.Settings.ServerPort != h.launch.ServerPort || p.Settings.LaunchText != h.launch.LaunchText)
				h.launchMu.Unlock()
				if p.Engine == "omlx" {
					restart = false
				}
				_ = codec.Respond(msg.ID, settings.Preview{Settings: p.Settings, Restart: restart})
			case "engine:configure-launch":
				// Serve this off the reader loop: a suspended apply must not
				// stop the fixture from answering an unrelated read, which is
				// exactly what the broker's lock split makes possible.
				go func(msg *Message) {
					h.applies.Add(1)
					var p settings.Configure
					_ = json.Unmarshal(msg.Params, &p)
					// Like engine-manager: claim the attempt before any effect
					// and record the result before replying.
					relay := func(method, failure string) error {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						return h.b.handleSettingsRelayOp(ctx, cancel, settings.Relay{Method: method, Failure: failure, Request: settings.Request{Engine: p.Engine, RequestID: p.OperationID}})
					}
					if err := relay("admit-attempt", ""); err != nil {
						_ = codec.RespondError(msg.ID, -32000, "fixture attempt was not admitted")
						return
					}
					refuse := func(failure string) {
						_ = relay("settle-attempt", failure)
						_ = codec.RespondError(msg.ID, -32000, failure)
					}
					if h.entered != nil {
						h.entered <- struct{}{}
						<-h.release
					}
					if h.failBeforeStop.Load() {
						if h.loseProxyOnStop.Load() {
							proxy := h.b.getProxy()
							proxy.readyMu.Lock()
							proxy.ready = false
							proxy.readyMu.Unlock()
						}
						refuse("stop failure")
						return
					}
					h.launchMu.Lock()
					h.appliedSettings = append(h.appliedSettings, p)
					h.launchMu.Unlock()
					previousProxy := 0
					if proxy := h.b.settingsProxy(p.Engine); proxy != nil {
						_, previousProxy = proxy.Status()
					}
					// Mirror engine-manager: only a running engine whose server
					// port or launch text changes is stopped and restarted; oMLX
					// is never stopped. A running engine that is not restarted
					// keeps its observed listener, which may differ from the
					// configured port; a stopped or restarted one takes the
					// configured port.
					h.launchMu.Lock()
					previousLaunch := h.launch
					restart := p.Engine != "omlx" && previousLaunch.Running &&
						(p.Settings.ServerPort != previousLaunch.ServerPort || p.Settings.LaunchText != previousLaunch.LaunchText)
					h.launch.Engine = p.Engine
					h.launch.ServerPort = p.Settings.ServerPort
					h.launch.LaunchText = p.Settings.LaunchText
					if restart {
						h.launch.Running = false
					}
					h.launchMu.Unlock()
					if err := h.b.rebindSettingsProxy(context.Background(), p.Engine, p.Settings.ProxyPort); err != nil {
						// Like engine-manager's rollback: restore the previous
						// proxy port and launch state, then report the failure.
						_ = h.b.rebindSettingsProxy(context.Background(), p.Engine, previousProxy)
						h.launchMu.Lock()
						h.launch = previousLaunch
						h.launchMu.Unlock()
						refuse("Settings could not be applied; previous settings were restored.")
						return
					}
					if h.fail.Load() && (!h.failOllamaOnly.Load() || p.Engine == "ollama") {
						_ = h.b.rebindSettingsProxy(context.Background(), p.Engine, previousProxy)
						h.launchMu.Lock()
						h.launch = previousLaunch
						h.launchMu.Unlock()
						refuse("Settings could not be applied; previous settings were restored.")
						return
					}
					h.launchMu.Lock()
					if p.Engine != "omlx" && (restart || !previousLaunch.Running) {
						h.launch.EffectivePort = p.Settings.ServerPort
					}
					h.launch.Running = previousLaunch.Running || p.Resume
					current := h.launch
					h.launchMu.Unlock()
					if h.failResultSave.Load() {
						journal, _ := h.b.engineSettingsPath()
						if err := os.Remove(journal); err != nil {
							t.Error("could not remove the fixture journal before simulating a save failure")
						}
						if err := os.Mkdir(journal, 0700); err != nil {
							t.Error("could not obstruct the fixture journal path")
						}
					}
					_ = relay("settle-attempt", "")
					_ = codec.Respond(msg.ID, current)
				}(msg)
			default:
				_ = codec.RespondError(msg.ID, -32601, "unsupported fixture method")
			}
		}
	}()
	return h
}

func (h *settingsHarness) request(t *testing.T) settings.Request {
	t.Helper()
	s, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
	if err != nil {
		t.Fatal("could not read the fixture settings baseline")
	}
	return settings.Request{Engine: "ollama", ExpectedRevision: s.Revision, RequestID: settingsID(), Settings: s.Settings}
}

func TestSettingsCoordinatorRevisionDedupNoopAndFailure(t *testing.T) {
	h := newSettingsHarness(t)
	p := h.request(t)
	receipt, err := h.b.applyEngineSettings(context.Background(), p, "")
	if err != nil {
		t.Fatal("no-op apply did not return a receipt")
	}
	if h.applies.Load() != 0 || receipt.Phase != "succeeded" {
		t.Fatal("no-op mutated runtime")
	}
	p = h.request(t)
	p.Settings.LaunchText += " --parallel 2"
	receipt, err = h.b.applyEngineSettings(context.Background(), p, "")
	if err != nil {
		t.Fatal("changed settings did not return a receipt")
	}
	if receipt.Revision != p.ExpectedRevision+1 || receipt.Phase != "succeeded" || h.applies.Load() != 1 {
		t.Fatal("changed settings did not advance the revision and apply once")
	}
	if _, err = h.b.applyEngineSettings(context.Background(), p, ""); err != nil || h.applies.Load() != 1 {
		t.Fatal("duplicate restarted")
	}
	reused := p
	reused.Settings.LaunchText += " --different"
	if _, err = h.b.applyEngineSettings(context.Background(), reused, ""); err == nil {
		t.Fatal("reused identifier accepted")
	}
	p.RequestID = settingsID()
	if _, err = h.b.applyEngineSettings(context.Background(), p, ""); err == nil {
		t.Fatal("stale revision accepted")
	}
	p = h.request(t)
	previousSettings := p.Settings
	p.Settings.LaunchText += " --invalid"
	h.fail.Store(true)
	receipt, err = h.b.applyEngineSettings(context.Background(), p, "")
	if err != nil || receipt.Phase != "failed" {
		t.Fatal("failed apply did not return a failed receipt")
	}
	s := h.b.engineSettings["ollama"].Snapshot
	if s.Settings != previousSettings || !s.Running || s.AppliedRevision >= s.Revision || !strings.Contains(s.Error, "previous settings were restored") {
		t.Fatal("failed snapshot did not retain the previous settings and running state")
	}
	h.fail.Store(false)
	p = h.request(t)
	if _, err = h.b.applyEngineSettings(context.Background(), p, ""); err != nil {
		t.Fatal("apply retry did not return a receipt")
	}
	if s := h.b.engineSettings["ollama"].Snapshot; !s.Running || s.Phase != "succeeded" {
		t.Fatal("retry lost restored running state")
	}
}

func TestSettingsFailedApplyRestoresOnlyRunningReadyService(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stopFails  bool
		proxyReady bool
		advertised bool
	}{
		{"stop failed with engine still running", true, true, true},
		{"engine restored after startup failed", false, true, true},
		{"proxy unavailable", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSettingsHarness(t)
			p := h.request(t)
			oldPort := p.Settings.ProxyPort
			h.b.regCache = relay.NewRegistrationCache()
			h.b.registerService(noderec.RegisterParams{Service: noderec.ServiceOllama, Port: oldPort})
			h.failBeforeStop.Store(tc.stopFails)
			h.fail.Store(true)
			h.loseProxyOnStop.Store(!tc.proxyReady)
			p.Settings.LaunchText += " --new-option"
			receipt, err := h.b.applyEngineSettings(context.Background(), p, "")
			if err != nil || receipt.Phase != "failed" {
				t.Fatal("expected a failed apply receipt")
			}
			registered := h.b.regCache.Snapshot()
			if tc.advertised {
				if len(registered) != 1 || registered[0].Service != noderec.ServiceOllama || registered[0].Port != oldPort {
					t.Fatal("running engine lost the previous proxy registration")
				}
			} else if len(registered) != 0 {
				t.Fatal("unavailable service was advertised")
			}
		})
	}
}

func TestSettingsCoordinatorSerializesAndCancelsQueuedRequests(t *testing.T) {
	h := newSettingsHarness(t)
	p := h.request(t)
	p.Settings.LaunchText += " --first"
	h.entered = make(chan struct{}, 1)
	h.release = make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := h.b.applyEngineSettings(context.Background(), p, ""); done <- err }()
	<-h.entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	other := p
	other.RequestID = settingsID()
	canceled := make(chan error, 1)
	go func() { _, err := h.b.applyEngineSettings(ctx, other, ""); canceled <- err }()
	close(h.release)
	if err := <-done; err != nil {
		t.Fatal("in-flight apply did not finish after its release")
	}
	if err := <-canceled; err == nil {
		t.Fatal("canceled queued mutation accepted")
	}
	if h.applies.Load() != 1 {
		t.Fatal("concurrent request mutated runtime")
	}
}

// An apply stops and restarts an engine, which can run for minutes. Holding the
// journal lock across that froze the other engine's editor and the refresh
// poller for the whole restart.
func TestSettingsApplyDoesNotBlockUnrelatedReads(t *testing.T) {
	h := newSettingsHarness(t)
	p := h.request(t)
	p.Settings.LaunchText += " --busy"
	h.entered = make(chan struct{}, 1)
	h.release = make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := h.b.applyEngineSettings(context.Background(), p, ""); done <- err }()
	<-h.entered

	read := make(chan error, 1)
	go func() {
		_, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "lmstudio"}, "")
		read <- err
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Fatal("unrelated settings read failed during an in-flight apply")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("engine settings read blocked behind an in-flight apply")
	}

	close(h.release)
	if err := <-done; err != nil {
		t.Fatal("apply did not finish after the unrelated settings read")
	}
}

func TestSettingsResultPersistenceFailureReturnsFailedReceipt(t *testing.T) {
	h := newSettingsHarness(t)
	p := h.request(t)
	p.Settings.LaunchText += " --new"
	h.failResultSave.Store(true)
	_, err := h.b.applyEngineSettings(context.Background(), p, "")
	h.b.engineConfigMu.Lock()
	blocked := h.b.settingsRecoveryBlocked["ollama"]
	h.b.engineConfigMu.Unlock()
	if err == nil || err.Error() != settingsUnresolvedError || !blocked {
		t.Fatalf("unsaved result was not reported as unknown: blocked=%t err=%v", blocked, err)
	}
}

func TestSettingsJournalFailureAndInterruptedRecovery(t *testing.T) {
	h := newSettingsHarness(t)
	p := h.request(t)
	p.Settings.LaunchText += " --new"
	path, _ := h.b.engineSettingsPath()
	journal, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal("could not remove the fixture journal before blocking writes")
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal("could not block writes to the fixture journal")
	}
	if _, err := h.b.applyEngineSettings(context.Background(), p, ""); err == nil || h.applies.Load() != 0 {
		t.Fatal("runtime changed despite failed journal write")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal("could not unblock writes to the fixture journal")
	}
	if err := os.WriteFile(path, journal, 0o600); err != nil {
		t.Fatal(err)
	}
	r := h.b.engineSettings["ollama"]
	r.Snapshot.Settings = p.Settings
	r.Snapshot.Revision++
	r.Snapshot.Phase = "applying"
	r.Resume = true
	r.Explicit = true
	saveSettings(t, h.b)
	// Simulate a fresh coordinator after its journal was written but component
	// writes/rebind/start had not completed. The same replay handles later cuts.
	if len(h.b.recoverEngineSettings()) != 0 {
		t.Fatal("recovery refused")
	}
	if h.applies.Load() != 1 || h.b.engineSettings["ollama"].Snapshot.Phase != "succeeded" {
		t.Fatal("accepted operation not recovered")
	}
	if len(h.b.recoverEngineSettings()) != 0 || h.applies.Load() != 1 {
		t.Fatal("completed operation replayed")
	}
	if _, ok, err := h.b.explicitEngineSettings("ollama"); err != nil || !ok {
		t.Fatal("explicit startup preference lost")
	}
}

func TestSettingsPortValidationIncludesStoppedEnginesAndAliases(t *testing.T) {
	h := newSettingsHarness(t)
	p := h.request(t)
	p.Settings.ProxyPort = p.Settings.ServerPort
	preview, err := h.b.previewEngineSettings(context.Background(), p, "")
	if err != nil {
		t.Fatal("could not preview a server and proxy port collision")
	}
	if len(preview.Errors) == 0 {
		t.Fatal("equal ports accepted")
	}
	p = h.request(t)
	p.Settings.ServerPort = engineControlPort
	preview, err = h.b.previewEngineSettings(context.Background(), p, "")
	if err != nil || len(preview.Errors) == 0 {
		t.Fatal("preview did not reject the reserved control port")
	}
	p = h.request(t)
	otherPort := reserveLoopbackPort(t)
	h.otherEnginePort.Store(int32(otherPort))
	p.Settings.ServerPort = otherPort
	preview, err = h.b.previewEngineSettings(context.Background(), p, "")
	if err != nil || len(preview.Errors) == 0 {
		t.Fatal("preview did not reject a stopped engine reservation")
	}
	h.otherEnginePort.Store(0)
	h.b.ollamaHostAliasMu.Lock()
	h.b.ollamaHostAlias.Port = p.Settings.ProxyPort
	h.b.ollamaHostAliasMu.Unlock()
	preview, err = h.b.previewEngineSettings(context.Background(), p, "")
	if err != nil || len(preview.Errors) == 0 {
		t.Fatal("preview did not reject a proxy alias reservation")
	}
}

func TestSettingsProxyMoveOntoRunningListener(t *testing.T) {
	h := newSettingsHarness(t)
	effectivePort := listenLoopbackPort(t)
	h.setEffectivePort(effectivePort)

	p := h.request(t)
	before := p.Settings
	if before.ServerPort == effectivePort || before.ProxyPort == effectivePort {
		t.Fatal("fixture effective listener must differ from both configured ports")
	}
	p.Settings.ProxyPort = effectivePort

	preview, err := h.b.previewEngineSettings(context.Background(), p, "")
	if err != nil {
		t.Fatal("could not preview a move onto the running listener")
	}
	if preview.Restart {
		t.Fatal("proxy-only edit unexpectedly required engine restart")
	}
	if msg := preview.Errors["ports"]; !strings.Contains(msg, "already in use") {
		t.Fatal("preview did not report a port conflict on the running listener")
	}

	if _, err := h.b.applyEngineSettings(context.Background(), p, ""); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatal("proxy move onto the running listener was not refused as occupied")
	}
	if h.applies.Load() != 0 {
		t.Fatalf("rejected apply mutated engine %d time(s)", h.applies.Load())
	}
	if ready, port := h.b.getProxy().Status(); !ready || port != before.ProxyPort {
		t.Fatalf("previous proxy binding changed: ready=%v port=%d want=%d", ready, port, before.ProxyPort)
	}

	snapshot, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
	if err != nil {
		t.Fatal("could not reload settings after the occupied-port rejection")
	}
	if snapshot.Settings != before || snapshot.EffectiveServerPort != effectivePort || snapshot.EffectiveProxyPort != before.ProxyPort {
		t.Fatal("persisted settings or listeners changed after the occupied-port rejection")
	}
}

func TestSettingsProxyMoveOntoReportedRunningListener(t *testing.T) {
	h := newSettingsHarness(t)
	effectivePort := reserveLoopbackPort(t)
	if !tcpPortAvailable(effectivePort) {
		t.Fatalf("expected unbound effective listener port %d to be bindable", effectivePort)
	}
	h.setEffectivePort(effectivePort)

	p := h.request(t)
	before := p.Settings
	if before.ServerPort == effectivePort || before.ProxyPort == effectivePort {
		t.Fatal("fixture effective listener must differ from both configured ports")
	}
	p.Settings.ProxyPort = effectivePort

	preview, err := h.b.previewEngineSettings(context.Background(), p, "")
	if err != nil {
		t.Fatal("could not preview a move onto the reported running listener")
	}
	if preview.Restart {
		t.Fatal("proxy-only edit unexpectedly required engine restart")
	}
	if msg := preview.Errors["ports"]; !strings.Contains(msg, "already in use") {
		t.Fatal("preview did not report a port conflict on the reported running listener")
	}

	if _, err := h.b.applyEngineSettings(context.Background(), p, ""); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatal("proxy move onto the reported running listener was not refused as occupied")
	}
	if h.applies.Load() != 0 {
		t.Fatalf("rejected apply mutated engine %d time(s)", h.applies.Load())
	}
	if ready, port := h.b.getProxy().Status(); !ready || port != before.ProxyPort {
		t.Fatalf("previous proxy binding changed: ready=%v port=%d want=%d", ready, port, before.ProxyPort)
	}

	snapshot, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
	if err != nil {
		t.Fatal("could not reload settings after the reported-listener rejection")
	}
	if snapshot.Settings != before || snapshot.EffectiveServerPort != effectivePort || snapshot.EffectiveProxyPort != before.ProxyPort {
		t.Fatal("persisted settings or listeners changed after the reported-listener rejection")
	}
}

func TestSettingsSharedSavedServerPort(t *testing.T) {
	for _, pair := range [][2]string{{"omlx", "lmstudio"}, {"lmstudio", "omlx"}} {
		engine, other := pair[0], pair[1]
		t.Run(engine+"/proxy change accepted", func(t *testing.T) {
			h := newSettingsHarness(t)
			h.launchMu.Lock()
			h.launch.Running = false
			h.launchMu.Unlock()
			h.otherEngineName = other
			ctx := context.Background()
			s, err := h.b.getEngineSettings(ctx, settings.Request{Engine: engine}, "")
			if err != nil {
				t.Fatal(err)
			}
			h.otherEnginePort.Store(int32(s.Settings.ServerPort))
			req := settings.Request{Engine: engine, ExpectedRevision: s.Revision, RequestID: settingsID(), Settings: s.Settings}
			req.Settings.ProxyPort = reserveLoopbackPort(t)
			preview, err := h.b.previewEngineSettings(ctx, req, "")
			if err != nil {
				t.Fatalf("preview error: %v", err)
			}
			if len(preview.Errors) != 0 {
				t.Fatalf("expected proxy change with shared saved server port to be accepted, got errors: %+v", preview.Errors)
			}
			receipt, err := h.b.applyEngineSettings(ctx, req, "")
			if err != nil || receipt.Phase != "succeeded" {
				t.Fatalf("expected apply to succeed, got receipt=%+v err=%v", receipt, err)
			}
		})
		t.Run(engine+"/unchanged request accepted", func(t *testing.T) {
			h := newSettingsHarness(t)
			h.launchMu.Lock()
			h.launch.Running = false
			h.launchMu.Unlock()
			h.otherEngineName = other
			ctx := context.Background()
			s, err := h.b.getEngineSettings(ctx, settings.Request{Engine: engine}, "")
			if err != nil {
				t.Fatal(err)
			}
			h.otherEnginePort.Store(int32(s.Settings.ServerPort))
			req := settings.Request{Engine: engine, ExpectedRevision: s.Revision, RequestID: settingsID(), Settings: s.Settings}
			preview, err := h.b.previewEngineSettings(ctx, req, "")
			if err != nil {
				t.Fatalf("preview error: %v", err)
			}
			if len(preview.Errors) != 0 {
				t.Fatalf("expected unchanged request with shared saved server port to be accepted, got errors: %+v", preview.Errors)
			}
			receipt, err := h.b.applyEngineSettings(ctx, req, "")
			if err != nil || receipt.Phase != "succeeded" {
				t.Fatalf("expected apply to succeed, got receipt=%+v err=%v", receipt, err)
			}
		})
		t.Run(engine+"/changed server port matching other engine refused", func(t *testing.T) {
			h := newSettingsHarness(t)
			h.launchMu.Lock()
			h.launch.Running = false
			h.launchMu.Unlock()
			h.otherEngineName = other
			ctx := context.Background()
			s, err := h.b.getEngineSettings(ctx, settings.Request{Engine: engine}, "")
			if err != nil {
				t.Fatal(err)
			}
			otherPort := reserveLoopbackPort(t)
			h.otherEnginePort.Store(int32(otherPort))
			req := settings.Request{Engine: engine, ExpectedRevision: s.Revision, RequestID: settingsID(), Settings: s.Settings}
			req.Settings.ServerPort = otherPort
			preview, err := h.b.previewEngineSettings(ctx, req, "")
			if err != nil {
				t.Fatalf("preview error: %v", err)
			}
			if msg := preview.Errors["ports"]; !strings.Contains(msg, "another configured engine") {
				t.Fatalf("expected changed server port conflict, got %+v", preview.Errors)
			}
			if _, err := h.b.applyEngineSettings(ctx, req, ""); err == nil || !strings.Contains(err.Error(), "another configured engine") {
				t.Fatalf("expected apply refusal for changed server port conflict, got %v", err)
			}
		})
		t.Run(engine+"/proxy port matching other engine refused", func(t *testing.T) {
			h := newSettingsHarness(t)
			h.launchMu.Lock()
			h.launch.Running = false
			h.launchMu.Unlock()
			h.otherEngineName = other
			ctx := context.Background()
			s, err := h.b.getEngineSettings(ctx, settings.Request{Engine: engine}, "")
			if err != nil {
				t.Fatal(err)
			}
			otherPort := reserveLoopbackPort(t)
			h.otherEnginePort.Store(int32(otherPort))
			req := settings.Request{Engine: engine, ExpectedRevision: s.Revision, RequestID: settingsID(), Settings: s.Settings}
			req.Settings.ProxyPort = otherPort
			preview, err := h.b.previewEngineSettings(ctx, req, "")
			if err != nil {
				t.Fatalf("preview error: %v", err)
			}
			if msg := preview.Errors["ports"]; !strings.Contains(msg, "another configured engine") {
				t.Fatalf("expected proxy port conflict, got %+v", preview.Errors)
			}
			if _, err := h.b.applyEngineSettings(ctx, req, ""); err == nil || !strings.Contains(err.Error(), "another configured engine") {
				t.Fatalf("expected apply refusal for proxy port conflict, got %v", err)
			}
		})
		t.Run(engine+"/kept server port occupied while stopped refused", func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal("could not open occupied port listener")
			}
			defer ln.Close()
			occupiedPort := ln.Addr().(*net.TCPAddr).Port
			h := newSettingsHarness(t)
			h.launchMu.Lock()
			h.launch.Running = false
			h.launch.ServerPort = occupiedPort
			h.launchMu.Unlock()
			h.otherEngineName = other
			h.otherEnginePort.Store(0)
			ctx := context.Background()
			s, err := h.b.getEngineSettings(ctx, settings.Request{Engine: engine}, "")
			if err != nil {
				t.Fatal(err)
			}
			req := settings.Request{Engine: engine, ExpectedRevision: s.Revision, RequestID: settingsID(), Settings: s.Settings}
			preview, err := h.b.previewEngineSettings(ctx, req, "")
			if err != nil {
				t.Fatalf("preview error: %v", err)
			}
			if msg := preview.Errors["ports"]; !strings.Contains(msg, "already in use") {
				t.Fatalf("expected occupied port conflict, got %+v", preview.Errors)
			}
			if _, err := h.b.applyEngineSettings(ctx, req, ""); err == nil || !strings.Contains(err.Error(), "already in use") {
				t.Fatalf("expected apply refusal for occupied port, got %v", err)
			}
		})
	}
}
