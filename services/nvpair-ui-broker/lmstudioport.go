// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
	serviceerrors "nvpair-shared/errors"
)

const (
	managedLMStudioFacadePort      = 1234
	managedLMStudioBackendStart    = 1235
	lmstudioPortOwnershipBlockedID = "lmstudio-proxy:port-ownership-blocked"
)

// planManagedLMStudioPorts keeps the ownership policy deterministic. LM Studio
// is the one engine that engine-manager may move while running: its identified
// command-mode runtime has an official stop command. Process-mode and unknown
// owners are still refused by engine:set-port.
func planManagedLMStudioPorts(enabled bool, st ollamaPortStatus, available func(int) bool) managedPortPlan {
	if !enabled {
		return managedPortPlan{}
	}
	if st.Port > 0 && st.Port != managedLMStudioFacadePort {
		if !available(managedLMStudioFacadePort) {
			return managedPortPlan{Blocked: "the compatibility port is already in use"}
		}
		if !st.Running && !available(st.Port) {
			backend := nextAvailablePort(managedLMStudioBackendStart, available)
			if backend == 0 {
				return managedPortPlan{Blocked: "no free backend port is available"}
			}
			return managedPortPlan{Enabled: true, BackendPort: backend}
		}
		return managedPortPlan{Enabled: true}
	}
	backend := nextAvailablePort(managedLMStudioBackendStart, available)
	if backend == 0 {
		return managedPortPlan{Blocked: "no free backend port is available"}
	}
	return managedPortPlan{Enabled: true, BackendPort: backend}
}

func (b *Broker) markLMStudioPortReady() {
	if b.lmstudioPortReady != nil {
		b.lmstudioPortReadyOnce.Do(func() {
			close(b.lmstudioPortReady)
			b.wakeEngineRefresh("lmstudio")
		})
	}
}

func (b *Broker) waitForManagedPortOwnership(ctx context.Context) bool {
	for _, ready := range []<-chan struct{}{b.ollamaPortReady, b.lmstudioPortReady} {
		select {
		case <-ctx.Done():
			return false
		case <-ready:
		}
	}
	return true
}

func (b *Broker) managedPortOwnershipReady() bool {
	for _, ready := range []<-chan struct{}{b.ollamaPortReady, b.lmstudioPortReady} {
		select {
		case <-ready:
		default:
			return false
		}
	}
	return true
}

func (b *Broker) lmstudioPortOwnershipPending() bool {
	if b.lmstudioPortReady == nil {
		return false
	}
	select {
	case <-b.lmstudioPortReady:
		return false
	default:
		return true
	}
}

func needsLMStudioPortGate(method string, params json.RawMessage) bool {
	if method == "engine:get-installed" {
		return true
	}
	if method != "engine:status" && method != "engine:start" && method != "engine:restart" {
		return false
	}
	var request struct {
		Engine string `json:"engine"`
	}
	return json.Unmarshal(params, &request) == nil && request.Engine == "lmstudio"
}

func lmstudioSetPortRequest(method string, params json.RawMessage) (int, bool) {
	if method != "engine:set-port" {
		return 0, false
	}
	var request struct {
		Engine string `json:"engine"`
		Port   int    `json:"port"`
	}
	if json.Unmarshal(params, &request) != nil || request.Engine != "lmstudio" || request.Port <= 0 {
		return 0, false
	}
	return request.Port, true
}

func (b *Broker) reportLMStudioPortOwnershipBlocked(reason string) {
	b.forwardErrorsReport(serviceerrors.ServiceError{
		ID:        lmstudioPortOwnershipBlockedID,
		Message:   fmt.Sprintf("NVPAIR could not safely reserve LM Studio port %d: %s. No unknown process was stopped.", managedLMStudioFacadePort, reason),
		Timestamp: nowMillis(),
		NodeID:    b.nodeID,
		Severity:  "warning",
		Action:    "none",
	})
}

func (b *Broker) setLMStudioProxyFallback(excludedPorts ...int) int {
	if backend := int(b.lmstudioBackendPort.Load()); backend > 0 {
		excludedPorts = append(excludedPorts, backend)
	} else {
		// With no authoritative backend yet, neither LM Studio's compatibility
		// port nor engine-manager's bundled backend default is safe evidence of a
		// free proxy port.
		excludedPorts = append(excludedPorts, managedLMStudioFacadePort, managedLMStudioBackendStart)
	}
	fallback := b.nextProxyFallbackPort("lmstudio", managedLMStudioBackendStart, excludedPorts, tcpPortAvailable)
	b.lmstudioProxyStartupPort.Store(int32(fallback))
	return fallback
}

func (b *Broker) rebindLMStudioProxy(p *proxyProcess, port int) bool {
	if p == nil || port == 0 {
		return false
	}
	body, _ := json.Marshal(map[string]int{"port": port})
	result, rpcErr, err := writeProxyPort(context.Background(), p, body)
	if err != nil || rpcErr != nil {
		slog.Warn("failed to rebind LM Studio proxy", "port", port, "err", err, "rpcErr", rpcErr)
		return false
	}
	var ready proxyReadyParams
	return json.Unmarshal(result, &ready) == nil && ready.Port == port
}

// blockManagedLMStudioFacade records an explicit fallback and optionally
// rebinds a live proxy. It does not open the ownership gate: only a confirmed
// bound proxy generation or an exhausted supervisor may do that.
func (b *Broker) blockManagedLMStudioFacade(reason string, p *proxyProcess, excludedPorts ...int) (int, bool) {
	b.managedLMStudioFacade.Store(false)
	fallback := b.setLMStudioProxyFallback(excludedPorts...)
	b.reportLMStudioPortOwnershipBlocked(reason)
	return fallback, b.rebindLMStudioProxy(p, fallback)
}

func (b *Broker) cacheLMStudioPortStatus() (ollamaPortStatus, bool) {
	em := b.getEngineMgr()
	if em == nil {
		return ollamaPortStatus{}, false
	}
	st, ok := b.enginePortStatusWithRetry(em, "lmstudio", 0)
	if !ok {
		return st, false
	}
	b.lmstudioBackendPort.Store(int32(st.Port))
	return st, true
}

func (b *Broker) configureUnmanagedLMStudioFacade() {
	b.managedLMStudioFacade.Store(false)
	b.lmstudioProxyStartupPort.Store(0)
	b.forwardErrorsClear(lmstudioPortOwnershipBlockedID)
}

// prepareManagedLMStudioFacade runs after engine-manager starts and before the
// LM Studio proxy is spawned. Unlike Ollama, the backend move happens first:
// engine-manager is the authority that may safely stop/restart an identified
// command-mode LM Studio engine. Only after :1234 is verified free does the
// broker force the proxy onto the compatibility port.
func (b *Broker) prepareManagedLMStudioFacade() {
	b.prepareManagedLMStudioFacadeWithPortCheck(tcpPortAvailable)
}

func (b *Broker) prepareManagedLMStudioFacadeWithPortCheck(portAvailable func(int) bool) {
	if b.skipPlannerForManagedJournal("lmstudio") {
		return
	}
	finish := b.beginPortOperation("lmstudio")
	defer finish()
	b.prepareManagedLMStudioFacadeInOperation(portAvailable)
}

func (b *Broker) prepareManagedLMStudioFacadeInOperation(portAvailable func(int) bool) {
	const engine = "lmstudio"
	parent, err := b.engineSettingsJournalDir()
	var fresh map[string]*engineSettingsRecord
	if err == nil {
		fresh, err = readSettingsJournal(parent)
	}
	if err != nil {
		// Keep the component stores; ordinary recovery reports the read error.
		b.markLMStudioPortReady()
		return
	}
	baseline := fresh[engine]
	switch {
	case baseline != nil && baseline.Explicit:
		config := baseline.Snapshot.Settings
		b.setExplicitSettings(engine, true)
		b.disableManagedSettingsFacade(engine)
		b.settingsStartupPort(engine, config.ProxyPort)
		b.lmstudioBackendPort.Store(int32(config.ServerPort))
		b.markLMStudioPortReady()
		return
	case baseline != nil && baseline.Managed != nil:
		b.blockLMStudioForManagedJournal(baseline.Managed.From, baseline.Managed.To)
		return
	case baseline != nil && !mirrorsConfiguration(baseline):
		b.cacheLMStudioPortStatus()
		b.blockManagedLMStudioFacade(settingsRecoveryError, nil, baseline.Snapshot.Settings.ServerPort, baseline.Previous.ServerPort)
		return
	}
	// Ollama's facade is prepared first, so an inherited OLLAMA_HOST alias is
	// already reserved here and must stay out of LM Studio's backend search.
	portAvailable = b.availableOffOllamaHostAlias(portAvailable)
	policyWorker := b.getSettings()
	if policyWorker == nil {
		b.cacheLMStudioPortStatus()
		_, _ = b.blockManagedLMStudioFacade("managed-port policy is unavailable", nil)
		return
	}
	result, rpcErr, err := policyWorker.Call(context.Background(), "settings/get-force-ports", nil)
	if err != nil || rpcErr != nil {
		slog.Warn("failed to read managed LM Studio port setting", "err", err, "rpcErr", rpcErr)
		b.cacheLMStudioPortStatus()
		_, _ = b.blockManagedLMStudioFacade("managed-port policy could not be verified", nil)
		return
	}
	var policy struct {
		Value bool `json:"value"`
	}
	if json.Unmarshal(result, &policy) != nil {
		b.cacheLMStudioPortStatus()
		_, _ = b.blockManagedLMStudioFacade("managed-port policy could not be decoded", nil)
		return
	}

	em := b.getEngineMgr()
	if em == nil {
		if !policy.Value {
			b.configureUnmanagedLMStudioFacade()
			return
		}
		_, _ = b.blockManagedLMStudioFacade("engine manager is unavailable", nil)
		return
	}

	st, ok := b.enginePortStatusWithRetry(em, "lmstudio", managedLMStudioFacadePort)
	if !ok {
		if !policy.Value {
			b.configureUnmanagedLMStudioFacade()
			return
		}
		_, _ = b.blockManagedLMStudioFacade("LM Studio status could not be verified", nil)
		return
	}
	if st.Port > 0 {
		b.lmstudioBackendPort.Store(int32(st.Port))
	}
	if !policy.Value {
		b.configureUnmanagedLMStudioFacade()
		return
	}

	plan := planManagedLMStudioPorts(true, st, portAvailable)
	if plan.Blocked != "" {
		_, _ = b.blockManagedLMStudioFacade(plan.Blocked, nil, st.Port)
		return
	}
	excluded := []int{st.Port}
	if plan.BackendPort != 0 {
		const moveFailed = "the LM Studio backend could not be moved"
		ctx, cancel := context.WithTimeout(context.Background(), rpcWorkerCallTimeout)
		raw, rpcErr, err := em.Call(ctx, "engine:saved-port", settingsJSON(map[string]string{"engine": engine}))
		cancel()
		var saved struct{ Port int }
		if err != nil || rpcErr != nil || json.Unmarshal(raw, &saved) != nil || !validManagedPort(saved.Port) {
			b.blockManagedLMStudioFacade(moveFailed, nil, st.Port, plan.BackendPort)
			return
		}

		ports := []int{st.Port, saved.Port, plan.BackendPort}
		if baseline != nil && baseline.Snapshot.Settings.ServerPort != saved.Port {
			updated, err := b.syncLMStudioMoveBaseline(parent, baseline, saved.Port)
			if err != nil {
				fresh, readErr := readSettingsJournal(parent)
				record := fresh[engine]
				if !errors.Is(err, enginecoord.ErrUncertain) || readErr != nil || !mirrorsConfiguration(record) ||
					record.Snapshot.Settings.ServerPort != saved.Port || record.Snapshot.Revision != baseline.Snapshot.Revision+1 {
					b.finishRefusedLMStudioMove(record, readErr, moveFailed, ports...)
					return
				}
				updated = record
			}
			baseline = updated
		}
		move := settings.ManagedPortMove{Engine: engine, Port: plan.BackendPort, ExpectedSourcePort: saved.Port}
		if st.Running {
			move.ExpectedListenerPort = st.Port
		}
		out := b.journaledManagedMove(context.Background(), em, baseline, move)
		switch out.disposition {
		case managedJournalSettled:
			if out.savedPort > 0 {
				b.lmstudioBackendPort.Store(int32(out.savedPort))
				b.wakeEngineRefresh("settings")
			}
			if out.savedPort != plan.BackendPort || out.failure != "" {
				reason := moveFailed
				if out.failure == settings.ManagedPortRestartFailed {
					reason = "the LM Studio backend could not be restarted"
				} else {
					b.cacheLMStudioPortStatus()
				}
				b.blockManagedLMStudioFacade(reason, nil, append(ports, out.savedPort)...)
				return
			}
		case managedJournalNoop:
			if out.savedPort != plan.BackendPort {
				b.cacheLMStudioPortStatus()
				b.blockManagedLMStudioFacade(moveFailed, nil, append(ports, out.savedPort)...)
				return
			}
			b.lmstudioBackendPort.Store(int32(out.savedPort))
		case managedJournalRefused:
			fresh, err := readSettingsJournal(parent)
			b.finishRefusedLMStudioMove(fresh[engine], err, moveFailed, ports...)
			return
		case managedJournalUnresolved:
			b.blockLMStudioForManagedJournal(ports...)
			return
		}
		excluded = append(excluded, saved.Port, out.savedPort)
	}
	if !portAvailable(managedLMStudioFacadePort) {
		b.blockManagedLMStudioFacade("the compatibility port is already in use", nil, excluded...)
		return
	}

	b.managedLMStudioFacade.Store(plan.Enabled)
	b.lmstudioProxyStartupPort.Store(managedLMStudioFacadePort)
	b.forwardErrorsClear(lmstudioPortOwnershipBlockedID)
}

// Sync only the captured mirror, not an intervening edit or managed begin.
func (b *Broker) syncLMStudioMoveBaseline(parent string, baseline *engineSettingsRecord, savedPort int) (*engineSettingsRecord, error) {
	const engine = "lmstudio"
	return b.callSettingsJournal("migrate-saved-port", engine, func() (*engineSettingsRecord, error) {
		return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
			if !sameDurableRecord(baseline, record) {
				return nil, errSettingsConflict
			}
			record.Snapshot.Settings.ServerPort = savedPort
			record.Snapshot.Revision++
			record.Snapshot.AppliedRevision = record.Snapshot.Revision
			return record, nil
		})
	})
}

func (b *Broker) finishRefusedLMStudioMove(record *engineSettingsRecord, err error, reason string, excluded ...int) {
	const engine = "lmstudio"
	switch {
	case err != nil || record != nil && record.Explicit:
		b.prepareExplicitEngineSettings(engine)
		b.markLMStudioPortReady()
	case record != nil && record.Managed != nil:
		b.blockLMStudioForManagedJournal(append(excluded, record.Managed.From, record.Managed.To)...)
	default:
		b.cacheLMStudioPortStatus()
		b.blockManagedLMStudioFacade(reason, nil, excluded...)
	}
}

func (b *Broker) blockLMStudioForManagedJournal(excluded ...int) {
	b.engineConfigMu.Lock()
	b.blockManagedJournalLocked("lmstudio")
	b.engineConfigMu.Unlock()
	b.lmstudioBackendPort.Store(0)
	b.blockManagedLMStudioFacade(portSetupInProgress, nil, excluded...)
	b.markLMStudioPortReady()
	b.wakeEngineRefresh("lmstudio")
}

func (b *Broker) lmstudioProxyGenerationIsCurrent(generation uint64, p *proxyProcess) bool {
	return b.lmstudioProxyGeneration.Load() == generation &&
		b.lmstudioProxyPublishedGeneration.Load() == generation &&
		b.getLMStudioProxy() == p
}

// invalidateLMStudioProxyForRestartLocked invalidates the current logical
// generation and broker-visible handle. Caller holds lmstudioReadyMu.
func (b *Broker) invalidateLMStudioProxyForRestartLocked(generation uint64) bool {
	if b.lmstudioProxyGeneration.Load() != generation {
		return false
	}
	b.lmstudioProxyGeneration.Add(1)
	b.lmstudioProxyPublishedGeneration.Store(0)
	b.setLMStudioProxy(nil)
	return true
}

func (b *Broker) restartLMStudioProxyOrFinish(generation uint64) {
	// Caller holds lmstudioReadyMu. Invalidate before the restart request
	// becomes observable so a ready notification already queued by the failed
	// process cannot complete the gate.
	if !b.invalidateLMStudioProxyForRestartLocked(generation) {
		return
	}
	if b.lmstudioProxySup != nil {
		b.lmstudioProxySup.Restart()
		return
	}
	b.finishLMStudioProxyTerminal()
}

func (b *Broker) reconcileLMStudioProxyAfterEngineManagerReady() {
	if !b.lmstudioPortOwnershipPending() {
		return
	}
	p := b.getLMStudioProxy()
	if p == nil {
		return
	}
	ready, port := p.Status()
	generation := b.lmstudioProxyPublishedGeneration.Load()
	if !ready || port <= 0 || generation != b.lmstudioProxyGeneration.Load() {
		return
	}
	go b.reconcileLMStudioProxyPortOnReadyForGeneration(generation, port)
}

// reconcileLMStudioProxyPortOnReady runs off the proxy reader goroutine because
// both set-port and node/set-local-backend round-trip through that reader.
func (b *Broker) reconcileLMStudioProxyPortOnReady(boundPort int) {
	b.reconcileLMStudioProxyPortOnReadyForGeneration(b.lmstudioProxyGeneration.Load(), boundPort)
}

func (b *Broker) reconcileLMStudioProxyPortOnReadyForGeneration(generation uint64, boundPort int) {
	defer b.wakeEngineRefresh("lmstudio")
	finish := b.beginPortOperation("lmstudio")
	defer finish()
	if b.liveManagedMove("lmstudio") {
		return
	}
	_, explicit, loadErr := b.explicitEngineSettings("lmstudio")
	if b.liveManagedMove("lmstudio") {
		return
	}
	if loadErr != nil || explicit || b.lmstudioExplicitSettings.Load() {
		if b.lmstudioProxyGeneration.Load() == generation {
			b.markLMStudioPortReady()
		}
		return
	}
	if b.lmstudioProxyGeneration.Load() != generation {
		return
	}
	// Serialize the ownership transition, including fallback rebind. A set-port
	// emits another ready before its response, so without this guard that second
	// callback could release the gate while the first callback was still moving
	// the proxy. No caller holds another broker lock when entering this method.
	b.lmstudioReadyMu.Lock()
	defer b.lmstudioReadyMu.Unlock()

	p := b.getLMStudioProxy()
	if p == nil || !b.lmstudioProxyGenerationIsCurrent(generation, p) {
		return
	}
	if b.managedLMStudioFacade.Load() && boundPort != managedLMStudioFacadePort {
		if b.rebindLMStudioProxy(p, managedLMStudioFacadePort) {
			boundPort = managedLMStudioFacadePort
		} else {
			fallback, rebound := b.blockManagedLMStudioFacade("the proxy could not bind the compatibility port", p, boundPort)
			if !rebound {
				b.restartLMStudioProxyOrFinish(generation)
				return
			}
			boundPort = fallback
		}
	}

	backend := int(b.lmstudioBackendPort.Load())
	if backend == 0 {
		// Fail closed on the bundled backend default before asking
		// engine-manager for status. Its identity probe is also rejected by the
		// facade, but moving first avoids even transiently probing this proxy.
		if boundPort == managedLMStudioBackendStart {
			fallback := b.setLMStudioProxyFallback(boundPort)
			if !b.rebindLMStudioProxy(p, fallback) {
				b.restartLMStudioProxyOrFinish(generation)
				return
			}
			boundPort = fallback
		}
		backend = defaultLMStudioPort
	}
	avoidBackendCollision := func() bool {
		if backend != boundPort {
			return true
		}
		var fallback int
		var rebound bool
		if b.managedLMStudioFacade.Load() {
			fallback, rebound = b.blockManagedLMStudioFacade("the proxy bound the configured LM Studio backend port", p, boundPort)
		} else {
			fallback = b.setLMStudioProxyFallback(boundPort)
			rebound = b.rebindLMStudioProxy(p, fallback)
		}
		if !rebound {
			b.restartLMStudioProxyOrFinish(generation)
			return false
		}
		boundPort = fallback
		return true
	}
	// Never probe engine-manager while the proxy is sitting on the configured
	// backend: that probe could adopt the proxy as LM Studio. Move the proxy
	// first, then refresh authoritative engine state.
	if !avoidBackendCollision() {
		return
	}

	st, current := b.cacheLMStudioPortStatus()
	if !b.lmstudioProxyGenerationIsCurrent(generation, p) {
		return
	}
	cached := int(b.lmstudioBackendPort.Load())
	if cached <= 0 {
		// A bound proxy plus an unknown configured backend is not a terminal
		// ownership result. Keep restoration gated until engine-manager (or a
		// replacement manager) supplies the authoritative port.
		slog.Warn("LM Studio backend port remains unknown; keeping ownership gate closed")
		return
	}
	backend = cached
	if !avoidBackendCollision() {
		return
	}
	healthy := current && st.Running && st.Port == backend
	if !b.lmstudioProxyGenerationIsCurrent(generation, p) {
		return
	}
	b.engineConfigMu.Lock()
	if b.engineSettingsBlockedLocked("lmstudio") {
		backend, healthy = 0, false
	}
	seq := p.backendSeq.Add(1)
	b.engineConfigMu.Unlock()
	b.beforeBackendPush(healthy)
	b.pushProxyLocalBackend(p, "lmstudio", backend, healthy, seq)
	if !b.lmstudioProxyGenerationIsCurrent(generation, p) {
		return
	}
	b.markLMStudioPortReady()
	b.repushPriority("lmstudio")
}
