// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	settings "nvpair-shared/enginesettings"
	serviceerrors "nvpair-shared/errors"
	"slices"
	"time"
)

// explicitEngineSettings reads the journal fresh: another PAIR process may
// have saved a choice. The caller holds no broker lock.
func (b *Broker) explicitEngineSettings(engine string) (settings.Config, bool, error) {
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return settings.Config{}, false, err
	}
	view, err := readSettingsJournal(parent)
	if err != nil {
		return settings.Config{}, false, err
	}
	if record := view[engine]; record != nil && record.Explicit {
		return record.Snapshot.Settings, true, nil
	}
	return settings.Config{}, false, nil
}

func (b *Broker) prepareExplicitEngineSettings(engine string) bool {
	config, ok, err := b.explicitEngineSettings(engine)
	return b.prepareExplicitEngineSettingsFrom(engine, config, ok, err)
}

func (b *Broker) prepareExplicitEngineSettingsFrom(engine string, config settings.Config, explicit bool, err error) bool {
	if err != nil {
		if engine == "ollama" && persistedProxyPort(engine) == 0 {
			// Without a saved port the proxy would take its own default, which is
			// the managed port of the engine. A saved port may be an explicit
			// choice that cannot be read now, so nothing may stand in for it.
			b.cacheOllamaPortStatus()
			b.setOllamaProxyFallback(int(b.ollamaBackendPort.Load()))
		}
		return true // preserve component stores; recovery reports the journal error
	}
	if !explicit {
		return false
	}
	b.setExplicitSettings(engine, true)
	b.disableManagedSettingsFacade(engine)
	b.settingsStartupPort(engine, config.ProxyPort)
	switch engine {
	case "ollama":
		b.ollamaBackendPort.Store(int32(config.ServerPort))
		b.syncCurrentEngineOllamaHostAliasReservation()
	case "lmstudio":
		b.lmstudioBackendPort.Store(int32(config.ServerPort))
	}
	return true
}

const settingsRecoveryError = "Engine settings could not be reconciled. This engine is unavailable; restart it to retry."

func (b *Broker) finishSettingsRecoveryLocked(engine string, recovered bool) {
	delete(b.settingsReadBlocked, engine)
	if b.settingsRecoveryBlocked == nil {
		b.settingsRecoveryBlocked = make(map[string]bool)
	}
	id := "engine-settings:recovery:" + engine
	if recovered {
		delete(b.settingsRecoveryBlocked, engine)
		b.forwardErrorsClear(id)
		return
	}
	b.settingsRecoveryBlocked[engine] = true
	b.settingsRelayMu.Lock()
	delete(b.settingsStartGrants, engine)
	b.settingsRelayMu.Unlock()
	b.withdrawAvailabilityLocked(engine)
	b.forwardErrorsReport(serviceerrors.ServiceError{
		ID: id, NodeID: b.nodeID, Timestamp: nowMillis(),
		Message: engine + ": " + settingsRecoveryError, Severity: "error", Action: "none",
	})
}

// Advertisers hold engineConfigMu. Suppress even a healthy external listener
// when its settings could not be reconciled; do not claim ownership or stop it.
func (b *Broker) settingsAvailabilityBlockedLocked(engine string) bool {
	if !b.engineSettingsBlockedLocked(engine) {
		return false
	}
	if service := engineSettingsService(engine); service != "" {
		b.unregisterService(service)
	}
	b.setProxyLocalBackend(b.settingsProxy(engine), engine, 0, false)
	return true
}

// withdrawAvailabilityLocked blocks like settingsAvailabilityBlockedLocked, but
// does not wait for the proxy while engineConfigMu is held.
func (b *Broker) withdrawAvailabilityLocked(engine string) {
	if !b.engineSettingsBlockedLocked(engine) {
		return
	}
	if service := engineSettingsService(engine); service != "" {
		b.unregisterService(service)
	}
	proxy := b.settingsProxy(engine)
	if proxy == nil {
		return
	}
	go func() {
		b.engineConfigMu.Lock()
		blocked := b.engineSettingsBlockedLocked(engine)
		seq := proxy.backendSeq.Add(1)
		b.engineConfigMu.Unlock()
		if blocked {
			b.beforeBackendPush(false)
			b.pushProxyLocalBackend(proxy, engine, 0, false, seq)
		}
	}()
}

func (b *Broker) beforeBackendPush(healthy bool) {
	if b.testBeforeBackendPush != nil {
		b.testBeforeBackendPush(healthy)
	}
}

// followManagedMove saves a port that PAIR moved and the manager confirmed. It
// reports whether the record needs nothing more.
func (b *Broker) followManagedMove(engine string, from, to int) bool {
	parent, err := b.engineSettingsJournalDir()
	followed := false
	if err == nil {
		followed, err = followServerPort(parent, engine, from, to)
	}
	if err != nil {
		slog.Warn("failed to save the port of a managed move", "engine", engine)
	}
	if followed {
		b.wakeEngineRefresh("settings")
	}
	return err == nil
}

func (b *Broker) initSavedPortMigration() {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	if b.savedPortsUnrepaired == nil {
		b.savedPortMigrationPending.Store(portMigrationBit("ollama") | portMigrationBit("lmstudio"))
		b.savedPortsUnrepaired = map[string]bool{"ollama": true, "lmstudio": true}
		b.savedPortCheckActive = make(map[string]bool)
	}
}

func (b *Broker) repairSavedPorts(ctx context.Context) {
	b.initSavedPortMigration()
	b.repeatSavedPortRepair(ctx)
}

func (b *Broker) repeatSavedPortRepair(ctx context.Context) {
	for _, engine := range []string{"ollama", "lmstudio"} {
		b.checkSavedPort(ctx, engine)
	}
}

func (b *Broker) checkSavedPort(ctx context.Context, engine string) {
	if ctx.Err() != nil {
		return
	}
	ready := b.ollamaPortReady
	if engine == "lmstudio" {
		ready = b.lmstudioPortReady
	}
	if ready != nil {
		select {
		case <-ready:
		default:
			return
		}
	}
	b.engineConfigMu.Lock()
	migrating, due := !b.portMigrationOver(engine), b.savedPortsUnrepaired[engine]
	if (!migrating && !due) || b.savedPortCheckActive[engine] {
		b.engineConfigMu.Unlock()
		return
	}
	b.savedPortCheckActive[engine] = true
	b.engineConfigMu.Unlock()
	defer func() {
		b.engineConfigMu.Lock()
		delete(b.savedPortCheckActive, engine)
		b.engineConfigMu.Unlock()
	}()

	parent, err := b.engineSettingsJournalDir()
	var fresh map[string]*engineSettingsRecord
	if err == nil {
		fresh, err = readSettingsJournal(parent)
	}
	if err != nil {
		return
	}
	record := fresh[engine]
	if record != nil && record.Managed != nil {
		return
	}
	if migrating {
		if !b.migrateSavedPort(ctx, parent, engine, record) {
			return
		}
	} else if record == nil || !b.repairSavedPort(ctx, engine, record) {
		return
	}
	b.engineConfigMu.Lock()
	b.savedPortMigrationPending.And(^portMigrationBit(engine))
	// Keep the old repair due for a late seed by another process until
	// part 6. Absence is sufficient for migration but not for that repair.
	if record != nil {
		delete(b.savedPortsUnrepaired, engine)
	}
	b.engineConfigMu.Unlock()
	if migrating && record != nil {
		// Read-only to editable can be the only changed snapshot fact.
		// Publish it even while the other engine's port gate is closed.
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		b.refreshSettingsSnapshots(readCtx, []string{engine})
	}
}

func (b *Broker) migrateSavedPort(ctx context.Context, parent, engine string, baseline *engineSettingsRecord) bool {
	if baseline == nil || baseline.Explicit || baseline.Managed == nil && (baseline.Snapshot.Phase == "applying" || baseline.Snapshot.Phase == "failed") {
		return true
	}
	if !mirrorsConfiguration(baseline) {
		return false
	}
	var saved struct{ Port int }
	if err := b.settingsWorkerCall(ctx, "engine:saved-port", map[string]string{"engine": engine}, &saved); err != nil {
		return false
	}
	if saved.Port == 0 {
		return true
	}
	if !validManagedPort(saved.Port) {
		return false
	}
	_, err := b.callSettingsJournal("migrate-saved-port", engine, func() (*engineSettingsRecord, error) {
		return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
			if !sameDurableRecord(baseline, record) {
				return nil, errSettingsConflict
			}
			if saved.Port != record.Snapshot.Settings.ServerPort {
				record.Snapshot.Settings.ServerPort = saved.Port
				record.Snapshot.Revision++
				record.Snapshot.AppliedRevision = record.Snapshot.Revision
			}
			return record, nil
		})
	})
	return err == nil
}

// repairSavedPort compares a mirror with the override on disk. Manager
// memory is not evidence of a move; it may predate another process's save.
func (b *Broker) repairSavedPort(ctx context.Context, engine string, record *engineSettingsRecord) bool {
	if !mirrorsConfiguration(record) {
		return true
	}
	var saved struct {
		Port int `json:"port"`
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := b.settingsWorkerCall(callCtx, "engine:saved-port", map[string]string{"engine": engine}, &saved); err != nil {
		return false
	}
	source := record.Snapshot.Settings.ServerPort
	return saved.Port == 0 || saved.Port == source || b.followManagedMove(engine, source, saved.Port)
}

func portMigrationBit(engine string) uint32 {
	switch engine {
	case "ollama":
		return 1
	case "lmstudio":
		return 2
	default:
		return 0
	}
}

// portMigrationOver gates settings edits and the first seed per engine. Apply
// checks it before admission, so this must not wait for engineConfigMu.
func (b *Broker) portMigrationOver(engine string) bool {
	return b.savedPortMigrationPending.Load()&portMigrationBit(engine) == 0
}

var journalRetryDelays = []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond}

// retryJournalRead repeats a failed journal read for a few seconds, or until
// shutdown. No lock may be taken for it while it waits.
func (b *Broker) retryJournalRead(read func() error) error {
	err := read()
	for _, delay := range journalRetryDelays {
		if err == nil {
			return nil
		}
		select {
		case <-b.stopping:
			return err
		case <-time.After(delay):
		}
		err = read()
	}
	return err
}

func (b *Broker) isStopping() bool {
	select {
	case <-b.stopping:
		return true
	default:
		return false
	}
}

const unreadableSettingsReason = "the saved engine settings could not be read"

// endUnreadableOllamaSetup ends a facade setup whose saved settings could not be
// read. An engine that needs no move keeps its managed mode and its proxy; the
// end of the port operation reports the read error and the refresh lifts it.
func (b *Broker) endUnreadableOllamaSetup(boundPort int) {
	backend := b.ollamaBackendPort.Load()
	if b.managedOllamaBackend.Load() == 0 && !b.ollamaMoveInFlight.Load() && backend > 0 && backend != managedOllamaFacadePort {
		slog.Warn(unreadableSettingsReason)
		b.markOllamaPortReady()
		return
	}
	b.blockOllamaFacadeSetup(unreadableSettingsReason, boundPort)
}

// blockOllamaFacadeSetup ends a facade setup that cannot be completed: no
// pending backend, proxy off the compatibility port, gate open.
func (b *Broker) blockOllamaFacadeSetup(reason string, boundPort int) {
	defer b.markOllamaPortReady()
	if !b.managedOllamaFacade.Load() && b.managedOllamaBackend.Load() == 0 {
		slog.Warn(reason)
		return
	}
	fallback := b.blockManagedOllamaFacadePending(reason)
	p := b.getProxy()
	if p == nil || fallback == 0 {
		return
	}
	if ready, port := p.Status(); ready {
		boundPort = port
	}
	if boundPort != managedOllamaFacadePort {
		return
	}
	body := settingsJSON(map[string]int{"port": fallback})
	if _, rpcErr, err := writeProxyPort(context.Background(), p, body); err != nil || rpcErr != nil {
		slog.Warn("failed to vacate managed Ollama facade", "err", err, "rpcErr", rpcErr)
	}
}

// blockUnreadableSettingsLocked blocks an engine only because the journal could
// not be read. A block for another reason stays one.
func (b *Broker) blockUnreadableSettingsLocked(engine string) {
	only := !b.settingsRecoveryBlocked[engine] || b.settingsReadBlocked[engine]
	b.finishSettingsRecoveryLocked(engine, false)
	if only {
		if b.settingsReadBlocked == nil {
			b.settingsReadBlocked = make(map[string]bool)
		}
		b.settingsReadBlocked[engine] = true
	}
}

// recoverReadBlockedEngines runs the normal recovery once the journal can be
// read again. The port operation admits one per engine at a time.
func (b *Broker) recoverReadBlockedEngines() {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	for engine := range b.settingsReadBlocked {
		go func() {
			if b.tryRecoverEngineSettingsForStart(engine) {
				b.restoreLeftOutEngine(engine)
			}
		}()
	}
	for engine := range b.restoreLeftOut {
		if !b.settingsReadBlocked[engine] {
			go b.restoreLeftOutEngine(engine)
		}
	}
}

// noteLeftOutOfRestore remembers the engines that the restore at start leaves
// out only because the journal could not be read.
func (b *Broker) noteLeftOutOfRestore(excluded []string) {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	b.restoreLeftOut = make(map[string]bool)
	for _, engine := range excluded {
		if b.settingsReadBlocked[engine] || b.settingsManagedSeen[engine] && !b.settingsRecoveryBlocked[engine] {
			b.restoreLeftOut[engine] = true
		}
	}
}

// restoreLeftOutEngine makes up the restore at start for one engine, once. The
// manager starts it only if it is saved as on. The port operation is free again
// before the request, because the manager asks this broker for the start.
func (b *Broker) restoreLeftOutEngine(engine string) {
	op := b.portOperation(engine)
	if !op.mu.TryLock() {
		return // the next refresh decides
	}
	worker := b.getEngineMgr()
	b.engineConfigMu.Lock()
	// A managed refresh can hand its block to configure recovery. Do not
	// discard the pending restore while that one recovery try is in flight.
	send := b.restoreLeftOut[engine] && !b.settingsReadBlocked[engine] && !b.settingsManagedBlocked[engine] && !b.managedRecoveryActive[engine] && worker != nil
	if send && b.settingsRecoveryBlocked[engine] {
		delete(b.restoreLeftOut, engine) // blocked for another reason now
		send = false
	}
	b.engineConfigMu.Unlock()
	op.mu.Unlock()
	if send {
		b.requestEngineRestore(worker, slices.DeleteFunc(slices.Clone(managedSettingsEngines), func(other string) bool { return other == engine }))
	}
}

// retryProxyBindFailure hands a bind failure that could not be decided back to
// its handler after one refresh interval.
func (b *Broker) retryProxyBindFailure(engine string, generation uint64, port int) {
	if b.isStopping() || !b.proxyGenerationIsCurrent(engine, generation) {
		return
	}
	select {
	case <-b.stopping:
	case <-time.After(engineReconcileInterval):
		b.recoverProxyBindFailure(engine, generation, port)
	}
}
