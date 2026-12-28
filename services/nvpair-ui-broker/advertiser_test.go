// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-ui-broker/relay"
)

// TestLocalEnginePortFallback: with no engine-manager supervised, the broker
// falls back to the engine's stock port rather than failing — so a broker
// running without engine-manager still advertises at the sensible default.
func TestLocalEnginePortFallback(t *testing.T) {
	b := &Broker{} // no engine-manager worker
	if got, ok := b.localEnginePort("ollama", defaultOllamaPort); !ok || got != defaultOllamaPort {
		t.Errorf("no engine-manager: localEnginePort = (%d, %v), want (%d, true)", got, ok, defaultOllamaPort)
	}
	if got, ok := b.localEnginePort("lmstudio", defaultLMStudioPort); !ok || got != defaultLMStudioPort {
		t.Errorf("no engine-manager: localEnginePort = (%d, %v), want (%d, true)", got, ok, defaultLMStudioPort)
	}
}

func TestRunningEnginePort(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		port int
		ok   bool
	}{
		{name: "running", raw: `{"running":true,"port":1235}`, port: 1235, ok: true},
		{name: "stopped is authoritative", raw: `{"running":false,"port":1235}`},
		{name: "running without a port", raw: `{"running":true,"port":0}`},
		{name: "malformed response", raw: `{`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port, ok := runningEnginePort([]byte(tc.raw))
			if port != tc.port || ok != tc.ok {
				t.Fatalf("runningEnginePort = (%d, %v), want (%d, %v)", port, ok, tc.port, tc.ok)
			}
		})
	}
}

func TestAdvertiserPushDoesNotHoldEngineConfig(t *testing.T) {
	for _, tc := range []struct {
		engine    string
		attach    func(*Broker, *proxyProcess)
		reconcile func(*Broker)
	}{
		{"ollama", (*Broker).setProxy, func(b *Broker) { b.reconcileAdvertise(nil) }},
		{"lmstudio", (*Broker).setLMStudioProxy, func(b *Broker) { b.reconcileAdvertiseLMStudio(nil) }},
		{"omlx", (*Broker).setOMLXProxy, func(b *Broker) { b.reconcileAdvertiseOMLX(nil) }},
		{"llamacpp", (*Broker).setLlamaCPPProxy, func(b *Broker) { b.reconcileAdvertiseLlamaCPP(nil) }},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			for _, blocked := range []bool{false, true} {
				b := &Broker{regCache: relay.NewRegistrationCache(), settingsRecoveryBlocked: map[string]bool{tc.engine: blocked}}
				observed := make(chan bool, 1)
				p := newTelemetryProxyPeer(t, func(c *Codec, m *Message) {
					unlocked := b.engineConfigMu.TryLock()
					if unlocked {
						b.engineConfigMu.Unlock()
					}
					observed <- unlocked && m.Method == "node/set-local-backend"
					_ = c.Respond(m.ID, true)
				})
				tc.attach(b, p)
				tc.reconcile(b)
				select {
				case unlocked := <-observed:
					if !unlocked {
						t.Errorf("proxy push held the engine config lock (blocked=%t)", blocked)
					}
				default:
					t.Error("reconciliation did not synchronously push the proxy update")
				}
			}
		})
	}
}

func TestLMStudioFallbackNeverAdvertisesItsProxy(t *testing.T) {
	proxyClient, proxyServer := net.Pipe()
	defer proxyClient.Close()
	defer proxyServer.Close()
	proxy := &proxyProcess{
		peer:  NewPeer(NewCodec(proxyClient)),
		ready: true,
		port:  defaultLMStudioPort,
	}
	go proxy.peer.Serve(nil, nil)

	localBackend := make(chan proxyLocalBackend, 1)
	go func() {
		codec := NewCodec(proxyServer)
		msg, err := codec.Read()
		if err != nil {
			return
		}
		var got proxyLocalBackend
		if json.Unmarshal(msg.Params, &got) == nil {
			localBackend <- got
		}
		_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
	}()

	b := &Broker{regCache: relay.NewRegistrationCache()}
	b.setLMStudioProxy(proxy)

	// A nil client is intentional: collision detection must short-circuit before
	// any health request can mistake the proxy for LM Studio.
	b.reconcileAdvertiseLMStudio(nil)
	if got := b.regCache.Snapshot(); len(got) != 0 {
		t.Fatalf("LM Studio proxy was advertised as an engine: %+v", got)
	}
	select {
	case got := <-localBackend:
		if got.Port != 0 || got.Healthy {
			t.Fatalf("proxy listener was retained as the local backend: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LM Studio proxy did not receive a cleared local backend")
	}
}

// TestLMStudioFallbackDoesNotOverwriteKnownBackend: when engine-manager is
// unavailable, localEnginePort hands back the stock-port fallback (1234, the
// facade port). The advertiser must not promote that guess into the confirmed
// backend cache, or a later proxy-ready reconcile mistakes the compatibility
// proxy on :1234 for the backend and disables managed mode.
func TestLMStudioFallbackDoesNotOverwriteKnownBackend(t *testing.T) {
	b := &Broker{regCache: relay.NewRegistrationCache()}
	b.lmstudioBackendPort.Store(managedLMStudioBackendStart)

	// No engine-manager and no proxy: the fallback path that used to poison
	// the cache with defaultLMStudioPort.
	b.reconcileAdvertiseLMStudio(nil)

	if got := int(b.lmstudioBackendPort.Load()); got != managedLMStudioBackendStart {
		t.Fatalf("backend cache = %d, want %d (fallback must not overwrite the confirmed backend)", got, managedLMStudioBackendStart)
	}
}

// TestProxyListenPortNoProxy: with no proxy supervised, proxyListenPort is 0,
// so the self-forward collision check (port == proxy port) never falsely trips.
func TestProxyListenPortNoProxy(t *testing.T) {
	b := &Broker{} // no proxy worker
	if got := b.proxyListenPort(); got != 0 {
		t.Errorf("no proxy: proxyListenPort = %d, want 0", got)
	}
}

func TestLocalBackendDiffRetriesAndSeedsReplacement(t *testing.T) {
	b := &Broker{}
	var calls atomic.Int32
	var reject atomic.Bool
	peer := func() *proxyProcess {
		return newTelemetryProxyPeer(t, func(c *Codec, m *Message) {
			calls.Add(1)
			if reject.Swap(false) {
				_ = c.RespondError(m.ID, -32000, "not ready")
				return
			}
			_ = c.Respond(m.ID, true)
		})
	}
	p := peer()
	push := func(port int) { b.setProxyLocalBackend(p, "ollama", port, true) }
	push(1234)
	push(1234)
	if got := calls.Load(); got != 1 {
		t.Fatalf("unchanged backend pushed %d times", got)
	}
	reject.Store(true)
	push(1235)
	push(1235)
	push(1235)
	if got := calls.Load(); got != 3 {
		t.Fatalf("failed backend push not retried exactly once: %d", got)
	}
	p = peer()
	push(1235)
	if calls.Load() != 4 {
		t.Fatal("replacement did not receive unchanged backend")
	}
}

func TestAdvertiserWakesOnEngineStateChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &Broker{regCache: relay.NewRegistrationCache()}
		worker, codec := newTestRPCWorkerPipe(t)
		b.setEngineMgr(worker)
		statusReads := make(chan struct{}, 4)
		go func() {
			for {
				m, err := codec.Read()
				if err != nil {
					return
				}
				if m.Method == "engine:status" {
					statusReads <- struct{}{}
					_ = codec.Respond(m.ID, map[string]bool{"running": false})
				}
			}
		}()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); b.runAutoAdvertiseLlamaCPP(ctx) }()
		defer func() { cancel(); <-done }()
		await := func() {
			t.Helper()
			select {
			case <-statusReads:
			case <-time.After(time.Second):
				t.Fatal("advertiser missed state change")
			}
		}
		await()
		b.forwardEngineNotification("engine:state-changed", json.RawMessage(`{"engine":"llamacpp"}`))
		await()
		time.Sleep(29 * time.Second)
		select {
		case <-statusReads:
			t.Fatal("idle reconciliation ran early")
		default:
		}
		time.Sleep(time.Second)
		await()
	})
}

func TestOllamaFacadeIsPendingBackend(t *testing.T) {
	b := &Broker{}
	b.managedOllamaFacade.Store(true)
	b.ollamaBackendPort.Store(managedOllamaFacadePort)
	if !b.ollamaFacadeIsPendingBackend() {
		t.Fatal("managed facade must block liveness probes while the backend still points at 11434")
	}
	b.ollamaBackendPort.Store(11435)
	if b.ollamaFacadeIsPendingBackend() {
		t.Fatal("liveness probes should resume after the backend moves off 11434")
	}
	b.managedOllamaBackend.Store(11436)
	if !b.ollamaFacadeIsPendingBackend() {
		t.Fatal("a pending 11435 to 11436 move must keep liveness probes gated")
	}
	b.managedOllamaBackend.Store(0)
	b.ollamaMoveInFlight.Store(true)
	if !b.ollamaFacadeIsPendingBackend() {
		t.Fatal("an in-flight backend move must keep liveness probes gated")
	}
	b.ollamaMoveInFlight.Store(false)

	b.managedOllamaFacade.Store(false)
	b.ollamaBackendPort.Store(managedOllamaFacadePort)
	b.setProxy(&proxyProcess{ready: true, port: managedOllamaFacadePort})
	if !b.ollamaFacadeIsPendingBackend() {
		t.Fatal("recovery must keep probes blocked until the proxy vacates 11434")
	}
}
