// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/clustertrusttest"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
	"nvpair-ui-broker/relay"
)

func TestSettingsRecoveryRouteHealth(t *testing.T) {
	proxy := &proxyProcess{}
	if localBackendPort(proxy) != 0 {
		t.Fatal("absent target counted as usable route")
	}
	const port = 32771
	proxy.appliedBackend = &proxyLocalBackend{Engine: "ollama", Host: "127.0.0.1", Port: port, Healthy: true}
	if localBackendPort(proxy) != port {
		t.Fatal("healthy target did not count as usable route")
	}
	proxy.appliedBackend.Healthy = false
	if localBackendPort(proxy) != 0 {
		t.Fatal("unhealthy target counted as usable route")
	}
}

func TestSettingsRecoveryCoordinatedSwap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		relayed bool
		refused bool
	}{
		{name: "local_refused", refused: true},
		{name: "local_late_failure"},
		{name: "relayed_refused", relayed: true, refused: true},
		{name: "relayed_late_failure", relayed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkSettingsRecoverySwap(t, tc.relayed, tc.refused)
		})
	}
}

// Recovery reconfigures the engine only after it has tried to take the local
// route away from the proxy, and a push that never finishes cannot stop it.
func TestSettingsRecoveryWithdrawsRouteBeforeConfigure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stuck bool
	}{{name: "push_held"}, {name: "push_never_finishes", stuck: true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkSettingsRecoveryWithdrawal(t, tc.stuck) })
		})
	}
}

func checkSettingsRecoveryWithdrawal(t *testing.T, stuck bool) {
	f := newRecoveryIsolationFixture(t, false)
	previous := settings.Config{ServerPort: recoveryConfiguredPort, ProxyPort: recoveryProxyPort}
	_, err := updateSettingsRecord(f.b.clusterManagerConfigDir(), "ollama", false, func(*engineSettingsRecord) (*engineSettingsRecord, error) {
		return &engineSettingsRecord{
			Snapshot: settings.Snapshot{
				NodeID: f.b.nodeID, Engine: "ollama", Phase: "failed",
				Settings: previous, Revision: recoveryBaseRevision, AppliedRevision: recoveryBaseRevision,
			},
			Previous: previous,
			Receipts: make(map[string]settingsReceipt),
		}, nil
	})
	if err != nil {
		t.Fatal("could not initialize the scratch settings journal")
	}
	release := make(chan struct{})
	open := sync.OnceFunc(func() { close(release) })
	t.Cleanup(open) // before the fixture's cleanup
	f.b.testBeforeBackendPush = func(bool) { <-release }

	began := time.Now()
	f.start(func() { f.b.recoverEngineSettingsInOperation("ollama") })
	if stuck {
		f.expect(recoveryEngineSide, "engine:configure-launch", true)
		if waited := time.Since(began); waited != proxyCallTimeout {
			t.Fatalf("recovery waited %s for a stuck withdrawal", waited)
		}
		return
	}
	for waiting := true; waiting; {
		synctest.Wait()
		select {
		case frame := <-f.frames:
			if f.accept(frame) {
				t.Fatal("recovery sent a request before the local route was withdrawn")
			}
		default:
			waiting = false
		}
	}
	open()
	f.backendUpdate(f.expect(recoveryProxySide, "node/set-local-backend", true), false, 0)
	f.expect(recoveryEngineSide, "engine:configure-launch", true)
}

const (
	recoveryConfiguredPort = 32770 // C: previous configured server
	recoveryEffectivePort  = 32771 // E: observed running listener
	recoveryProxyPort      = 32772 // P: previous ready proxy
	recoveryBaseRevision   = 4
	recoveryProxyRefusal   = "synthetic proxy refused candidate"
	recoveryApplyFailure   = "synthetic apply failed after compensation"
	recoveryPipeBarrier    = "test:settings-recovery-barrier"
)

func checkSettingsRecoverySwap(t *testing.T, relayed, refused bool) {
	f := newRecoveryIsolationFixture(t, relayed)
	previous := settings.Config{ServerPort: recoveryConfiguredPort, ProxyPort: recoveryProxyPort}
	launch := settings.LaunchState{
		Engine: "ollama", ServerPort: previous.ServerPort, EffectivePort: recoveryEffectivePort,
		Running: true, Editable: true, Format: "pair-arguments-v1",
	}
	request := settings.Request{
		Engine: launch.Engine, ExpectedRevision: recoveryBaseRevision, RequestID: "synthetic-swap",
		Settings: settings.Config{ServerPort: previous.ProxyPort, ProxyPort: launch.EffectivePort},
	}

	// Only seed an idle baseline, avoiding the configured-port environment
	// lookup for a new record. Apply itself must write the failed journal.
	_, seedErr := updateSettingsRecord(f.b.clusterManagerConfigDir(), launch.Engine, false, func(current *engineSettingsRecord) (*engineSettingsRecord, error) {
		if current != nil {
			return nil, errors.New("scratch journal was not empty")
		}
		return &engineSettingsRecord{
			Snapshot: settings.Snapshot{
				NodeID: f.b.nodeID, Engine: launch.Engine, Phase: "idle",
				Settings: previous, Revision: recoveryBaseRevision, AppliedRevision: recoveryBaseRevision,
			},
			Receipts: make(map[string]settingsReceipt),
		}, nil
	})
	if seedErr != nil {
		t.Fatal("could not initialize scratch settings baseline")
	}
	f.b.settingsStartupPort(launch.Engine, previous.ProxyPort)

	// Guard both live-listener exemptions before dispatch. The broker sees a
	// change from C to P (restart), the server takes the current ready proxy
	// port P, and the proxy takes the running listener E that is being vacated.
	// Neither candidate reaches the broker's socket-availability check. This
	// exercises broker admission, not the real engine-manager's swap behavior.
	ready, proxyPort := f.proxy.Status()
	restart := launch.Running && request.Settings.ServerPort != launch.ServerPort
	if !ready || !launch.Editable || !restart || proxyPort != previous.ProxyPort ||
		request.Settings.ServerPort != proxyPort || request.Settings.ProxyPort != launch.EffectivePort ||
		launch.ServerPort == launch.EffectivePort || request.Settings.ServerPort == launch.EffectivePort {
		t.Fatal("synthetic swap does not meet both listener exemptions")
	}
	for _, port := range []int{launch.ServerPort, launch.EffectivePort, proxyPort} {
		switch port {
		case defaultOllamaPort, defaultLMStudioPort, defaultOMLXPort, defaultLlamaCPPPort,
			engineManagerHTTPPort, engineControlPort, nodeInfoHTTPPort, errorsHTTPPort, workloadHTTPPort,
			clusterManagerHTTPPort, f.b.currentOllamaHostAlias().Port:
			t.Fatal("synthetic swap contains a stock or reserved port")
		}
		if port < 1 || port > 65535 {
			t.Fatal("synthetic swap contains an invalid port")
		}
	}

	f.refreshHealth(http.StatusOK)
	finishApply := f.beginApply(request, "initial-apply")
	f.replyToEngineQuery("engine:get-launch", launch)
	preview := f.expect(recoveryEngineSide, "engine:preview-launch", true)
	var observedRequest settings.Request
	f.decode(preview.Params, &observedRequest)
	if observedRequest != request {
		t.Fatal("preview did not receive the exact candidate request")
	}
	f.respond(recoveryEngineSide, preview, settings.Preview{Settings: request.Settings, Restart: restart})
	configured := f.expect(recoveryEngineSide, "engine:configured-ports", true)
	if string(configured.Params) != "null" {
		t.Fatal("configured-ports request had unexpected parameters")
	}
	f.respond(recoveryEngineSide, configured, struct {
		Engines []settings.LaunchState `json:"engines"`
	}{Engines: []settings.LaunchState{}})
	f.backendUpdate(f.expect(recoveryProxySide, "node/set-local-backend", true), false, recoveryEffectivePort)
	configure, candidate := f.expectConfigure(request.Settings, true, false)
	f.portCallback(candidate, "rebind", "candidate-rebind", request.Settings.ProxyPort, refused)
	f.assertProxyPort(map[bool]int{true: previous.ProxyPort, false: request.Settings.ProxyPort}[refused])
	// Both callbacks nominate the authorized candidate. The broker, not the
	// fixture worker, chooses the captured previous port for rollback.
	f.portCallback(candidate, "rollback", "previous-rollback", previous.ProxyPort, false)
	f.assertProxyPort(previous.ProxyPort)
	f.reject(recoveryEngineSide, configure, recoveryApplyFailure)
	f.replyToEngineQuery("engine:get-launch", launch)
	f.backendUpdate(f.expect(recoveryProxySide, "node/set-local-backend", true), true, recoveryEffectivePort)
	receipt := finishApply()
	f.settle()
	if receipt.Phase != "failed" || receipt.Revision != recoveryBaseRevision+1 || receipt.Hash == "" {
		t.Fatal("candidate did not produce a failed revision receipt")
	}
	if f.count("engine:configure-launch") != 1 || f.count("set-port") != 2 || f.projections == 0 {
		t.Fatal("unexpected candidate operation or projection count")
	}
	f.assertFailed(request, previous, receipt)
	f.assertProxyPort(previous.ProxyPort)
	f.assertRegistration(previous.ProxyPort)
	f.duplicate(request, "pre-reload-duplicate", receipt)

	// Explicitly discard the in-memory journal; recoverEngineSettings must
	// read the scratch file on disk. The same synthetic peers stay attached.
	f.b.engineConfigMu.Lock()
	f.b.engineSettings = nil
	f.b.engineSettingsEpoch = ""
	f.b.engineConfigMu.Unlock()
	var excluded []string
	recovered := f.start(func() { excluded = f.b.recoverEngineSettings() })
	pending, restore := f.expectConfigure(previous, false, true)
	if restore.OperationID == candidate.OperationID {
		t.Fatal("recovery reused the candidate operation")
	}
	view, err := readSettingsJournal(f.b.clusterManagerConfigDir())
	if r := view[launch.Engine]; err != nil || r == nil || r.Receipts[request.RequestID] != receipt || r.Snapshot.Settings != previous ||
		r.Snapshot.Phase != "failed" || r.Snapshot.Revision != receipt.Revision {
		t.Fatal("recovery configure started without the failed journal record")
	}
	if !f.b.engineConfigMu.TryLock() {
		t.Fatal("recovery configure did not release the settings lock")
	}
	blocked := f.b.settingsRecoveryBlocked[launch.Engine]
	f.b.engineConfigMu.Unlock()
	if !blocked {
		t.Fatal("recovery did not block availability while configure was held")
	}
	f.assertRegistration(0)

	// Withhold this configure response as a barrier. Reconcile must finish
	// with no engine:status request, health probe, registration, or healthy
	// backend push. A zero-port unhealthy push is legal while suppressed.
	denyProbe := &recoveryHealthTransport{}
	suppressed := f.start(func() {
		f.b.reconcileAdvertise(&http.Client{Transport: denyProbe, Timeout: time.Second})
	})
	f.await(suppressed, true)
	f.wireBarrier()
	if denyProbe.calls.Load() != 0 {
		t.Fatal("suppressed advertiser issued a health probe")
	}
	f.assertRegistration(0)

	f.portCallback(restore, "rebind", "recovery-rebind", previous.ProxyPort, false)
	// Like engine-manager: claim the attempt and record its result before replying.
	for _, method := range []string{"admit-attempt", "settle-attempt"} {
		relayCtx, relayCancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := f.b.handleSettingsRelayOp(relayCtx, relayCancel, settings.Relay{Method: method, Request: settings.Request{Engine: restore.Engine, RequestID: restore.OperationID}})
		relayCancel()
		if err != nil {
			t.Fatal("recovery attempt was not admitted and settled")
		}
	}
	f.respond(recoveryEngineSide, pending, launch)
	f.await(recovered, false)
	f.settle()
	if len(excluded) != 0 || f.count("engine:configure-launch") != 2 || f.count("set-port") != 3 {
		t.Fatal("recovery did not reconcile exactly the previous settings and proxy port")
	}
	if !f.b.engineConfigMu.TryLock() {
		t.Fatal("settings lock was not idle after recovery")
	}
	blocked = f.b.settingsRecoveryBlocked[launch.Engine]
	f.b.engineConfigMu.Unlock()
	if blocked {
		t.Fatal("successful recovery left availability blocked")
	}
	f.assertFailed(request, previous, receipt)
	f.assertProxyPort(previous.ProxyPort)
	f.assertRegistration(0)

	// Test the refresh, not actual forwarding. Failed health must suppress
	// advertising; successful health must push a fresh loopback target at E
	// while advertising only the distinct proxy port P.
	f.refreshHealth(http.StatusServiceUnavailable)
	f.refreshHealth(http.StatusOK)
	f.duplicate(request, "post-refresh-duplicate", receipt)
	f.assertFailed(request, previous, receipt)
	f.assertProxyPort(previous.ProxyPort)
	f.assertRegistration(previous.ProxyPort)
}

// recoveryHealthTransport is scoped to a single reconciliation. An empty URL
// forbids all probes; otherwise exactly one request is allowed. It cannot dial
// or fall back to another transport, even on a mismatch.
type recoveryHealthTransport struct {
	url        string
	status     int
	calls      atomic.Int32
	unexpected atomic.Bool
}

func (h *recoveryHealthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if h.calls.Add(1) != 1 || h.url == "" || req.Method != http.MethodGet || req.URL.String() != h.url || req.Body != nil {
		h.unexpected.Store(true)
		return nil, errors.New("unexpected synthetic health probe")
	}
	return &http.Response{StatusCode: h.status, Body: http.NoBody, Request: req}, nil
}

const (
	recoveryEngineSide = iota
	recoveryProxySide
)

type recoveryIsolationFrame struct {
	side int
	msg  *Message
}

type recoveryIsolationPipe struct {
	brokerConn, workerConn net.Conn
	broker, worker         *Peer
}

type recoveryIsolationFixture struct {
	t      *testing.T
	b      *Broker
	proxy  *proxyProcess
	caller string
	ctx    context.Context
	frames chan recoveryIsolationFrame
	joined []<-chan struct{}
	pipes  [2]*recoveryIsolationPipe

	// The owner consumes the wire trace and scripts every reply. Only pipe
	// pumps and production calls run asynchronously, with no test assertions
	// on those goroutines.
	requests    []recoveryIsolationFrame
	lastID      [2]int64
	projections int
}

func newRecoveryIsolationFixture(t *testing.T, relayed bool) *recoveryIsolationFixture {
	t.Helper()
	root := privateDir(t)
	clusterDir := filepath.Join(root, "cluster")
	b := &Broker{clusterDir: clusterDir, nodeID: "synthetic-target", regCache: relay.NewRegistrationCache()}
	path, err := b.engineSettingsPath()
	if err != nil || path != filepath.Join(root, "engine-settings-operations.json") {
		t.Fatal("settings journal is not scoped to the scratch cluster")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	f := &recoveryIsolationFixture{t: t, b: b, ctx: ctx, frames: make(chan recoveryIsolationFrame)}
	t.Cleanup(func() {
		cancel()
		for _, p := range f.pipes {
			if p != nil {
				_ = p.brokerConn.Close()
				_ = p.workerConn.Close()
				p.broker.Close()
				p.worker.Close()
			}
		}
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		for _, done := range f.joined {
			select {
			case <-done:
			case <-cleanup.Done():
				t.Error("in-memory workers did not join during cleanup")
				return
			}
		}
		if !f.waitIdle(cleanup) {
			t.Error("broker settings work did not settle during cleanup")
		}
	})
	if relayed {
		f.caller = "synthetic-caller"
		clustertrusttest.Join(t, clusterDir, "synthetic-cluster", b.nodeID, f.caller)
	}
	for side := range f.pipes {
		brokerConn, workerConn := net.Pipe()
		p := &recoveryIsolationPipe{
			brokerConn: brokerConn, workerConn: workerConn,
			broker: NewPeer(NewCodec(brokerConn)), worker: NewPeer(NewCodec(workerConn)),
		}
		f.pipes[side] = p
		deadline, _ := ctx.Deadline()
		if brokerConn.SetDeadline(deadline) != nil || workerConn.SetDeadline(deadline) != nil {
			t.Fatal("could not bound in-memory RPC transport")
		}
		f.start(func() { p.broker.Serve(nil, nil) })
		f.start(func() {
			for {
				msg, err := p.worker.Codec().Read()
				if err != nil {
					msg = nil
				}
				select {
				case f.frames <- recoveryIsolationFrame{side: side, msg: msg}:
				case <-ctx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		})
	}
	b.setEngineMgr(&rpcWorker{peer: f.pipes[recoveryEngineSide].broker})
	f.proxy = &proxyProcess{peer: f.pipes[recoveryProxySide].broker, ready: true, port: recoveryProxyPort}
	b.setProxy(f.proxy)
	return f
}

func (f *recoveryIsolationFixture) start(work func()) <-chan struct{} {
	done := make(chan struct{})
	f.joined = append(f.joined, done)
	go func() {
		defer close(done)
		work()
	}()
	return done
}

func (f *recoveryIsolationFixture) decode(raw json.RawMessage, target interface{}) {
	f.t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(target) != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		f.t.Fatal("invalid synthetic exchange payload")
	}
}

// accept drains projection notifications independently of where they interleave
// with the scripted work. Other notifications and all requests must be matched
// explicitly by the current step.
func (f *recoveryIsolationFixture) accept(frame recoveryIsolationFrame) bool {
	f.t.Helper()
	msg := frame.msg
	if msg == nil {
		f.t.Fatal("in-memory RPC read failed")
	}
	if msg.IsRequest() {
		var id int64
		f.decode(*msg.ID, &id)
		if id <= f.lastID[frame.side] || msg.Result != nil || msg.Error != nil {
			f.t.Fatal("in-memory request had an invalid or repeated correlation")
		}
		f.lastID[frame.side] = id
		f.requests = append(f.requests, frame)
	} else if !msg.IsNotification() || msg.Result != nil || msg.Error != nil {
		f.t.Fatal("unexpected in-memory RPC envelope")
	}
	if frame.side == recoveryEngineSide && msg.IsNotification() && msg.Method == "engine:settings-projection" {
		var all []settings.Snapshot
		f.decode(msg.Params, &all)
		if len(all) != 1 || all[0].Engine != "ollama" {
			f.t.Fatal("unexpected settings projection")
		}
		f.projections++
		return false
	}
	return true
}

func (f *recoveryIsolationFixture) next() recoveryIsolationFrame {
	f.t.Helper()
	for {
		select {
		case frame := <-f.frames:
			if f.accept(frame) {
				return frame
			}
		case <-f.ctx.Done():
			f.t.Fatal("timed out waiting for in-memory RPC frame")
		}
	}
}

func (f *recoveryIsolationFixture) expect(side int, method string, request bool) *Message {
	f.t.Helper()
	frame := f.next()
	if frame.side != side || frame.msg.Method != method || frame.msg.IsRequest() != request {
		f.t.Fatal("unexpected in-memory RPC exchange order")
	}
	return frame.msg
}

func (f *recoveryIsolationFixture) respond(side int, msg *Message, result interface{}) {
	f.t.Helper()
	if f.pipes[side].worker.Respond(msg.ID, result) != nil {
		f.t.Fatal("could not send synthetic RPC response")
	}
}

func (f *recoveryIsolationFixture) reject(side int, msg *Message, reason string) {
	f.t.Helper()
	if f.pipes[side].worker.RespondError(msg.ID, -32000, reason) != nil {
		f.t.Fatal("could not send synthetic RPC refusal")
	}
}

func (f *recoveryIsolationFixture) replyToEngineQuery(method string, result interface{}) {
	f.t.Helper()
	msg := f.expect(recoveryEngineSide, method, true)
	var params struct {
		Engine string `json:"engine"`
	}
	f.decode(msg.Params, &params)
	if params.Engine != "ollama" {
		f.t.Fatal("engine query selected the wrong engine")
	}
	f.respond(recoveryEngineSide, msg, result)
}

func (f *recoveryIsolationFixture) expectConfigure(want settings.Config, resume, requireSuppression bool) (*Message, settings.Configure) {
	f.t.Helper()
	withdrew := false
	for {
		frame := f.next()
		if requireSuppression && f.suppressedBackend(frame) {
			withdrew = true
			continue
		}
		if frame.side != recoveryEngineSide || !frame.msg.IsRequest() || frame.msg.Method != "engine:configure-launch" {
			f.t.Fatal("expected a configure request after availability updates")
		}
		if requireSuppression && !withdrew {
			f.t.Fatal("recovery did not withdraw the local route before configure")
		}
		var configure settings.Configure
		f.decode(frame.msg.Params, &configure)
		if configure.Engine != "ollama" || configure.OperationID == "" || configure.Settings != want || configure.Resume != resume {
			f.t.Fatal("configure request had unexpected settings or resume state")
		}
		return frame.msg, configure
	}
}

func (f *recoveryIsolationFixture) portCallback(configure settings.Configure, method, id string, port int, refused bool) {
	f.t.Helper()
	f.b.handleEngineSettingsRead(settingsJSON(settings.Relay{
		ID: id, Method: method,
		Request: settings.Request{Engine: configure.Engine, RequestID: configure.OperationID, Settings: settings.Config{ProxyPort: configure.Settings.ProxyPort}},
	}))
	msg := f.expect(recoveryProxySide, "set-port", true)
	var params struct {
		Port        int    `json:"port"`
		OperationID string `json:"operationId"`
	}
	f.decode(msg.Params, &params)
	if params.Port != port || params.OperationID == "" {
		f.t.Fatal("proxy set-port did not use the authorized binding")
	}
	wantError := ""
	if refused {
		wantError = recoveryProxyRefusal
		f.reject(recoveryProxySide, msg, recoveryProxyRefusal)
	} else {
		f.respond(recoveryProxySide, msg, proxyReadyParams{Port: port})
	}
	if string(f.relayResult(id, wantError)) != "null" {
		f.t.Fatal("port callback returned an unexpected result")
	}
}

func (f *recoveryIsolationFixture) relayResult(id, wantError string) json.RawMessage {
	f.t.Helper()
	msg := f.expect(recoveryEngineSide, "engine:settings-reply", false)
	var reply struct {
		ID     string          `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	f.decode(msg.Params, &reply)
	if reply.ID != id || reply.Error != wantError || reply.Result == nil {
		f.t.Fatal("settings relay did not return the expected correlated outcome")
	}
	return reply.Result
}

func (f *recoveryIsolationFixture) beginApply(request settings.Request, id string) func() settingsReceipt {
	f.t.Helper()
	if f.caller != "" {
		f.b.handleEngineSettingsRead(settingsJSON(settings.Relay{ID: id, Method: "apply", Request: request, Caller: f.caller}))
		return func() settingsReceipt {
			var receipt settingsReceipt
			f.decode(f.relayResult(id, ""), &receipt)
			return receipt
		}
	}
	var receipt settingsReceipt
	var err error
	done := f.start(func() { receipt, err = f.b.applyEngineSettings(f.ctx, request, "") })
	return func() settingsReceipt {
		f.await(done, false)
		if err != nil {
			f.t.Fatal("local settings apply did not return a receipt")
		}
		return receipt
	}
}

func (f *recoveryIsolationFixture) duplicate(request settings.Request, id string, want settingsReceipt) {
	f.t.Helper()
	configures, portWrites := f.count("engine:configure-launch"), f.count("set-port")
	got := f.beginApply(request, id)()
	// A returned receipt (or its relayed reply) is downstream of deferred
	// port convergence. Also drain both peer streams before checking counts.
	f.settle()
	if got != want || f.count("engine:configure-launch") != configures || f.count("set-port") != portWrites {
		f.t.Fatal("duplicate apply changed the receipt or performed more writes")
	}
}

func (f *recoveryIsolationFixture) count(method string) int {
	n := 0
	for _, frame := range f.requests {
		if frame.msg.Method == method {
			n++
		}
	}
	return n
}

func (f *recoveryIsolationFixture) assertFailed(request settings.Request, previous settings.Config, receipt settingsReceipt) {
	f.t.Helper()
	if !f.b.engineConfigMu.TryLock() {
		f.t.Fatal("failed settings snapshot was not readable")
	}
	defer f.b.engineConfigMu.Unlock()
	r := f.b.engineSettings[request.Engine]
	if r == nil || !r.Explicit || r.Resume ||
		r.Receipts[request.RequestID] != receipt || r.Previous != previous || r.Snapshot.Settings != previous ||
		r.Snapshot.RequestID != request.RequestID || r.Snapshot.Phase != "failed" || r.Snapshot.Error == "" ||
		r.Snapshot.Revision != receipt.Revision || r.Snapshot.AppliedRevision != recoveryBaseRevision ||
		!r.Snapshot.Running || r.Snapshot.EffectiveServerPort != recoveryEffectivePort || r.Snapshot.EffectiveProxyPort != previous.ProxyPort {
		f.t.Fatal("failed journal did not retain the previous settings, observed listeners, and receipt")
	}
}

func (f *recoveryIsolationFixture) assertProxyPort(want int) {
	f.t.Helper()
	if ready, port := f.proxy.Status(); !ready || port != want {
		f.t.Fatal("proxy ready state did not match the expected port")
	}
}

func (f *recoveryIsolationFixture) assertRegistration(port int) {
	f.t.Helper()
	regs := f.b.regCache.Snapshot()
	if port == 0 {
		if len(regs) != 0 {
			f.t.Fatal("unavailable route remained registered")
		}
	} else if len(regs) != 1 || regs[0].Service != noderec.ServiceOllama || regs[0].Port != port {
		f.t.Fatal("registration did not identify the ready proxy")
	}
}

func (f *recoveryIsolationFixture) backendUpdate(msg *Message, healthy bool, port int) {
	f.t.Helper()
	var update proxyLocalBackend
	f.decode(msg.Params, &update)
	if update.Engine != "ollama" || update.Host != "127.0.0.1" || update.Port != port || update.Healthy != healthy {
		f.t.Fatal("observed local backend did not match expected route health")
	}
	f.respond(recoveryProxySide, msg, true)
}

func (f *recoveryIsolationFixture) suppressedBackend(frame recoveryIsolationFrame) bool {
	f.t.Helper()
	if frame.side != recoveryProxySide || !frame.msg.IsRequest() || frame.msg.Method != "node/set-local-backend" {
		return false
	}
	var update proxyLocalBackend
	f.decode(frame.msg.Params, &update)
	if update.Engine != "ollama" || update.Host != "127.0.0.1" || update.Healthy || (update.Port != 0 && update.Port != recoveryEffectivePort) {
		f.t.Fatal("suppressed operation pushed an unexpected local backend")
	}
	f.respond(recoveryProxySide, frame.msg, true)
	return true
}

func (f *recoveryIsolationFixture) refreshHealth(status int) {
	f.t.Helper()
	transport := &recoveryHealthTransport{url: fmt.Sprintf("http://localhost:%d/", recoveryEffectivePort), status: status}
	done := f.start(func() {
		f.b.reconcileAdvertise(&http.Client{Transport: transport, Timeout: time.Second})
	})
	f.replyToEngineQuery("engine:status", struct {
		Running bool `json:"running"`
		Port    int  `json:"port"`
	}{Running: true, Port: recoveryEffectivePort})
	healthy := status == http.StatusOK
	f.backendUpdate(f.expect(recoveryProxySide, "node/set-local-backend", true), healthy, recoveryEffectivePort)
	f.await(done, false)
	f.settle()
	if transport.calls.Load() != 1 || transport.unexpected.Load() {
		f.t.Fatal("advertiser did not probe exactly the effective listener")
	}
	if healthy {
		f.assertRegistration(recoveryProxyPort)
	} else {
		f.assertRegistration(0)
	}
}

func (f *recoveryIsolationFixture) await(done <-chan struct{}, allowSuppression bool) {
	f.t.Helper()
	for {
		select {
		case <-done:
			return
		case frame := <-f.frames:
			if f.accept(frame) && !(allowSuppression && f.suppressedBackend(frame)) {
				f.t.Fatal("unexpected RPC while waiting for broker work to finish")
			}
		case <-f.ctx.Done():
			f.t.Fatal("broker work did not finish within the fixture deadline")
		}
	}
}

func (f *recoveryIsolationFixture) waitIdle(ctx context.Context) bool {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if f.b.engineConfigMu.TryLock() {
			publishing := f.b.settingsPublishing || f.b.settingsPublication != nil
			f.b.engineConfigMu.Unlock()
			if !publishing && f.b.settingsRelayMu.TryLock() {
				relaying := len(f.b.settingsCancels) != 0 || len(f.b.activeSettings) != 0
				f.b.settingsRelayMu.Unlock()
				if !relaying && !f.b.portOperation("ollama").active.Load() {
					return true
				}
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func (f *recoveryIsolationFixture) settle() {
	f.t.Helper()
	if !f.waitIdle(f.ctx) {
		f.t.Fatal("settings publication, relays, or port operations did not settle")
	}
	f.wireBarrier()
}

// Each fixture-only marker is ordered behind earlier frames on its pipe. The
// owner must consume both to prove there is no unread RPC before the barrier.
func (f *recoveryIsolationFixture) wireBarrier() {
	f.t.Helper()
	for _, p := range f.pipes {
		if p.broker.Notify(recoveryPipeBarrier, nil) != nil {
			f.t.Fatal("could not enqueue the in-memory drain barrier")
		}
	}
	var seen [2]bool
	for range f.pipes {
		frame := f.next()
		if !frame.msg.IsNotification() || frame.msg.Method != recoveryPipeBarrier || string(frame.msg.Params) != "null" || seen[frame.side] {
			f.t.Fatal("unexpected traffic before the in-memory drain barrier")
		}
		seen[frame.side] = true
	}
}
