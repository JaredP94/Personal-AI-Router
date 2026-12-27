// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"nvpair-shared/httpcon"
	"nvpair-shared/noderec"
)

const (
	// defaultOllamaPort / defaultLMStudioPort are the engines' stock ports,
	// used ONLY as a fallback when engine-manager can't report the real one.
	// Never hardcode the advertise/health port: the product-default proxy takes
	// Ollama's :11434, so a fixed :11434 would advertise the proxy
	// as Ollama and make the proxy (and peers) self-forward into a loop. The
	// real port is resolved per poll via localEnginePort.
	defaultOllamaPort   = 11434
	defaultLMStudioPort = 1234
	defaultOMLXPort     = 1235
	defaultLlamaCPPPort = 8082

	// engineManagerHTTPPort is the fixed LAN port the broker tells
	// nvpair-engine-manager to serve its HTTP surface (/v1/models) on, and the port
	// it registers as the em service so peers' daemons can fetch this node's
	// model list. Fixed like node-info's :14318 (next free in the 143xx range);
	// the broker knows it, so no dynamic port handshake is needed.
	engineManagerHTTPPort = 14322

	// engineControlPort is the fixed LAN port the broker tells
	// nvpair-engine-manager to serve its cluster-scoped mTLS remote-control surface
	// (the ec service: remote install/pull/start/stop + engine status) on. Unlike
	// em (plain, model list) it's pin-based mTLS and only binds when this node is
	// clustered. Next free after em in the 143xx range.
	engineControlPort = 14323

	// Bound convergence for changes outside PAIR that have no notification.
	engineReconcileInterval = 30 * time.Second
)

// Wake the settings projection and the affected advertiser, or all loops on
// manager replacement. Loops read authoritative state; a pending wake covers
// any number of events. Never do RPCs on a worker notification goroutine.
func (b *Broker) wakeEngineRefresh(engine string) {
	b.engineRefreshWakes.Range(func(key, value any) bool {
		if engine == "" || key == engine || key == engine+"-migration" || key == "settings" || key == "managed-settings" {
			select {
			case value.(chan struct{}) <- struct{}{}:
			default:
			}
		}
		return true
	})
}

func (b *Broker) runEngineRefresh(ctx context.Context, key string, refresh func()) {
	wake := make(chan struct{}, 1)
	b.engineRefreshWakes.Store(key, wake)
	defer b.engineRefreshWakes.Delete(key)
	ticker := time.NewTicker(engineReconcileInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		refresh()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
		}
	}
}

func (b *Broker) runAutoAdvertise(ctx context.Context) {
	client := &http.Client{Timeout: 2 * time.Second}
	b.runEngineRefresh(ctx, "ollama", func() { b.reconcileAdvertise(client) })
}

// reconcileAdvertise checks local ollama and brings this node's ol registration
// into line with it. Post-secure-inference the advertised ol endpoint is the
// promoted PROXY port, never the engine port: peers dial the proxy over cluster
// mTLS and it forwards to the loopback engine. The engine's real (loopback) port
// is a private detail handed only to the local proxy via node/set-local-backend.
//
//   - engine healthy + proxy up -> register {ol, PROXY port} + set-local-backend{enginePort, healthy}
//   - otherwise                  -> unregister ol + clear the proxy's local backend
//
// The model list is not carried here — it lives on engine-manager's em
// /v1/models endpoint (registered separately), which peers fetch during
// enrichment.
func (b *Broker) reconcileAdvertise(client *http.Client) {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	if b.settingsAvailabilityBlockedLocked("ollama") {
		return
	}
	if r := b.engineSettings["ollama"]; r != nil && r.Snapshot.Phase == "applying" {
		return
	}
	// During the managed bind -> backend-move transition, engine:status would
	// probe :11434 and could mistake the proxy (or a remote response forwarded
	// through it) for an externally started Ollama. Do not query liveness until
	// the backend has moved or managed setup has safely fallen back.
	if b.ollamaFacadeIsPendingBackend() {
		b.unregisterService(noderec.ServiceOllama)
		b.setProxyLocalBackend(b.getProxy(), "ollama", 0, false)
		return
	}
	enginePort, probe := b.localEnginePort("ollama", defaultOllamaPort)
	proxyPort := b.proxyListenPort()
	// Advertise only when the engine is healthy AND the proxy is up AND the two
	// ports differ. Equal ports mean we can't tell the engine from the proxy
	// (or there is no separate engine), and setting the local backend to the
	// proxy's own port would make the ingress forward to itself.
	up := probe && proxyPort != 0 && enginePort != proxyPort && checkOllamaHealth(client, enginePort)
	if up {
		b.registerService(noderec.RegisterParams{Service: noderec.ServiceOllama, Port: proxyPort})
		b.setProxyLocalBackend(b.getProxy(), "ollama", enginePort, true)
	} else {
		b.unregisterService(noderec.ServiceOllama)
		b.setProxyLocalBackend(b.getProxy(), "ollama", enginePort, false)
	}
}

func (b *Broker) ollamaFacadeIsPendingBackend() bool {
	if b.managedOllamaBackend.Load() != 0 || b.ollamaMoveInFlight.Load() {
		return true
	}
	if b.ollamaBackendPort.Load() != managedOllamaFacadePort {
		return false
	}
	// Recovery flips managed mode off before it live-rebinds the proxy away
	// from :11434. Keep probes gated through that interval (and indefinitely if
	// the rebind fails) so the proxy can never be adopted as Ollama.
	return b.managedOllamaFacade.Load() || b.proxyListenPort() == managedOllamaFacadePort
}

func (b *Broker) runAutoAdvertiseLMStudio(ctx context.Context) {
	client := &http.Client{Timeout: 2 * time.Second}
	b.runEngineRefresh(ctx, "lmstudio", func() { b.reconcileAdvertiseLMStudio(client) })
}

// reconcileAdvertiseLMStudio brings this node's lm registration into line with
// the local LM Studio server, mirroring reconcileAdvertise: it advertises the
// promoted proxy port (never the engine) and hands the engine's loopback port to
// the LM Studio proxy via node/set-local-backend.
func (b *Broker) reconcileAdvertiseLMStudio(client *http.Client) {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	if b.settingsAvailabilityBlockedLocked("lmstudio") {
		return
	}
	if r := b.engineSettings["lmstudio"]; r != nil && r.Snapshot.Phase == "applying" {
		return
	}
	enginePort, probe := b.localEnginePort("lmstudio", defaultLMStudioPort)
	proxyPort := b.lmstudioProxyListenPort()
	if proxyPort != 0 && enginePort == proxyPort {
		// engine-manager may be temporarily unavailable after managed setup.
		// Prefer the last confirmed backend, but never hand the proxy its own
		// listener as a local destination.
		if cached := int(b.lmstudioBackendPort.Load()); cached > 0 && cached != proxyPort {
			enginePort = cached
		} else {
			enginePort = 0
			probe = false
		}
	}
	// enginePort may be a stock-port fallback: localEnginePort returns one when
	// engine-manager is unavailable, and it is indistinguishable from a real
	// status here. Use it to advertise this tick only; never write it to
	// lmstudioBackendPort. That cache's authoritative owners are the managed
	// facade setup and live engine:status. Promoting the fallback poisons the
	// cache while the proxy and engine restart together (as on the first invite),
	// which later makes the compatibility proxy on the facade port look like the
	// backend and wrongly disables managed mode.
	up := probe && proxyPort != 0 && enginePort != proxyPort && checkLMStudioHealth(client, enginePort)
	if up {
		b.registerService(noderec.RegisterParams{Service: noderec.ServiceLMStudio, Port: proxyPort})
		b.setProxyLocalBackend(b.getLMStudioProxy(), "lmstudio", enginePort, true)
	} else {
		b.unregisterService(noderec.ServiceLMStudio)
		b.setProxyLocalBackend(b.getLMStudioProxy(), "lmstudio", enginePort, false)
	}
}

// proxyLocalBackend is the node/set-local-backend payload: the loopback engine
// the proxy's cluster mTLS ingress forwards to, and the proxy's own self
// candidate on the local routing path.
type proxyLocalBackend struct {
	Engine  string `json:"engine"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Healthy bool   `json:"healthy"`
}

// Remember only an acknowledged write. Ambiguous failures retry even if the
// desired state changes back; a new process starts with no acknowledged state.
func (b *Broker) setProxyLocalBackend(p *proxyProcess, engine string, port int, healthy bool) {
	if p == nil {
		return
	}
	b.pushProxyLocalBackend(p, engine, port, healthy, p.backendSeq.Add(1))
}

// pushProxyLocalBackend drops a push that a later decision has overtaken.
func (b *Broker) pushProxyLocalBackend(p *proxyProcess, engine string, port int, healthy bool, seq uint64) {
	want := proxyLocalBackend{Engine: engine, Host: "127.0.0.1", Port: port, Healthy: healthy}
	p.backendMu.Lock()
	defer p.backendMu.Unlock()
	if seq < p.backendSent {
		return
	}
	p.backendSent = seq
	if p.appliedBackend != nil && *p.appliedBackend == want {
		return
	}
	_, rpcErr, err := p.Call(context.Background(), "node/set-local-backend", settingsJSON(want))
	if err != nil || rpcErr != nil {
		p.appliedBackend = nil
		slog.Warn("local backend push failed", "engine", engine, "err", err, "rpcError", rpcErr)
		return
	}
	p.appliedBackend = &want
}

// localEnginePort asks engine-manager for the port the named engine is actually
// serving on. The bool says whether there is a port worth probing. A valid
// running:false response is authoritative and returns false; only an unavailable
// manager/RPC retains the legacy stock-port fallback.
func (b *Broker) localEnginePort(engine string, fallback int) (int, bool) {
	em := b.getEngineMgr()
	if em == nil {
		return fallback, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	params, _ := json.Marshal(map[string]string{"engine": engine})
	result, rpcErr, err := em.Call(ctx, "engine:status", params)
	if err != nil || rpcErr != nil {
		return fallback, true
	}
	return runningEnginePort(result)
}

func runningEnginePort(result json.RawMessage) (int, bool) {
	var st struct {
		Running bool `json:"running"`
		Port    int  `json:"port"`
	}
	if json.Unmarshal(result, &st) != nil || !st.Running || st.Port <= 0 {
		return 0, false
	}
	return st.Port, true
}

// proxyListenPort returns the ollama-proxy's current listen port, or 0 if no
// proxy is supervised or it hasn't reported ready yet. Used to refuse
// advertising Ollama at the proxy's own port and creating a self-forward loop.
func (b *Broker) proxyListenPort() int {
	if p := b.getProxy(); p != nil {
		if ready, port := p.Status(); ready {
			return port
		}
	}
	return 0
}

// lmstudioProxyListenPort is the LM Studio sibling of proxyListenPort. It
// prevents the compatibility fallback from mistaking a proxy moved onto :1234
// for the actual engine.
func (b *Broker) lmstudioProxyListenPort() int {
	if p := b.getLMStudioProxy(); p != nil {
		if ready, port := p.Status(); ready {
			return port
		}
	}
	return 0
}

// checkOllamaHealth reports whether a local ollama server is answering on the
// given port. A plain GET of the root that returns 200 is ollama's liveness
// convention. The port is resolved per poll (see
// localEnginePort), not hardcoded, so the proxy is never mistaken for Ollama.
func checkOllamaHealth(client *http.Client, port int) bool {
	resp, err := client.Get(fmt.Sprintf("http://localhost:%d/", port))
	if err != nil {
		return false
	}
	httpcon.DrainAndClose(resp.Body)
	return resp.StatusCode == http.StatusOK
}

// checkLMStudioHealth reports whether a local LM Studio server is answering on
// the given port. LM Studio serves the OpenAI-compatible API, so a 200 from
// /v1/models is its liveness signal (the Ollama equivalent of GET /). The port
// is resolved per poll (see localEnginePort), not hardcoded, so the proxy is
// never mistaken for LM Studio.
func checkLMStudioHealth(client *http.Client, port int) bool {
	resp, err := client.Get(fmt.Sprintf("http://localhost:%d/v1/models", port))
	if err != nil {
		return false
	}
	httpcon.DrainAndClose(resp.Body)
	return resp.StatusCode == http.StatusOK
}

func (b *Broker) runAutoAdvertiseOMLX(ctx context.Context) {
	client := &http.Client{Timeout: 2 * time.Second}
	b.runEngineRefresh(ctx, "omlx", func() { b.reconcileAdvertiseOMLX(client) })
}

// reconcileAdvertiseOMLX brings this node's om registration into line with
// the local oMLX server: it advertises the promoted proxy port (never the engine)
// and hands the engine's loopback port to the oMLX proxy via node/set-local-backend.
func (b *Broker) reconcileAdvertiseOMLX(client *http.Client) {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	if b.settingsAvailabilityBlockedLocked("omlx") {
		return
	}
	if r := b.engineSettings["omlx"]; r != nil && r.Snapshot.Phase == "applying" {
		return
	}
	enginePort, probe := b.localEnginePort("omlx", defaultOMLXPort)
	proxyPort := b.omlxProxyListenPort()
	if proxyPort != 0 && enginePort == proxyPort {
		enginePort = 0
		probe = false
	}
	up := probe && proxyPort != 0 && enginePort != proxyPort && checkOMLXHealth(client, enginePort)
	if up {
		b.registerService(noderec.RegisterParams{Service: noderec.ServiceOMLX, Port: proxyPort})
		b.setProxyLocalBackend(b.getOMLXProxy(), "omlx", enginePort, true)
	} else {
		b.unregisterService(noderec.ServiceOMLX)
		b.setProxyLocalBackend(b.getOMLXProxy(), "omlx", enginePort, false)
	}
}

func (b *Broker) runAutoAdvertiseLlamaCPP(ctx context.Context) {
	client := &http.Client{Timeout: 2 * time.Second}
	b.runEngineRefresh(ctx, "llamacpp", func() { b.reconcileAdvertiseLlamaCPP(client) })
}

// reconcileAdvertiseLlamaCPP brings this node's om registration into line with
// the local llama.cpp server: it advertises the promoted proxy port (never the engine)
// and hands the engine's loopback port to the llama.cpp proxy via node/set-local-backend.
func (b *Broker) reconcileAdvertiseLlamaCPP(client *http.Client) {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	if b.settingsAvailabilityBlockedLocked("llamacpp") {
		return
	}
	if r := b.engineSettings["llamacpp"]; r != nil && r.Snapshot.Phase == "applying" {
		return
	}
	enginePort, probe := b.localEnginePort("llamacpp", defaultLlamaCPPPort)
	proxyPort := b.llamacppProxyListenPort()
	if proxyPort != 0 && enginePort == proxyPort {
		enginePort = 0
		probe = false
	}
	up := probe && proxyPort != 0 && enginePort != proxyPort && checkLMStudioHealth(client, enginePort)
	if up {
		b.registerService(noderec.RegisterParams{Service: noderec.ServiceLlamaCPP, Port: proxyPort})
		b.setProxyLocalBackend(b.getLlamaCPPProxy(), "llamacpp", enginePort, true)
	} else {
		b.unregisterService(noderec.ServiceLlamaCPP)
		b.setProxyLocalBackend(b.getLlamaCPPProxy(), "llamacpp", enginePort, false)
	}
}

// checkOMLXHealth reports whether a local oMLX server is answering on
// the given port (native unauthenticated /health endpoint or /v1/models).
func checkOMLXHealth(client *http.Client, port int) bool {
	resp, err := client.Get(fmt.Sprintf("http://localhost:%d/health", port))
	if err == nil {
		httpcon.DrainAndClose(resp.Body)
		if resp.StatusCode == http.StatusOK {
			return true
		}
	}
	resp, err = client.Get(fmt.Sprintf("http://localhost:%d/v1/models", port))
	if err != nil {
		return false
	}
	httpcon.DrainAndClose(resp.Body)
	return resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized
}

// ollamaMoveIsPending refuses settings changes. With managed mode off no move is
// coming, and a change is how the user gets the engine off the port.
func (b *Broker) ollamaMoveIsPending() bool {
	return b.managedOllamaFacade.Load() && b.ollamaFacadeIsPendingBackend()
}

const ollamaPendingRefusal = "Ollama port setup is still reconciling; retry"
