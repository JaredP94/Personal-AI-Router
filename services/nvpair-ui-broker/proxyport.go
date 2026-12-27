// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
	serviceerrors "nvpair-shared/errors"
	"nvpair-shared/listen"
)

// proxyport.go owns the broker's proxy/engine port ordering. With managed
// ownership enabled it reserves :11434, then moves a stopped backend when its
// configured port is the facade or is occupied. A running or unknown owner is never killed.
// With managed ownership disabled the legacy engine-wins bump remains.

// proxyPortBumpedID is the sticky warning id surfaced when the broker moves
// the proxy off a port a running engine holds. Sticky (no timestamp suffix)
// so repeated bumps upsert one entry; cleared when the user later picks a
// proxy port that doesn't collide.
const (
	proxyPortBumpedID         = "ollama-proxy:port-bumped"
	portOwnershipBlockedID    = "ollama-proxy:port-ownership-blocked"
	managedOllamaFacadePort   = 11434
	managedOllamaBackendStart = 11435
)

type ollamaPortStatus struct {
	Running bool `json:"running"`
	Port    int  `json:"port"`
}

type managedPortPlan struct {
	Enabled     bool
	BackendPort int
	Blocked     string
}

// planManagedOllamaPorts is the policy core kept separate from RPC so every
// safety branch is deterministic in tests. It never plans a move for a
// running engine; a stopped backend whose configured port is occupied advances
// to the next available managed backend port.
func planManagedOllamaPorts(enabled bool, st ollamaPortStatus, available func(int) bool) managedPortPlan {
	if !enabled {
		return managedPortPlan{}
	}
	if st.Running && (st.Port == managedOllamaFacadePort || st.Port == 0) {
		return managedPortPlan{Blocked: "Ollama is already running on the compatibility port"}
	}
	if !available(managedOllamaFacadePort) {
		return managedPortPlan{Blocked: "the compatibility port is already in use"}
	}
	if st.Port > 0 && st.Port != managedOllamaFacadePort {
		if !st.Running && !available(st.Port) {
			backend := nextAvailablePort(managedOllamaBackendStart, available)
			if backend == 0 {
				return managedPortPlan{Blocked: "no free backend port is available"}
			}
			return managedPortPlan{Enabled: true, BackendPort: backend}
		}
		return managedPortPlan{Enabled: true}
	}
	backend := nextAvailablePort(managedOllamaBackendStart, available)
	if backend == 0 {
		return managedPortPlan{Blocked: "no free backend port is available"}
	}
	return managedPortPlan{Enabled: true, BackendPort: backend}
}

func nextAvailablePort(start int, available func(int) bool) int {
	for port := start; port <= 65535; port++ {
		if available(port) {
			return port
		}
	}
	return 0
}

func nextAvailablePortExcluding(start int, excludedPorts []int, available func(int) bool) int {
	excluded := map[int]bool{}
	for _, port := range excludedPorts {
		excluded[port] = true
	}
	return nextAvailablePort(start, func(port int) bool {
		return !excluded[port] && available(port)
	})
}

// tcpPortAvailable uses the same wildcard and loopback reservation as the proxies. The
// listener is only a preflight; the proxy's bind remains authoritative and a
// process winning the race is handled as a normal, non-destructive failure.
func tcpPortAvailable(port int) bool {
	ln, err := listen.TCP(fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func (b *Broker) reportPortOwnershipBlocked(reason string) {
	b.forwardErrorsReport(serviceerrors.ServiceError{
		ID:        portOwnershipBlockedID,
		Message:   fmt.Sprintf("NVPAIR could not safely reserve port %d: %s. No running or unknown process was stopped.", managedOllamaFacadePort, reason),
		Timestamp: nowMillis(),
		NodeID:    b.nodeID,
		Severity:  "warning",
		Action:    "none",
	})
}

// blockManagedOllamaFacade disables the managed attempt and chooses an
// explicit free fallback for the proxy. Explicit startup matters here: a
// persisted :11434 must not make a blocked proxy crash-loop behind an existing
// owner. It returns the fallback so a live proxy can rebind there too.
func (b *Broker) blockManagedOllamaFacade(reason string, excludedPorts ...int) int {
	fallback := b.blockManagedOllamaFacadePending(reason, excludedPorts...)
	b.markOllamaPortReady()
	return fallback
}

// The live move owner releases the gate only after the move has joined or
// the manager has exited. Other startup failures can open the gate directly.
func (b *Broker) blockManagedOllamaFacadePending(reason string, excludedPorts ...int) int {
	if backend := int(b.ollamaBackendPort.Load()); backend > 0 {
		excludedPorts = append(excludedPorts, backend)
	}
	fallback := b.setOllamaProxyFallback(excludedPorts...)
	b.recordBlockedOllamaFacade(reason)
	return fallback
}

// Commit only after an unlocked selection's settings revalidation succeeds.
func (b *Broker) recordBlockedOllamaFacade(reason string) {
	b.managedOllamaFacade.Store(false)
	b.managedOllamaBackend.Store(0)
	b.reportPortOwnershipBlocked(reason)
}

func (b *Broker) markOllamaPortReady() {
	if b.ollamaPortReady != nil {
		b.ollamaPortReadyOnce.Do(func() {
			close(b.ollamaPortReady)
			b.wakeEngineRefresh("ollama")
		})
	}
}

func (b *Broker) setOllamaProxyFallback(excludedPorts ...int) int {
	fallback := b.nextProxyFallbackPort("ollama", managedOllamaBackendStart, excludedPorts, tcpPortAvailable)
	b.ollamaProxyStartupPort.Store(int32(fallback))
	return fallback
}

// prepareManagedOllamaFacade runs before the proxy is spawned. It only builds
// a plan; the stopped backend is not persisted onto its new port until a proxy
// ready event proves :11434 has actually been reserved. Adopted/external
// engines are never moved because this slice has no process-takeover authority.
func (b *Broker) prepareManagedOllamaFacade() {
	b.prepareManagedOllamaFacadeWithPortCheck(tcpPortAvailable)
}

func (b *Broker) prepareManagedOllamaFacadeWithPortCheck(portAvailable func(int) bool) {
	if b.skipPlannerForManagedJournal("ollama") {
		return
	}
	finish := b.beginPortOperation("ollama")
	defer finish()
	b.prepareManagedOllamaFacadeInOperation(portAvailable)
}

func (b *Broker) prepareManagedOllamaFacadeInOperation(portAvailable func(int) bool) {
	parent, err := b.engineSettingsJournalDir()
	var fresh map[string]*engineSettingsRecord
	if err == nil {
		fresh, err = readSettingsJournal(parent)
	}
	baseline := fresh["ollama"]
	if err != nil {
		b.prepareExplicitEngineSettingsFrom("ollama", settings.Config{}, false, err)
		b.markOllamaPortReady()
		return
	}
	if baseline != nil {
		switch {
		case baseline.Explicit:
			b.prepareExplicitEngineSettingsFrom("ollama", baseline.Snapshot.Settings, true, nil)
			b.markOllamaPortReady()
			return
		case baseline.Managed != nil:
			b.blockOllamaManagedJournal()
			b.blockManagedOllamaFacade(portSetupInProgress, baseline.Managed.From, baseline.Managed.To)
			b.wakeEngineRefresh("ollama")
			return
		case !mirrorsConfiguration(baseline):
			b.cacheOllamaPortStatus()
			b.blockManagedOllamaFacade(settingsRecoveryError, baseline.Snapshot.Settings.ServerPort, baseline.Previous.ServerPort)
			return
		}
	}
	b.setOllamaHostAlias(ollamaHostAlias{})
	// Resolve the worker inside the deferred method: engine-manager can respawn
	// while the blocking settings/status calls below are preparing the alias.
	defer b.syncCurrentEngineOllamaHostAliasReservation()

	settings := b.getSettings()
	if settings == nil {
		b.cacheOllamaPortStatus()
		b.blockManagedOllamaFacade("managed-port policy is unavailable")
		return
	}
	result, rpcErr, err := settings.Call(context.Background(), "settings/get-force-ports", nil)
	if err != nil || rpcErr != nil {
		slog.Warn("failed to read managed-port setting", "err", err, "rpcErr", rpcErr)
		b.cacheOllamaPortStatus()
		b.blockManagedOllamaFacade("managed-port policy could not be verified")
		return
	}
	var policy struct {
		Value bool `json:"value"`
	}
	if err := json.Unmarshal(result, &policy); err != nil {
		b.cacheOllamaPortStatus()
		b.blockManagedOllamaFacade("managed-port policy could not be decoded")
		return
	}

	em := b.getEngineMgr()
	if em == nil {
		if !policy.Value {
			b.setOllamaProxyFallback()
			b.forwardErrorsClear(portOwnershipBlockedID)
			b.markOllamaPortReady()
			return
		}
		b.blockManagedOllamaFacade("engine manager is unavailable")
		return
	}
	params, _ := json.Marshal(map[string]string{"engine": "ollama"})
	result, rpcErr, err = em.Call(context.Background(), "engine:status", params)
	if err != nil || rpcErr != nil {
		if !policy.Value {
			b.setOllamaProxyFallback()
			b.forwardErrorsClear(portOwnershipBlockedID)
			b.markOllamaPortReady()
			return
		}
		b.blockManagedOllamaFacade("Ollama status could not be verified")
		return
	}
	var st ollamaPortStatus
	if err := json.Unmarshal(result, &st); err != nil {
		if !policy.Value {
			b.setOllamaProxyFallback()
			b.forwardErrorsClear(portOwnershipBlockedID)
			b.markOllamaPortReady()
			return
		}
		b.blockManagedOllamaFacade("Ollama status could not be decoded")
		return
	}
	b.ollamaBackendPort.Store(int32(st.Port))
	b.prepareOllamaHostAlias(policy.Value, st.Port)
	if !policy.Value {
		// Opting out after a managed run commonly leaves stopped Ollama on
		// :11435. Start the proxy explicitly elsewhere so it cannot squat that
		// configured backend port before Ollama starts.
		b.managedOllamaFacade.Store(false)
		b.managedOllamaBackend.Store(0)
		b.setOllamaProxyFallback(st.Port)
		b.forwardErrorsClear(portOwnershipBlockedID)
		b.markOllamaPortReady()
		return
	}
	plan := planManagedOllamaPorts(true, st, b.availableOffOllamaHostAlias(portAvailable))
	if plan.Blocked != "" {
		b.blockManagedOllamaFacade(plan.Blocked, st.Port)
		return
	}
	b.managedOllamaFacade.Store(plan.Enabled)
	b.managedOllamaBackend.Store(int32(plan.BackendPort))
	b.ollamaProxyStartupPort.Store(managedOllamaFacadePort)
	if plan.BackendPort == 0 {
		slog.Info("preserving custom Ollama backend port", "port", st.Port)
		b.markOllamaPortReady()
	}
	b.forwardErrorsClear(portOwnershipBlockedID)
}

// cacheOllamaPortStatus best-effort remembers the configured backend port for
// fallback exclusion when the settings policy itself cannot be read.
func (b *Broker) cacheOllamaPortStatus() {
	em := b.getEngineMgr()
	if em == nil {
		return
	}
	params, _ := json.Marshal(map[string]string{"engine": "ollama"})
	result, rpcErr, err := em.Call(context.Background(), "engine:status", params)
	if err != nil || rpcErr != nil {
		return
	}
	var st ollamaPortStatus
	if json.Unmarshal(result, &st) == nil && st.Port > 0 {
		b.ollamaBackendPort.Store(int32(st.Port))
	}
}

func enginePortAssignmentRequest(method string, params json.RawMessage) (string, int, bool) {
	var request struct {
		Engine string `json:"engine"`
		Port   int    `json:"port"`
		Start  bool   `json:"start"`
	}
	if json.Unmarshal(params, &request) != nil || request.Engine == "" || request.Port <= 0 {
		return "", 0, false
	}
	switch method {
	case "engine:set-port", "engine:start":
		return request.Engine, request.Port, true
	case "engine:install":
		return request.Engine, request.Port, request.Start
	default:
		return "", 0, false
	}
}

func (b *Broker) rejectOllamaHostAliasPort(msg *Message, port int, owner string) bool {
	aliasPort := b.currentOllamaHostAlias().Port
	if aliasPort <= 0 || port != aliasPort {
		return false
	}
	if err := b.codec.RespondError(msg.ID, -32000, fmt.Sprintf(
		"port %d is configured as the inherited OLLAMA_HOST proxy alias; change or unset OLLAMA_HOST and restart NVPAIR before assigning that port to %s",
		port, owner)); err != nil {
		log.Printf("failed to reject port assignment conflicting with OLLAMA_HOST alias: %v", err)
	}
	return true
}

// needsOllamaPortGate reports the client requests that can probe and adopt the
// configured Ollama port. While :11434 is changing from backend to facade,
// those probes must wait or they can mistake the proxy for a local engine.
func needsOllamaPortGate(method string, params json.RawMessage) bool {
	if method == "engine:get-installed" {
		return true
	}
	if method != "engine:status" && method != "engine:install" && method != "engine:start" && method != "engine:restart" {
		return false
	}
	var request struct {
		Engine string `json:"engine"`
	}
	return json.Unmarshal(params, &request) == nil && request.Engine == "ollama"
}

// reconcileProxyPortOnReady runs after the proxy announces a bound port
// (notably its restored port on startup). If a running engine now holds that
// port, it steers the proxy to a free one — engines take precedence — and
// surfaces the move. It must run on its own goroutine (never the proxy reader
// goroutine that calls forwardProxyNotification), so the p.Call round-trip
// can't deadlock the very reader that would deliver its response.
func (b *Broker) reconcileProxyPortOnReady(boundPort int) {
	finish := b.beginPortOperation("ollama")
	defer finish()
	b.reconcileProxyPortOnReadyInOperation(boundPort)
}

func (b *Broker) reconcileProxyPortOnReadyInOperation(boundPort int) {
	defer b.wakeEngineRefresh("ollama")
	if b.liveManagedMove("ollama") || b.ollamaMoveInFlight.Load() {
		return
	}
	move := b.managedJournalForEngine("ollama")
	if b.liveManagedMove("ollama") {
		return
	}
	if move != nil {
		b.blockOllamaForLeftoverMove(boundPort, move)
		return
	}
	var parent string
	var baseline *engineSettingsRecord
	journalErr := b.retryJournalRead(func() (err error) {
		parent, err = b.engineSettingsJournalDir()
		if err != nil {
			return err
		}
		fresh, err := readSettingsJournal(parent)
		baseline = fresh["ollama"]
		return err
	})
	if journalErr != nil {
		if !b.isStopping() {
			b.endUnreadableOllamaSetup(boundPort)
		}
		return
	}
	if baseline != nil {
		switch {
		case baseline.Explicit:
			b.disableManagedSettingsFacade("ollama")
			b.markOllamaPortReady()
			return
		case baseline.Managed != nil:
			b.blockOllamaForLeftoverMove(boundPort, baseline.Managed)
			return
		case !mirrorsConfiguration(baseline):
			if b.managedOllamaBackend.Load() != 0 || b.ollamaBackendPort.Load() == managedOllamaFacadePort {
				ports := []int{baseline.Snapshot.Settings.ServerPort, baseline.Previous.ServerPort}
				if boundPort == managedOllamaFacadePort {
					b.vacateOllamaFacade(b.getProxy(), ports...)
				} else {
					b.setOllamaProxyFallback(append(ports, managedOllamaFacadePort)...)
				}
				b.recordBlockedOllamaFacade(settingsRecoveryError)
			}
			b.markOllamaPortReady()
			return
		}
	}
	b.engineConfigMu.Lock()
	retry := false
	defer func() {
		b.engineConfigMu.Unlock()
		if retry {
			// The owner releases ollamaMoveInFlight before this deferred retry.
			if p := b.getProxy(); p != nil {
				if ready, port := p.Status(); ready {
					boundPort = port
				}
			}
			go b.reconcileCurrentOllamaPorts(boundPort)
		}
	}()
	call := func(fn func()) bool {
		if b.ollamaPortIOUnlockedLocked(fn) {
			return true
		}
		retry = true
		return false
	}
	if b.managedOllamaFacade.Load() {
		p := b.getProxy()
		if p == nil {
			return
		}
		if boundPort != managedOllamaFacadePort {
			body, _ := json.Marshal(map[string]int{"port": managedOllamaFacadePort})
			var rpcErr *RPCError
			var err error
			if !call(func() { _, rpcErr, err = writeProxyPort(context.Background(), p, body) }) {
				return
			}
			if err != nil || rpcErr != nil {
				if !call(func() { b.setOllamaProxyFallback(int(b.ollamaBackendPort.Load())) }) {
					return
				}
				b.recordBlockedOllamaFacade("the proxy could not bind the compatibility port")
				b.markOllamaPortReady()
				slog.Warn("failed to bind managed Ollama facade", "err", err, "rpcErr", rpcErr)
			}
			return
		}

		// Commit only after the proxy acquired :11434. Our callbacks can
		// advance the settings revision; that is not a stale plan.
		if backend := b.takePendingManagedOllamaBackend(boundPort); backend != 0 {
			em, sourcePort := b.getEngineMgr(), b.ollamaBackendSourcePort()
			b.engineConfigMu.Unlock()
			b.moveReadyOllamaBackend(p, em, parent, baseline, sourcePort, backend)
			b.engineConfigMu.Lock()
			return
		}
		if b.ollamaMoveInFlight.Load() {
			return
		}
		b.forwardErrorsClear(portOwnershipBlockedID)
		b.markOllamaPortReady()
		return
	}
	var taken map[int]bool
	if !call(func() { taken = b.runningEnginePorts() }) {
		return
	}
	if aliasPort := b.currentOllamaHostAlias().Port; aliasPort > 0 {
		taken[aliasPort] = true
	}
	if !taken[boundPort] {
		return
	}
	effective := nextFreeProxyPort(boundPort, taken)
	if effective == boundPort {
		return
	}
	p := b.getProxy()
	if p == nil {
		return
	}
	b.forwardErrorsReport(serviceerrors.ServiceError{
		ID:        proxyPortBumpedID,
		Message:   fmt.Sprintf("Port %d is in use by a running engine; the proxy was moved to %d.", boundPort, effective),
		Timestamp: nowMillis(),
		NodeID:    b.nodeID,
		Severity:  "warning",
		Action:    "none",
	})
	b.settingsStartupPort("ollama", effective)
	body, err := json.Marshal(map[string]int{"port": effective})
	if err != nil {
		slog.Warn("failed to encode corrective proxy set-port", "err", err)
		return
	}
	var rpcErr *RPCError
	var callErr error
	if !call(func() { _, rpcErr, callErr = writeProxyPort(context.Background(), p, body) }) {
		return
	}
	if callErr != nil || rpcErr != nil {
		slog.Warn("failed to reconcile proxy port on ready", "err", callErr, "rpcErr", rpcErr)
	}
}

const stoppedOllamaMoveFailed = "the stopped Ollama engine could not be moved"

// Caller owns the port operation, not engineConfigMu. Begin compares the
// durable baseline independently of cache refreshes.
func (b *Broker) moveReadyOllamaBackend(p *proxyProcess, em *rpcWorker, parent string, baseline *engineSettingsRecord, source, backend int) {
	const engine = "ollama"
	if em == nil {
		b.finishUnmovedOllamaFacade(p, stoppedOllamaMoveFailed, source, backend)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), rpcWorkerCallTimeout)
	raw, rpcErr, err := em.Call(ctx, "engine:saved-port", settingsJSON(map[string]string{"engine": engine}))
	cancel()
	var saved struct{ Port int }
	if err != nil || rpcErr != nil || json.Unmarshal(raw, &saved) != nil || !validManagedPort(saved.Port) {
		b.finishUnmovedOllamaFacade(p, stoppedOllamaMoveFailed, source, backend)
		return
	}
	if baseline != nil && baseline.Snapshot.Settings.ServerPort != saved.Port {
		updated, err := b.syncManagedMoveBaseline(parent, engine, baseline, saved.Port)
		if err != nil {
			fresh, readErr := readSettingsJournal(parent)
			record := fresh[engine]
			if !errors.Is(err, enginecoord.ErrUncertain) || readErr != nil || !mirrorsConfiguration(record) ||
				record.Snapshot.Settings.ServerPort != saved.Port || record.Snapshot.Revision != baseline.Snapshot.Revision+1 {
				b.finishRefusedOllamaMove(p, record, readErr, stoppedOllamaMoveFailed, saved.Port, backend)
				return
			}
			updated = record
		}
		baseline = updated
	}
	out := b.journaledManagedMove(context.Background(), em, baseline, settings.ManagedPortMove{
		Engine: engine, Port: backend, ExpectedSourcePort: saved.Port,
	})
	switch out.disposition {
	case managedJournalSettled:
		if out.savedPort > 0 {
			b.ollamaBackendPort.Store(int32(out.savedPort))
			b.wakeEngineRefresh("settings")
		}
		if out.savedPort != backend || out.failure != "" {
			reason := stoppedOllamaMoveFailed
			if out.failure == settings.ManagedPortRestartFailed {
				reason = "the Ollama engine could not be restarted"
			}
			b.finishUnmovedOllamaFacade(p, reason, saved.Port, backend, out.savedPort)
			return
		}
	case managedJournalNoop:
		if out.savedPort != backend {
			b.finishUnmovedOllamaFacade(p, stoppedOllamaMoveFailed, saved.Port, backend, out.savedPort)
			return
		}
		b.ollamaBackendPort.Store(int32(out.savedPort))
	case managedJournalRefused:
		fresh, err := readSettingsJournal(parent)
		b.finishRefusedOllamaMove(p, fresh[engine], err, managedMoveWarning(stoppedOllamaMoveFailed, out), saved.Port, backend)
		return
	case managedJournalUnresolved:
		if !out.joined {
			// Keep the ownership gate closed until the captured manager exits.
			b.settleUncanceledOllamaMove(em, saved.Port, backend, out.mayHaveBegun)
			return
		}
		b.blockOllamaManagedJournal()
		b.ollamaBackendUnconfirmed.Store(true)
		b.finishUnmovedOllamaFacade(p, portSetupInProgress, saved.Port, backend)
		b.wakeEngineRefresh(engine)
		return
	}
	b.managedOllamaBackend.Store(0)
	b.ollamaMoveInFlight.Store(false)
	b.forwardErrorsClear(portOwnershipBlockedID)
	b.markOllamaPortReady()
}

func (b *Broker) finishRefusedOllamaMove(p *proxyProcess, record *engineSettingsRecord, err error, reason string, source, target int) {
	switch {
	case err != nil:
		b.finishUnmovedOllamaFacade(p, unreadableSettingsReason, source, target)
	case record != nil && record.Explicit:
		config := record.Snapshot.Settings
		b.prepareExplicitEngineSettingsFrom("ollama", config, true, nil)
		if (record.Snapshot.Phase == "applying" || record.Attempt != "") && config.ProxyPort != managedOllamaFacadePort {
			// Port-operation exit cannot converge while the peer owns the apply.
			b.vacateOllamaFacade(p, source, target, config.ServerPort, record.Previous.ServerPort)
		}
		b.ollamaMoveInFlight.Store(false)
		b.markOllamaPortReady()
	case record != nil && record.Managed != nil:
		b.blockOllamaManagedJournal()
		b.ollamaBackendUnconfirmed.Store(true)
		b.finishUnmovedOllamaFacade(p, portSetupInProgress, source, target, record.Managed.From, record.Managed.To)
		b.wakeEngineRefresh("ollama")
	default:
		b.finishUnmovedOllamaFacade(p, reason, source, target)
	}
}

func (b *Broker) finishUnmovedOllamaFacade(p *proxyProcess, reason string, ports ...int) {
	b.vacateOllamaFacade(p, ports...)
	b.recordBlockedOllamaFacade(reason)
	b.ollamaMoveInFlight.Store(false)
	b.markOllamaPortReady()
}

func (b *Broker) vacateOllamaFacade(p *proxyProcess, excluded ...int) {
	fallback := b.setOllamaProxyFallback(append(excluded, managedOllamaFacadePort)...)
	b.rebindVacatedOllamaProxy(p, fallback)
}

func (b *Broker) rebindVacatedOllamaProxy(p *proxyProcess, fallback int) {
	if p != nil && fallback != 0 {
		body := settingsJSON(map[string]int{"port": fallback})
		if _, rpcErr, err := writeProxyPort(context.Background(), p, body); err != nil || rpcErr != nil {
			slog.Warn("failed to vacate managed Ollama facade", "err", err, "rpcErr", rpcErr)
		}
	}
}

func (b *Broker) blockOllamaManagedJournal() {
	b.engineConfigMu.Lock()
	b.blockManagedJournalLocked("ollama")
	b.engineConfigMu.Unlock()
}

func (b *Broker) blockOllamaForLeftoverMove(boundPort int, move *managedSettingsMove) {
	// Recovery uses the independent refresh owner, never this port lock.
	b.blockOllamaManagedJournal()
	fallback := b.blockManagedOllamaFacadePending(portSetupInProgress, move.From, move.To, managedOllamaFacadePort)
	if boundPort == managedOllamaFacadePort {
		b.rebindVacatedOllamaProxy(b.getProxy(), fallback)
	}
	b.markOllamaPortReady()
}

// settleUncanceledOllamaMove gives up a move that could not be canceled. Only
// the manager's exit proves that it writes nothing late, so the gate waits for it.
func (b *Broker) settleUncanceledOllamaMove(worker *rpcWorker, source, backend int, mayHaveBegun bool) {
	select {
	case <-worker.Done():
		b.abandonOllamaMove(worker, source, backend, mayHaveBegun)
		return
	case <-b.stopping:
		return
	case <-time.After(ollamaExitWait):
	}
	b.reportPortOwnershipBlocked("the backend move could not be canceled; ownership is still reconciling")
	go func() {
		select {
		case <-worker.Done():
		case <-b.stopping:
			return
		}
		finish := b.beginPortOperation("ollama")
		defer finish()
		b.abandonOllamaMove(worker, source, backend, mayHaveBegun)
	}()
}

// abandonOllamaMove turns managed mode off after the moving manager is gone.
func (b *Broker) abandonOllamaMove(gone *rpcWorker, source, backend int, mayHaveBegun bool) {
	if b.isStopping() {
		return
	}
	if mayHaveBegun || b.managedJournalForEngine("ollama") != nil {
		b.blockOllamaManagedJournal()
	}
	// The manager may or may not have saved the move; the next one says.
	b.ollamaBackendUnconfirmed.Store(true)
	b.finishUnmovedOllamaFacade(b.getProxy(), "the backend move could not be canceled", source, backend)
	if current := b.getEngineMgr(); current != nil && current != gone {
		go b.confirmOllamaBackend()
	}
	b.wakeEngineRefresh("ollama")
}

// confirmOllamaBackend asks the current manager where a given-up move left the
// engine. Without an answer the port stays unconfirmed for the next manager.
func (b *Broker) confirmOllamaBackend() {
	finish := b.beginPortOperation("ollama")
	defer finish()
	worker := b.getEngineMgr()
	if worker == nil || !b.ollamaBackendUnconfirmed.Load() {
		return
	}
	status, known := b.enginePortStatusWithRetry(worker, "ollama", 0)
	if known {
		b.commitConfirmedOllamaBackend(worker, status.Port)
	}
}

func (b *Broker) commitConfirmedOllamaBackend(worker *rpcWorker, port int) bool {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	if worker == nil || b.engineMgr != worker {
		return false
	}
	b.ollamaBackendPort.Store(int32(port))
	b.ollamaBackendUnconfirmed.Store(false)
	return true
}

// reconcileOllamaAfterEngineManagerReady resumes what needed a manager.
func (b *Broker) reconcileOllamaAfterEngineManagerReady() {
	if b.ollamaBackendUnconfirmed.Load() {
		go b.confirmOllamaBackend()
	}
	if !b.managedOllamaFacade.Load() || b.ollamaPortReady == nil {
		return
	}
	select {
	case <-b.ollamaPortReady:
		return
	default:
	}
	// A proxy that is not ready yet runs the setup itself when it is.
	if p := b.getProxy(); p != nil {
		if ready, port := p.Status(); ready {
			go b.reconcileCurrentOllamaPorts(port)
		}
	}
}

func (b *Broker) takePendingManagedOllamaBackend(boundPort int) int {
	if !b.managedOllamaFacade.Load() || boundPort != managedOllamaFacadePort {
		return 0
	}
	if !b.ollamaMoveInFlight.CompareAndSwap(false, true) {
		return 0
	}
	backend := int(b.managedOllamaBackend.Swap(0))
	if backend == 0 {
		b.ollamaMoveInFlight.Store(false)
	}
	return backend
}

func (b *Broker) ollamaBackendSourcePort() int {
	if port := int(b.ollamaBackendPort.Load()); port > 0 {
		return port
	}
	return managedOllamaFacadePort
}

// runningEnginePorts asks nvpair-engine-manager which ports its running engines
// hold, so the proxy can be steered clear of them. A missing/slow
// engine-manager yields an empty set (no bump) — safe, because a port with no
// live listener can't actually collide at bind time; only a running engine is
// a real conflict.
func (b *Broker) runningEnginePorts() map[int]bool {
	ports := map[int]bool{}
	em := b.getEngineMgr()
	if em == nil {
		return ports
	}
	ctx, cancel := context.WithTimeout(context.Background(), rpcWorkerCallTimeout)
	defer cancel()
	result, rpcErr, err := em.Call(ctx, "engine:get-installed", nil)
	if err != nil || rpcErr != nil {
		slog.Warn("engine port lookup failed; skipping proxy port conflict check", "err", err, "rpcErr", rpcErr)
		return ports
	}
	var resp struct {
		Engines []struct {
			Running bool `json:"running"`
			Port    int  `json:"port"`
		} `json:"engines"`
	}
	if err := json.Unmarshal(result, &resp); err != nil {
		slog.Warn("engine port lookup returned unparseable result", "err", err)
		return ports
	}
	for _, e := range resp.Engines {
		if e.Running && e.Port > 0 {
			ports[e.Port] = true
		}
	}
	return ports
}

// nextFreeProxyPort returns requested when it's free, otherwise the lowest
// port above it not in taken (capped at 65535).
func nextFreeProxyPort(requested int, taken map[int]bool) int {
	p := requested
	for p < 65535 && taken[p] {
		p++
	}
	return p
}
