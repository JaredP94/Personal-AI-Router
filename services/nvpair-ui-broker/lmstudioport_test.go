// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	settings "nvpair-shared/enginesettings"
)

func TestPlanManagedLMStudioPorts(t *testing.T) {
	free := func(ports ...int) func(int) bool {
		set := map[int]bool{}
		for _, port := range ports {
			set[port] = true
		}
		return func(port int) bool { return set[port] }
	}
	tests := []struct {
		name string
		on   bool
		st   ollamaPortStatus
		free func(int) bool
		want managedPortPlan
	}{
		{"disabled", false, ollamaPortStatus{Port: 1234}, free(1234, 1235), managedPortPlan{}},
		{"stopped default moves", true, ollamaPortStatus{Port: 1234}, free(1234, 1235), managedPortPlan{Enabled: true, BackendPort: 1235}},
		{"running identified default moves", true, ollamaPortStatus{Running: true, Port: 1234}, free(1235), managedPortPlan{Enabled: true, BackendPort: 1235}},
		{"occupied stopped backend advances", true, ollamaPortStatus{Port: 1235}, free(1234, 1236), managedPortPlan{Enabled: true, BackendPort: 1236}},
		{"running backend is preserved", true, ollamaPortStatus{Running: true, Port: 1235}, free(1234, 1236), managedPortPlan{Enabled: true}},
		{"custom backend preserved", true, ollamaPortStatus{Running: true, Port: 12400}, free(1234), managedPortPlan{Enabled: true}},
		{"unknown facade owner blocks", true, ollamaPortStatus{Port: 1235}, free(1235), managedPortPlan{Blocked: "the compatibility port is already in use"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := planManagedLMStudioPorts(tc.on, tc.st, tc.free); got != tc.want {
				t.Fatalf("planManagedLMStudioPorts() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestManagedLMStudioProxyStartupArgs(t *testing.T) {
	b := &Broker{}
	b.lmstudioProxyStartupPort.Store(managedLMStudioFacadePort)
	want := []string{"--port", "1234", "--ignore-persisted-port"}
	if got := b.lmstudioProxyArgs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("managed startup args = %v, want %v", got, want)
	}

	b.lmstudioProxyStartupPort.Store(0)
	if got := b.lmstudioProxyArgs(); len(got) != 0 {
		t.Fatalf("opt-out startup args = %v, want persisted-port behavior", got)
	}
}

func TestLMStudioReadyRetriesTransientStatus(t *testing.T) {
	b := &Broker{lmstudioPortReady: make(chan struct{})}
	p := newFakeProxy(t, "lmstudio-proxy", 12400)
	b.setLMStudioProxy(p.proc)
	var attempts atomic.Int32
	b.setEngineMgr(statusWorker(t, func(method string) (any, string) {
		if method != "engine:status" {
			return nil, "unexpected worker call"
		}
		if attempts.Add(1) == 1 {
			return nil, "temporary status failure"
		}
		return ollamaPortStatus{Port: 12401, Running: true}, ""
	}))
	b.reconcileLMStudioProxyPortOnReady(12400)
	if !isClosed(b.lmstudioPortReady) || attempts.Load() != 2 || b.lmstudioBackendPort.Load() != 12401 {
		t.Fatal("transient LM Studio status failure prevented readiness")
	}
}

func TestManagedLMStudioReadyOpensGateAndPushesBackend(t *testing.T) {
	engineClient, engineServer := net.Pipe()
	proxyClient, proxyServer := net.Pipe()
	t.Cleanup(func() {
		_ = engineClient.Close()
		_ = engineServer.Close()
		_ = proxyClient.Close()
		_ = proxyServer.Close()
	})

	engine := &rpcWorker{peer: NewPeer(NewCodec(engineClient))}
	go engine.peer.Serve(nil, nil)
	proxy := &proxyProcess{peer: NewPeer(NewCodec(proxyClient))}
	go proxy.peer.Serve(nil, nil)

	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.managedLMStudioFacade.Store(true)
	b.lmstudioBackendPort.Store(managedLMStudioBackendStart)
	b.setEngineMgr(engine)
	b.setLMStudioProxy(proxy)

	engineMethod := make(chan string, 1)
	go func() {
		codec := NewCodec(engineServer)
		msg, err := codec.Read()
		if err != nil {
			return
		}
		engineMethod <- msg.Method
		_ = codec.Respond(msg.ID, ollamaPortStatus{Running: true, Port: managedLMStudioBackendStart})
	}()

	backend := make(chan proxyLocalBackend, 1)
	go func() {
		codec := NewCodec(proxyServer)
		msg, err := codec.Read()
		if err != nil {
			return
		}
		var got proxyLocalBackend
		if json.Unmarshal(msg.Params, &got) == nil {
			backend <- got
		}
		_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
	}()

	b.forwardLMStudioProxyNotification("ready", json.RawMessage(`{"version":"test","port":1234}`))

	select {
	case <-b.lmstudioPortReady:
	case <-time.After(2 * time.Second):
		t.Fatal("LM Studio ownership gate did not open")
	}
	select {
	case got := <-engineMethod:
		if got != "engine:status" {
			t.Fatalf("engine method = %q, want engine:status", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LM Studio ready did not refresh engine status")
	}
	select {
	case got := <-backend:
		if got.Engine != "lmstudio" || got.Port != managedLMStudioBackendStart || !got.Healthy {
			t.Fatalf("local backend = %+v, want healthy lmstudio:%d", got, managedLMStudioBackendStart)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LM Studio ready did not push the local backend")
	}
}

func TestManagedLMStudioWrongReadyEntersFallbackAndWarns(t *testing.T) {
	proxyClient, proxyServer := net.Pipe()
	errorsClient, errorsServer := net.Pipe()
	t.Cleanup(func() {
		_ = proxyClient.Close()
		_ = proxyServer.Close()
		_ = errorsClient.Close()
		_ = errorsServer.Close()
	})

	proxy := &proxyProcess{peer: NewPeer(NewCodec(proxyClient))}
	go proxy.peer.Serve(nil, nil)
	errs := &errorsProcess{peer: NewPeer(NewCodec(errorsClient))}
	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.managedLMStudioFacade.Store(true)
	b.lmstudioBackendPort.Store(managedLMStudioBackendStart)
	b.setLMStudioProxy(proxy)
	b.setErrors(errs)

	requestedPorts := make(chan int, 2)
	go func() {
		codec := NewCodec(proxyServer)
		setPortCount := 0
		for {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			if msg.Method == "node/set-local-backend" {
				_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
				return
			}
			var p struct {
				Port int `json:"port"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			requestedPorts <- p.Port
			setPortCount++
			if setPortCount == 1 {
				_ = codec.RespondError(msg.ID, -32000, "occupied")
			} else {
				_ = codec.Respond(msg.ID, proxyReadyParams{Port: p.Port})
			}
		}
	}()

	type warning struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	}
	warnings := make(chan warning, 1)
	go func() {
		msg, err := NewCodec(errorsServer).Read()
		if err != nil {
			return
		}
		var got warning
		if json.Unmarshal(msg.Params, &got) == nil {
			warnings <- got
		}
	}()

	b.forwardLMStudioProxyNotification("ready", json.RawMessage(`{"version":"test","port":1235}`))

	select {
	case <-b.lmstudioPortReady:
	case <-time.After(2 * time.Second):
		t.Fatal("LM Studio fallback did not open the ownership gate")
	}
	if b.managedLMStudioFacade.Load() {
		t.Fatal("managed LM Studio mode remained enabled after compatibility-port failure")
	}
	fallback := int(b.lmstudioProxyStartupPort.Load())
	if fallback == 0 || fallback == managedLMStudioFacadePort || fallback == managedLMStudioBackendStart {
		t.Fatalf("unsafe LM Studio fallback port %d", fallback)
	}

	for i, want := range []int{managedLMStudioFacadePort, fallback} {
		select {
		case got := <-requestedPorts:
			if got != want {
				t.Fatalf("proxy set-port request %d = %d, want %d", i, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing proxy set-port request %d", i)
		}
	}
	select {
	case got := <-warnings:
		if got.ID != lmstudioPortOwnershipBlockedID || got.Message == "" {
			t.Fatalf("warning = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LM Studio fallback did not report a warning")
	}
}

func TestManagedLMStudioRequestsWaitForPortGate(t *testing.T) {
	tests := []struct {
		method string
		params string
	}{
		{"engine:get-installed", `{}`},
		{"engine:status", `{"engine":"lmstudio"}`},
		{"engine:start", `{"engine":"lmstudio"}`},
		{"engine:restart", `{"engine":"lmstudio"}`},
	}
	for _, tc := range tests {
		t.Run(tc.method, func(t *testing.T) {
			engineClient, engineServer := net.Pipe()
			brokerClient, brokerServer := net.Pipe()
			t.Cleanup(func() {
				_ = engineClient.Close()
				_ = engineServer.Close()
				_ = brokerClient.Close()
				_ = brokerServer.Close()
			})

			engine := &rpcWorker{peer: NewPeer(NewCodec(engineClient))}
			go engine.peer.Serve(nil, nil)
			b := &Broker{
				codec:             NewCodec(brokerClient),
				lmstudioPortReady: make(chan struct{}),
			}
			b.managedLMStudioFacade.Store(true)
			b.setEngineMgr(engine)

			method := make(chan string, 1)
			go func() {
				codec := NewCodec(engineServer)
				msg, err := codec.Read()
				if err != nil {
					return
				}
				method <- msg.Method
				_ = codec.Respond(msg.ID, map[string]any{})
			}()
			response := make(chan error, 1)
			go func() {
				_, err := NewCodec(brokerServer).Read()
				response <- err
			}()

			id := json.RawMessage(`7`)
			b.relayToEngine(&Message{
				JSONRPC: "2.0",
				ID:      &id,
				Method:  tc.method,
				Params:  json.RawMessage(tc.params),
			})

			select {
			case got := <-method:
				t.Fatalf("%q was relayed before the LM Studio port gate opened", got)
			case <-time.After(100 * time.Millisecond):
			}
			close(b.lmstudioPortReady)
			select {
			case got := <-method:
				if got != tc.method {
					t.Fatalf("method = %q, want %q", got, tc.method)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%q was not relayed after the LM Studio port gate opened", tc.method)
			}
			select {
			case err := <-response:
				if err != nil {
					t.Fatalf("read broker response: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("broker did not return the relayed response")
			}
		})
	}
}

func TestManagedMoveWarningUsesOnlyKnownCauses(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"engine-changing", "another PAIR process"},
		{"engine-recovery-pending", "did not finish"},
		{"engine-folder-link", "symbolic link"},
		{"engine-folder-access", "private permissions"},
		{"engine-folder-unsafe", "check its folder by hand"},
		{"engine-storage-unsupported", "local APFS"},
		{"unrecognized worker diagnostic", ""},
	} {
		got := managedMoveWarning("the engine could not be moved", managedJournalOutcome{reason: tc.reason})
		if tc.want == "" && got != "the engine could not be moved" || tc.want != "" && !strings.Contains(got, tc.want) {
			t.Error("managed move omitted a recognized cause or exposed an unrecognized one")
		}
	}
}

func TestManagedLMStudioPortGateRequestMatcher(t *testing.T) {
	for _, tc := range []struct {
		method string
		params string
		want   bool
	}{
		{"engine:get-installed", `{}`, true},
		{"engine:status", `{"engine":"lmstudio"}`, true},
		{"engine:start", `{"engine":"lmstudio"}`, true},
		{"engine:restart", `{"engine":"lmstudio"}`, true},
		{"engine:install", `{"engine":"lmstudio"}`, false},
		{"engine:status", `{"engine":"ollama"}`, false},
		{"engine:models", `{"engine":"lmstudio"}`, false},
		{"engine:repair", `{"engine":"lmstudio"}`, false},
		{"engine:intent-status", `{}`, false},
		{"engine:reset-intent", `{}`, false},
		{"engine:status", `{`, false},
	} {
		if got := needsLMStudioPortGate(tc.method, json.RawMessage(tc.params)); got != tc.want {
			t.Errorf("needsLMStudioPortGate(%q, %s) = %v, want %v", tc.method, tc.params, got, tc.want)
		}
	}
}

func TestManagedLMStudioPortGateHonorsCancellation(t *testing.T) {
	b := &Broker{
		ollamaPortReady:   make(chan struct{}),
		lmstudioPortReady: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if b.waitForManagedPortOwnership(ctx) {
		t.Fatal("cancelled ownership wait reported ready")
	}
}

func TestManagedLMStudioFallbackRemainsPendingUntilGateCloses(t *testing.T) {
	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.managedLMStudioFacade.Store(false) // fallback disables managed mode first
	if !b.lmstudioPortOwnershipPending() {
		t.Fatal("fallback became observable before its proxy rebind completed")
	}
	b.markLMStudioPortReady()
	if b.lmstudioPortOwnershipPending() {
		t.Fatal("completed fallback still reports pending")
	}
}

func TestManagedLMStudioConcurrentReadyWaitsForFallbackRebind(t *testing.T) {
	proxyClient, proxyServer := net.Pipe()
	errorsClient, errorsServer := net.Pipe()
	t.Cleanup(func() {
		_ = proxyClient.Close()
		_ = proxyServer.Close()
		_ = errorsClient.Close()
		_ = errorsServer.Close()
	})

	proxy := &proxyProcess{peer: NewPeer(NewCodec(proxyClient))}
	go proxy.peer.Serve(nil, nil)
	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.managedLMStudioFacade.Store(true)
	b.lmstudioBackendPort.Store(managedLMStudioBackendStart)
	b.setLMStudioProxy(proxy)
	b.setErrors(&errorsProcess{peer: NewPeer(NewCodec(errorsClient))})
	fallbackEntered, fallbackRelease := make(chan struct{}), make(chan struct{})
	releaseFallback := sync.OnceFunc(func() { close(fallbackRelease) })
	announceFallback := sync.OnceFunc(func() { close(fallbackEntered) })
	t.Cleanup(releaseFallback)

	requests := make(chan string, 4)
	go func() {
		codec := NewCodec(proxyServer)
		count := 0
		for {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			if msg.Method != "set-port" {
				// Reconciliation also publishes node/set-local-backend asynchronously.
				// It is not another fallback entry and must not close the latch again.
				_ = codec.Respond(msg.ID, nil)
				continue
			}
			count++
			requests <- msg.Method
			if count == 1 {
				_ = codec.RespondError(msg.ID, -32000, "occupied")
			} else {
				announceFallback()
				<-fallbackRelease
				var requested struct {
					Port int `json:"port"`
				}
				if err := json.Unmarshal(msg.Params, &requested); err != nil {
					t.Error(err)
					return
				}
				_ = codec.Respond(msg.ID, proxyReadyParams{Port: requested.Port})
			}
		}
	}()

	b.forwardLMStudioProxyNotification("ready", json.RawMessage(`{"port":1235}`))
	select {
	case method := <-requests:
		if method != "set-port" {
			t.Fatalf("first proxy request = %q, want set-port", method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing compatibility-port rebind")
	}
	deadline := time.After(2 * time.Second)
	for b.managedLMStudioFacade.Load() {
		select {
		case <-deadline:
			t.Fatal("managed mode was not disabled after rebind failure")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	select {
	case <-fallbackEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("missing fallback rebind")
	}
	// Warning notifications no longer block reconciliation. Stall the actual
	// fallback acknowledgement: duplicate ready must not open the gate early.
	b.forwardLMStudioProxyNotification("ready", json.RawMessage(`{"port":1235}`))
	select {
	case <-b.lmstudioPortReady:
		t.Fatal("duplicate ready opened the gate before the fallback rebind")
	case <-time.After(100 * time.Millisecond):
	}

	if _, err := NewCodec(errorsServer).Read(); err != nil {
		t.Fatalf("read fallback warning: %v", err)
	}
	releaseFallback()
	select {
	case <-b.lmstudioPortReady:
	case <-time.After(2 * time.Second):
		t.Fatal("fallback rebind did not open the gate")
	}
}

func TestManagedLMStudioFailedRebindInvalidatesQueuedReady(t *testing.T) {
	proxyClient, proxyServer := net.Pipe()
	t.Cleanup(func() {
		_ = proxyClient.Close()
		_ = proxyServer.Close()
	})
	proxy := &proxyProcess{peer: NewPeer(NewCodec(proxyClient))}
	go proxy.peer.Serve(nil, nil)

	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.managedLMStudioFacade.Store(true)
	b.lmstudioBackendPort.Store(managedLMStudioBackendStart)
	b.lmstudioProxyGeneration.Store(1)
	b.lmstudioProxyPublishedGeneration.Store(1)
	b.setLMStudioProxy(proxy)
	b.lmstudioProxySup = newSupervisor("lmstudio-proxy", noRestartPolicy(), nil)

	requests := make(chan string, 3)
	go func() {
		codec := NewCodec(proxyServer)
		for i := 0; i < 3; i++ {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			requests <- msg.Method
			switch i {
			case 0:
				_ = codec.RespondError(msg.ID, -32000, "primary occupied")
			case 1:
				var request struct {
					Port int `json:"port"`
				}
				_ = json.Unmarshal(msg.Params, &request)
				b.forwardLMStudioProxyNotificationForGeneration(
					1,
					"ready",
					json.RawMessage(fmt.Sprintf(`{"port":%d}`, request.Port)),
				)
				// Model a lost/malformed response after the proxy emitted ready.
				_ = codec.Respond(msg.ID, proxyReadyParams{})
			default:
				_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
			}
		}
	}()

	b.forwardLMStudioProxyNotificationForGeneration(1, "ready", json.RawMessage(`{"port":1235}`))
	select {
	case <-b.lmstudioProxySup.restartCh:
	case <-time.After(2 * time.Second):
		t.Fatal("failed fallback did not request a supervised restart")
	}
	select {
	case <-b.lmstudioPortReady:
		t.Fatal("queued old-generation ready opened the gate before replacement readiness")
	case <-time.After(100 * time.Millisecond):
	}
	if b.lmstudioProxyGeneration.Load() == 1 {
		t.Fatal("failed fallback did not invalidate the current generation")
	}
	if got := b.getLMStudioProxy(); got != nil {
		t.Fatal("failed fallback left the invalidated proxy handle published")
	}

	replacementClient, replacementServer := net.Pipe()
	t.Cleanup(func() {
		_ = replacementClient.Close()
		_ = replacementServer.Close()
	})
	replacement := &proxyProcess{peer: NewPeer(NewCodec(replacementClient))}
	go replacement.peer.Serve(nil, nil)
	replacementGeneration := b.lmstudioProxyGeneration.Add(1)
	b.setLMStudioProxy(replacement)
	b.lmstudioProxyPublishedGeneration.Store(replacementGeneration)
	go func() {
		codec := NewCodec(replacementServer)
		msg, err := codec.Read()
		if err == nil {
			_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
	}()

	fallback := b.lmstudioProxyStartupPort.Load()
	b.forwardLMStudioProxyNotificationForGeneration(
		replacementGeneration,
		"ready",
		json.RawMessage(fmt.Sprintf(`{"port":%d}`, fallback)),
	)
	select {
	case <-b.lmstudioPortReady:
	case <-time.After(2 * time.Second):
		t.Fatal("replacement-generation readiness did not open the gate")
	}
}

func TestPrepareManagedLMStudioFacadeMovesDefaultBackend(t *testing.T) {
	policy, settingsCodec := newTestRPCWorkerPipe(t)
	engine, engineCodec := newTestRPCWorkerPipe(t)
	b := &Broker{lmstudioPortReady: make(chan struct{}), clusterDir: filepath.Join(privateDir(t), "cluster")}
	b.setSettings(policy)
	b.setEngineMgr(engine)

	calls := make(chan string, 4)
	go func() {
		msg, err := settingsCodec.Read()
		if err != nil {
			return
		}
		calls <- msg.Method
		_ = settingsCodec.Respond(msg.ID, map[string]bool{"value": true})
	}()
	go func() {
		status, err := engineCodec.Read()
		if err != nil {
			return
		}
		calls <- status.Method
		var statusRequest struct {
			Engine string `json:"engine"`
			Port   int    `json:"port"`
		}
		if json.Unmarshal(status.Params, &statusRequest) != nil ||
			statusRequest.Engine != "lmstudio" || statusRequest.Port != managedLMStudioFacadePort {
			t.Errorf("engine:status params = %s", status.Params)
		}
		_ = engineCodec.Respond(status.ID, ollamaPortStatus{Running: true, Port: managedLMStudioFacadePort})

		saved, err := engineCodec.Read()
		if err != nil {
			return
		}
		calls <- saved.Method
		_ = engineCodec.Respond(saved.ID, map[string]int{"port": managedLMStudioBackendStart})
		setPort, err := engineCodec.Read()
		if err != nil {
			return
		}
		calls <- setPort.Method
		var request settings.ManagedPortMove
		if json.Unmarshal(setPort.Params, &request) != nil || request.Engine != "lmstudio" || request.Port != 1235 || request.ExpectedSourcePort != 1235 || request.ExpectedListenerPort != 1234 || request.OperationID == "" || !request.Journaled {
			t.Errorf("unexpected managed set-port request %+v", request)
		}
		respondLMStudioJournaledMove(t, b, engine, engineCodec, setPort)
	}()

	b.prepareManagedLMStudioFacadeWithPortCheck(func(port int) bool {
		return port == managedLMStudioFacadePort || port == managedLMStudioBackendStart
	})

	for i, want := range []string{"settings/get-force-ports", "engine:status", "engine:saved-port", "internal:set-port"} {
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("preparation call %d = %q, want %q", i, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing preparation call %d (%s)", i, want)
		}
	}
	if !b.managedLMStudioFacade.Load() {
		t.Fatal("managed LM Studio ownership was not enabled")
	}
	if got := b.lmstudioBackendPort.Load(); got != managedLMStudioBackendStart {
		t.Fatalf("backend port = %d, want %d", got, managedLMStudioBackendStart)
	}
	if got := b.lmstudioProxyStartupPort.Load(); got != managedLMStudioFacadePort {
		t.Fatalf("proxy startup port = %d, want %d", got, managedLMStudioFacadePort)
	}
	select {
	case <-b.lmstudioPortReady:
		t.Fatal("preparation opened the gate before proxy readiness")
	default:
	}
}

func respondLMStudioJournaledMove(t *testing.T, b *Broker, worker *rpcWorker, codec *Codec, msg *Message) {
	t.Helper()
	var move settings.ManagedPortMove
	if err := json.Unmarshal(msg.Params, &move); err != nil || !move.Journaled {
		t.Error("expected journaled move")
		_ = codec.RespondError(msg.ID, -32000, "expected journaled move")
		return
	}
	request := settings.Request{Engine: move.Engine, RequestID: move.OperationID, SourcePort: move.ExpectedSourcePort, Settings: settings.Config{ServerPort: move.Port}}
	for _, method := range []string{settings.BeginManagedMove, settings.SettleManagedMove} {
		if method == settings.SettleManagedMove {
			request.SourcePort = 0
		}
		if err := b.handleManagedJournalRelay(t.Context(), worker, settings.Relay{Method: method, Request: request}); err != nil {
			t.Errorf("managed callback %s: %v", method, err)
			_ = codec.RespondError(msg.ID, -32000, "callback refused")
			return
		}
	}
	_ = codec.Respond(msg.ID, settings.ManagedPortResult{Begun: true, Settled: true, SavedPort: move.Port})
}

func TestPrepareUnmanagedLMStudioPreservesPortsAndWaitsForProxy(t *testing.T) {
	settings, settingsCodec := newTestRPCWorkerPipe(t)
	engine, engineCodec := newTestRPCWorkerPipe(t)
	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.setSettings(settings)
	b.setEngineMgr(engine)

	go func() {
		msg, err := settingsCodec.Read()
		if err == nil {
			_ = settingsCodec.Respond(msg.ID, map[string]bool{"value": false})
		}
	}()
	go func() {
		msg, err := engineCodec.Read()
		if err == nil {
			_ = engineCodec.Respond(msg.ID, ollamaPortStatus{Running: true, Port: 12400})
		}
	}()

	portChecked := false
	b.prepareManagedLMStudioFacadeWithPortCheck(func(int) bool {
		portChecked = true
		return true
	})

	if portChecked {
		t.Fatal("opt-out preparation unexpectedly probed compatibility ports")
	}
	if b.managedLMStudioFacade.Load() {
		t.Fatal("opt-out preparation enabled managed ownership")
	}
	if got := b.lmstudioBackendPort.Load(); got != 12400 {
		t.Fatalf("custom backend = %d, want 12400", got)
	}
	if got := b.lmstudioProxyStartupPort.Load(); got != 0 {
		t.Fatalf("opt-out forced proxy startup port %d", got)
	}
	select {
	case <-b.lmstudioPortReady:
		t.Fatal("opt-out opened the gate before the persisted proxy port was known")
	default:
	}
}

func TestManagedLMStudioBindFailureWaitsForFallbackReady(t *testing.T) {
	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.managedLMStudioFacade.Store(true)
	b.lmstudioBackendPort.Store(managedLMStudioBackendStart)

	b.forwardLMStudioProxyNotification("error", json.RawMessage(`{"code":"bind-failed","port":1234}`))
	select {
	case <-b.lmstudioPortReady:
		t.Fatal("bind failure opened the gate before a fallback proxy bound")
	case <-time.After(100 * time.Millisecond):
	}
	fallback := int(b.lmstudioProxyStartupPort.Load())
	if fallback == 0 || fallback == managedLMStudioFacadePort || fallback == managedLMStudioBackendStart {
		t.Fatalf("unsafe fallback port %d", fallback)
	}

	proxyClient, proxyServer := net.Pipe()
	t.Cleanup(func() {
		_ = proxyClient.Close()
		_ = proxyServer.Close()
	})
	proxy := &proxyProcess{peer: NewPeer(NewCodec(proxyClient))}
	go proxy.peer.Serve(nil, nil)
	b.setLMStudioProxy(proxy)
	go func() {
		codec := NewCodec(proxyServer)
		msg, err := codec.Read()
		if err == nil {
			_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
	}()

	b.forwardLMStudioProxyNotification("ready", json.RawMessage(fmt.Sprintf(`{"port":%d}`, fallback)))
	select {
	case <-b.lmstudioPortReady:
	case <-time.After(2 * time.Second):
		t.Fatal("fallback readiness did not open the gate")
	}
}

func TestManagedLMStudioRestartBindFailureChoosesFallback(t *testing.T) {
	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.managedLMStudioFacade.Store(true)
	b.lmstudioBackendPort.Store(managedLMStudioBackendStart)
	b.markLMStudioPortReady() // a later supervised proxy generation failed

	b.forwardLMStudioProxyNotification("error", json.RawMessage(`{"code":"bind-failed","port":1234}`))
	deadline := time.After(2 * time.Second)
	for b.lmstudioProxyStartupPort.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("queued bind-failure operation did not finish")
		case <-time.After(time.Millisecond):
		}
	}
	if b.managedLMStudioFacade.Load() {
		t.Fatal("restart bind failure left managed ownership enabled")
	}
	fallback := int(b.lmstudioProxyStartupPort.Load())
	if fallback == 0 || fallback == managedLMStudioFacadePort || fallback == managedLMStudioBackendStart {
		t.Fatalf("restart bind failure selected unsafe fallback %d", fallback)
	}
}

func TestManagedLMStudioStaleReadyDoesNotOpenCurrentGate(t *testing.T) {
	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.lmstudioProxyGeneration.Store(2)
	b.forwardLMStudioProxyNotificationForGeneration(1, "ready", json.RawMessage(`{"port":1234}`))
	select {
	case <-b.lmstudioPortReady:
		t.Fatal("stale proxy generation opened the current ownership gate")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestUnmanagedLMStudioProxyCollisionRebindsBeforeGate(t *testing.T) {
	proxyClient, proxyServer := net.Pipe()
	t.Cleanup(func() {
		_ = proxyClient.Close()
		_ = proxyServer.Close()
	})
	proxy := &proxyProcess{peer: NewPeer(NewCodec(proxyClient))}
	go proxy.peer.Serve(nil, nil)

	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.lmstudioBackendPort.Store(12400)
	b.setLMStudioProxy(proxy)

	methods := make(chan string, 2)
	requestedFallback := make(chan int, 1)
	localBackend := make(chan proxyLocalBackend, 1)
	go func() {
		codec := NewCodec(proxyServer)
		for i := 0; i < 2; i++ {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			methods <- msg.Method
			switch msg.Method {
			case "set-port":
				var request struct {
					Port int `json:"port"`
				}
				_ = json.Unmarshal(msg.Params, &request)
				requestedFallback <- request.Port
				_ = codec.Respond(msg.ID, proxyReadyParams{Port: request.Port})
			case "node/set-local-backend":
				var backend proxyLocalBackend
				_ = json.Unmarshal(msg.Params, &backend)
				localBackend <- backend
				_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
			default:
				_ = codec.RespondError(msg.ID, -32601, "unexpected method")
			}
		}
	}()

	b.forwardLMStudioProxyNotification("ready", json.RawMessage(`{"port":12400}`))
	select {
	case <-b.lmstudioPortReady:
	case <-time.After(2 * time.Second):
		t.Fatal("opt-out collision did not finish proxy fallback")
	}

	for i, want := range []string{"set-port", "node/set-local-backend"} {
		select {
		case got := <-methods:
			if got != want {
				t.Fatalf("proxy method %d = %q, want %q", i, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing proxy method %d (%s)", i, want)
		}
	}
	fallback := <-requestedFallback
	if fallback == 0 || fallback == 12400 {
		t.Fatalf("collision fallback = %d", fallback)
	}
	if got := int(b.lmstudioProxyStartupPort.Load()); got != fallback {
		t.Fatalf("cached proxy fallback = %d, want %d", got, fallback)
	}
	if got := int(b.lmstudioBackendPort.Load()); got != 12400 {
		t.Fatalf("custom backend changed to %d", got)
	}
	if got := <-localBackend; got.Port != 12400 {
		t.Fatalf("local backend = %+v, want port 12400", got)
	}
}

func TestUnmanagedLMStudioCollisionRebindsBeforeStatusProbe(t *testing.T) {
	proxyClient, proxyServer := net.Pipe()
	t.Cleanup(func() {
		_ = proxyClient.Close()
		_ = proxyServer.Close()
	})
	proxy := &proxyProcess{peer: NewPeer(NewCodec(proxyClient))}
	go proxy.peer.Serve(nil, nil)
	engine, engineCodec := newTestRPCWorkerPipe(t)

	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.lmstudioBackendPort.Store(12400)
	b.setLMStudioProxy(proxy)
	b.setEngineMgr(engine)

	order := make(chan string, 3)
	go func() {
		codec := NewCodec(proxyServer)
		for i := 0; i < 2; i++ {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			order <- msg.Method
			if msg.Method == "set-port" {
				var request struct {
					Port int `json:"port"`
				}
				_ = json.Unmarshal(msg.Params, &request)
				_ = codec.Respond(msg.ID, proxyReadyParams{Port: request.Port})
			} else {
				_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
			}
		}
	}()
	go func() {
		msg, err := readPastFallbackInventory(engineCodec, 12400)
		if err != nil {
			return
		}
		order <- msg.Method
		_ = engineCodec.Respond(msg.ID, ollamaPortStatus{Port: 12400})
	}()

	b.forwardLMStudioProxyNotification("ready", json.RawMessage(`{"port":12400}`))
	select {
	case <-b.lmstudioPortReady:
	case <-time.After(2 * time.Second):
		t.Fatal("opt-out collision did not finish")
	}
	got := []string{<-order, <-order, <-order}
	if got[0] != "set-port" || got[1] != "engine:status" || got[2] != "node/set-local-backend" {
		t.Fatalf("collision reconciliation order = %v", got)
	}
}

func TestUnknownLMStudioBackendFallbackSkipsUnprovenPorts(t *testing.T) {
	b := &Broker{}
	fallback := b.setLMStudioProxyFallback()
	if fallback == 0 || fallback == managedLMStudioFacadePort || fallback == managedLMStudioBackendStart {
		t.Fatalf("unknown-backend fallback selected unproven port %d", fallback)
	}
}

func TestUnknownLMStudioBackendMovesProxyBeforeStatusProbe(t *testing.T) {
	proxyClient, proxyServer := net.Pipe()
	t.Cleanup(func() {
		_ = proxyClient.Close()
		_ = proxyServer.Close()
	})
	proxy := &proxyProcess{peer: NewPeer(NewCodec(proxyClient))}
	go proxy.peer.Serve(nil, nil)
	engine, engineCodec := newTestRPCWorkerPipe(t)

	b := &Broker{lmstudioPortReady: make(chan struct{})}
	b.setLMStudioProxy(proxy)
	b.setEngineMgr(engine)

	order := make(chan string, 3)
	fallbackPort := make(chan int, 1)
	go func() {
		codec := NewCodec(proxyServer)
		for i := 0; i < 2; i++ {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			order <- msg.Method
			if msg.Method == "set-port" {
				var request struct {
					Port int `json:"port"`
				}
				_ = json.Unmarshal(msg.Params, &request)
				fallbackPort <- request.Port
				_ = codec.Respond(msg.ID, proxyReadyParams{Port: request.Port})
			} else {
				_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
			}
		}
	}()
	go func() {
		msg, err := readPastFallbackInventory(engineCodec, managedLMStudioBackendStart)
		if err != nil {
			return
		}
		order <- msg.Method
		_ = engineCodec.Respond(msg.ID, ollamaPortStatus{Port: managedLMStudioBackendStart})
	}()

	b.forwardLMStudioProxyNotification("ready", json.RawMessage(`{"port":1235}`))
	select {
	case <-b.lmstudioPortReady:
	case <-time.After(2 * time.Second):
		t.Fatal("unknown-backend fallback did not finish")
	}
	got := []string{<-order, <-order, <-order}
	if got[0] != "set-port" || got[1] != "engine:status" || got[2] != "node/set-local-backend" {
		t.Fatalf("unknown-backend reconciliation order = %v", got)
	}
	fallback := <-fallbackPort
	if fallback == managedLMStudioFacadePort || fallback == managedLMStudioBackendStart {
		t.Fatalf("unknown-backend fallback used unsafe port %d", fallback)
	}
}

func TestUnknownCustomBackendStatusFailuresKeepRestoreGated(t *testing.T) {
	parent, supported := journalFixture(t)
	if !supported {
		t.Skip("settings journal unsupported here; the fixture checked the refusal")
	}
	synctest.Test(t, func(t *testing.T) {
		var logs lockedBuffer
		previous := slog.Default()
		writer, flags := log.Writer(), log.Flags()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer func() {
			slog.SetDefault(previous)
			log.SetOutput(writer)
			log.SetFlags(flags)
		}()
		proxyClient, proxyServer := net.Pipe()
		t.Cleanup(func() {
			_ = proxyClient.Close()
			_ = proxyServer.Close()
		})
		proxy := &proxyProcess{peer: NewPeer(NewCodec(proxyClient))}
		go proxy.peer.Serve(nil, nil)
		engine, engineCodec := newTestRPCWorkerPipe(t)

		b := &Broker{
			clusterDir:        filepath.Join(parent, "cluster"),
			lmstudioPortReady: make(chan struct{}),
		}
		b.setLMStudioProxy(proxy)
		b.setEngineMgr(engine)

		statusCalls := make(chan struct{}, 2)
		perReady := 1 + len(journalRetryDelays)
		go func() {
			for i := 0; i < 2*perReady; i++ {
				msg, err := engineCodec.Read()
				if err != nil {
					return
				}
				_ = engineCodec.RespondError(msg.ID, -32000, "status unavailable")
				if (i+1)%perReady == 0 {
					statusCalls <- struct{}{}
				}
			}
		}()
		// Let the pre-fix local-backend call finish so an incorrect gate close is
		// observable instead of blocking on the test pipe.
		go func() {
			codec := NewCodec(proxyServer)
			for {
				msg, err := codec.Read()
				if err != nil {
					return
				}
				_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
			}
		}()

		var retryWait time.Duration
		for _, delay := range journalRetryDelays {
			retryWait += delay
		}
		for i := 0; i < 2; i++ {
			started := time.Now()
			b.forwardLMStudioProxyNotification("ready", json.RawMessage(`{"port":12400}`))
			select {
			case <-statusCalls:
				if elapsed := time.Since(started); elapsed != retryWait {
					t.Fatalf("status attempt %d took %v, want %v in retry delays", i+1, elapsed, retryWait)
				}
			case <-time.After(ollamaStatusBudget + time.Second):
				t.Fatalf("missing status attempt %d", i+1)
			}
			select {
			case <-b.lmstudioPortReady:
				t.Fatalf("status failure %d released restore with unknown custom backend", i+1)
			case <-time.After(100 * time.Millisecond):
			}
		}
		if !bytes.Contains(logs.Bytes(), []byte(`level=WARN msg="LM Studio backend port remains unknown; keeping ownership gate closed"`)) {
			t.Fatalf("missing expected gated-restore warning: %s", logs.Bytes())
		}
	})
}

func TestEngineManagerRespawnReconcilesUnknownCustomBackendBeforeRestore(t *testing.T) {
	var logs lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	proxyClient, proxyServer := net.Pipe()
	t.Cleanup(func() {
		_ = proxyClient.Close()
		_ = proxyServer.Close()
	})
	proxy := &proxyProcess{
		peer:  NewPeer(NewCodec(proxyClient)),
		ready: true,
		port:  12400,
	}
	go proxy.peer.Serve(nil, nil)
	oldEngine, oldEngineCodec := newTestRPCWorkerPipe(t)

	b := &Broker{
		ollamaPortReady:   make(chan struct{}),
		lmstudioPortReady: make(chan struct{}),
	}
	close(b.ollamaPortReady)
	b.setLMStudioProxy(proxy)
	b.setEngineMgr(oldEngine)

	oldStatus := make(chan struct{})
	go func() {
		for i := 0; i <= len(journalRetryDelays); i++ {
			msg, err := oldEngineCodec.Read()
			if err != nil {
				return
			}
			_ = oldEngineCodec.RespondError(msg.ID, -32000, "manager exiting")
		}
		close(oldStatus)
	}()
	restoreDone := make(chan bool, 1)
	go func() { restoreDone <- b.restoreEnabledEnginesAfterPortGate(context.Background()) }()

	b.forwardLMStudioProxyNotification("ready", json.RawMessage(`{"port":12400}`))
	select {
	case <-oldStatus:
	case <-time.After(ollamaStatusBudget + time.Second):
		t.Fatal("initial status failure was not exercised")
	}
	select {
	case <-b.lmstudioPortReady:
		t.Fatal("initial status failure released restore")
	case <-time.After(100 * time.Millisecond):
	}

	newEngine, newEngineCodec := newTestRPCWorkerPipe(t)
	b.setEngineMgr(newEngine)
	order := make(chan string, 4)
	go func() {
		status, err := newEngineCodec.Read()
		if err != nil {
			return
		}
		order <- status.Method
		_ = newEngineCodec.Respond(status.ID, ollamaPortStatus{Port: 12400})

		restore, err := readPastFallbackInventory(newEngineCodec, 12400)
		if err == nil {
			order <- restore.Method
		}
	}()
	go func() {
		codec := NewCodec(proxyServer)
		for remaining := 2; remaining > 0; {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			// Readiness also reconciles telemetry independently of port ownership.
			// Keep the fake alive for both control planes; the ordering assertion
			// below remains specific to engine ownership and restoration.
			if msg.Method == "telemetry/configure" {
				var config struct {
					Revision uint64 `json:"revision"`
				}
				_ = json.Unmarshal(msg.Params, &config)
				_ = codec.Respond(msg.ID, map[string]uint64{"revision": config.Revision})
				continue
			}
			remaining--
			order <- msg.Method
			if msg.Method == "set-port" {
				var request struct {
					Port int `json:"port"`
				}
				_ = json.Unmarshal(msg.Params, &request)
				_ = codec.Respond(msg.ID, proxyReadyParams{Port: request.Port})
			} else {
				_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
			}
		}
	}()

	b.forwardEngineNotification("engine:ready", nil)
	select {
	case <-b.lmstudioPortReady:
	case <-time.After(2 * time.Second):
		t.Fatal("engine-manager respawn did not complete ownership")
	}
	if !<-restoreDone {
		t.Fatal("restore waiter reported cancellation")
	}
	got := []string{<-order, <-order, <-order, <-order}
	want := []string{"engine:status", "set-port", "node/set-local-backend", restoreEnabledEnginesMethod}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("respawn reconciliation order = %v, want %v", got, want)
		}
	}
	if !bytes.Contains(logs.Bytes(), []byte(`level=WARN msg="LM Studio backend port remains unknown; keeping ownership gate closed"`)) {
		t.Fatalf("missing expected gated-restore warning: %s", logs.Bytes())
	}
}

func newTestRPCWorkerPipe(t *testing.T) (*rpcWorker, *Codec) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	worker := &rpcWorker{peer: NewPeer(NewCodec(client))}
	go worker.peer.Serve(nil, nil)
	return worker, NewCodec(server)
}
