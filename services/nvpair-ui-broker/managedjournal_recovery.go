// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"time"

	settings "nvpair-shared/enginesettings"
)

func (b *Broker) engineSettingsBlockedLocked(engine string) bool {
	return b.settingsRecoveryBlocked[engine] || b.settingsManagedBlocked[engine]
}

func (b *Broker) blockManagedJournalLocked(engine string) {
	b.settingsRelayMu.Lock()
	delete(b.settingsStartGrants, engine)
	b.settingsRelayMu.Unlock()
	if b.settingsManagedBlocked[engine] {
		return
	}
	if b.settingsManagedBlocked == nil {
		b.settingsManagedBlocked = make(map[string]bool)
		b.settingsManagedSeen = make(map[string]bool)
	}
	b.settingsManagedBlocked[engine] = true
	b.settingsManagedSeen[engine] = true
	b.withdrawAvailabilityLocked(engine)
}

func (b *Broker) managedJournalForEngine(engine string) *managedSettingsMove {
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return nil
	}
	fresh, err := readSettingsJournal(parent)
	if err != nil || fresh[engine] == nil {
		return nil
	}
	return fresh[engine].Managed
}

// recoverManagedJournal reports whether this engine needs the independent
// managed recovery path, and if so whether it is now safe to use. Neither
// the initial read nor the manager operation waits on the proxy or port gate.
func (b *Broker) recoverManagedJournal(ctx context.Context, engine string) (handled, recovered bool) {
	return b.recoverManagedJournalWithHandoff(ctx, engine, false)
}

func (b *Broker) recoverManagedJournalWithHandoff(ctx context.Context, engine string, completeHandoff bool) (handled, recovered bool) {
	if b.liveManagedMove(engine) {
		return true, false
	}
	parent, err := b.engineSettingsJournalDir()
	var fresh map[string]*engineSettingsRecord
	if err == nil {
		fresh, err = readSettingsJournal(parent)
	}
	record := fresh[engine]
	b.engineConfigMu.Lock()
	if b.liveManagedMove(engine) {
		b.engineConfigMu.Unlock()
		return true, false
	}
	blocked := b.settingsManagedBlocked[engine]
	if record != nil && record.Managed != nil {
		b.blockManagedJournalLocked(engine)
		blocked = true
	}
	if !blocked || err != nil || b.managedRecoveryActive[engine] {
		b.engineConfigMu.Unlock()
		return blocked, false
	}
	if b.managedRecoveryActive == nil {
		b.managedRecoveryActive = make(map[string]bool)
	}
	b.managedRecoveryActive[engine] = true
	gen := b.engineSettingsGenLocked(engine)
	b.engineConfigMu.Unlock()
	release := func() {
		b.engineConfigMu.Lock()
		delete(b.managedRecoveryActive, engine)
		b.engineConfigMu.Unlock()
	}
	defer func() {
		if release != nil {
			release()
		}
	}()

	// The total allows both resolve callbacks, the advisory file read,
	// the existing busy delays (3.1s), and a bounded join.
	managedCtx, cancel := context.WithTimeout(ctx, managedJournalResolveBudget+rpcWorkerCallTimeout+portFenceTimeout+4*time.Second)
	defer cancel()
	go func() {
		select {
		case <-b.stopping:
			cancel()
		case <-managedCtx.Done():
		}
	}()
	if record != nil && record.Managed != nil {
		if !b.resolveManagedJournalWithRetry(managedCtx, parent, engine, record) {
			return true, false
		}
	}
	handled, recovered = b.finishManagedJournalRecovery(managedCtx, parent, engine, gen)
	if !handled && completeHandoff {
		// Only finish can transfer an existing managed block to configure
		// recovery. Keep ownership of the pending restore until that try
		// ends, but don't hold up the next engine or keep the port lock.
		done := release
		release = nil
		b.managedHandoffWork.Go(func() {
			handoffCtx, cancel := context.WithCancel(ctx)
			if b.isStopping() {
				cancel()
			}
			stopperDone := make(chan struct{})
			go func() {
				defer close(stopperDone)
				select {
				case <-b.stopping:
					cancel()
				case <-handoffCtx.Done():
				}
			}()
			defer func() {
				cancel()
				<-stopperDone
			}()
			if b.testBeforeManagedHandoff != nil {
				b.testBeforeManagedHandoff(engine)
			}
			b.recoverEngineSettingsWithin(handoffCtx, engine)
			done()
			if handoffCtx.Err() == nil && !b.isStopping() && b.managedPortOwnershipReady() {
				b.restoreLeftOutEngine(engine)
			}
		})
	}
	return handled, recovered
}

func (b *Broker) resolveManagedJournalWithRetry(ctx context.Context, parent, engine string, record *engineSettingsRecord) bool {
	for i := 0; ctx.Err() == nil; i++ {
		if i > 0 {
			// A peer can resolve or reclaim while we wait, so every retry
			// gets a fresh baseline before consulting the saved file.
			fresh, err := readSettingsJournal(parent)
			if err != nil {
				return false
			}
			record = fresh[engine]
			if record == nil || record.Managed == nil {
				return true
			}
		}
		worker := b.getEngineMgr()
		if worker == nil {
			return false
		}
		// Advisory only. The manager reads again under its engine lock;
		// this read keeps a persistently damaged file from churning attempts.
		var saved struct{ Port int }
		raw, rpcErr, err := worker.Call(ctx, "engine:saved-port", settingsJSON(map[string]string{"engine": engine}))
		if err != nil || rpcErr != nil || json.Unmarshal(raw, &saved) != nil || (saved.Port != record.Managed.From && saved.Port != record.Managed.To) {
			return false
		}
		out := b.journaledManagedResolve(ctx, worker, record)
		if out.disposition == managedJournalSettled {
			return true
		}
		if out.disposition != managedJournalRefused || out.failure != settings.ManagedPortBusy || i == len(journalRetryDelays) {
			return false
		}
		timer := time.NewTimer(journalRetryDelays[i])
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return false
		}
	}
	return false
}

func (b *Broker) finishManagedJournalRecovery(ctx context.Context, parent, engine string, gen uint64) (handled, recovered bool) {
	// Only convergence (after resolution, not under the engine lock) borrows
	// the port operation. If ready/apply currently owns it, retry at refresh.
	op := b.portOperation(engine)
	if !op.mu.TryLock() {
		return true, false
	}
	op.active.Store(true)
	defer op.mu.Unlock()
	defer op.active.Store(false)
	for converged := false; ; converged = true {
		fresh, err := readSettingsJournal(parent)
		record := fresh[engine]
		if err != nil || record != nil && record.Managed != nil {
			return true, false
		}
		b.engineConfigMu.Lock()
		if b.engineSettingsGenLocked(engine) != gen {
			b.engineConfigMu.Unlock()
			return true, false
		}
		if record == nil {
			delete(b.settingsManagedBlocked, engine)
			b.engineConfigMu.Unlock()
			b.wakeEngineRefresh(engine)
			return true, true
		}
		if record.Attempt != "" || record.Snapshot.Phase == "applying" || record.Snapshot.Phase == "failed" {
			// Transfer the block without making the engine available between
			// ownership of the managed move and normal configure recovery.
			if b.settingsRecoveryBlocked == nil {
				b.settingsRecoveryBlocked = make(map[string]bool)
			}
			b.settingsRelayMu.Lock()
			delete(b.settingsStartGrants, engine)
			b.settingsRelayMu.Unlock()
			b.settingsRecoveryBlocked[engine] = true
			delete(b.settingsManagedBlocked, engine)
			b.engineConfigMu.Unlock()
			return false, false
		}
		if converged {
			changed := b.storeJournalRecordLocked(engine, record, gen)
			if port := record.Snapshot.Settings.ServerPort; port > 0 {
				switch engine {
				case "lmstudio":
					b.lmstudioBackendPort.Store(int32(port))
				case "ollama":
					b.ollamaBackendPort.Store(int32(port))
					b.ollamaBackendUnconfirmed.Store(false)
				}
			}
			delete(b.settingsManagedBlocked, engine)
			if changed {
				b.queueSettingsPublicationLocked(true)
			}
			b.engineConfigMu.Unlock()
			b.wakeEngineRefresh(engine)
			return true, true
		}
		b.engineConfigMu.Unlock()
		if err := b.finishPortOperationWithin(ctx, engine, portFenceTimeout); err != nil {
			return true, false
		}
		// Re-read: a competing begin must not lift the block.
	}
}

// A blocked engine can leave the startup ownership gate without advertising
// an endpoint. Move the planned proxy off either possible backend port.
func (b *Broker) skipPlannerForManagedJournal(engine string) bool {
	if managed, recovered := b.recoverManagedJournal(context.Background(), engine); !managed || recovered {
		return false
	}
	// A local move is handled but not blocked; leave the planner out
	// without changing its facade while the move owns the engine.
	b.engineConfigMu.Lock()
	blocked := b.settingsManagedBlocked[engine]
	b.engineConfigMu.Unlock()
	if !blocked || b.liveManagedMove(engine) {
		return true
	}
	var excluded []int
	if move := b.managedJournalForEngine(engine); move != nil {
		excluded = []int{move.From, move.To}
	}
	switch engine {
	case "ollama":
		b.blockManagedOllamaFacade(portSetupInProgress, excluded...)
	case "lmstudio":
		_, _ = b.blockManagedLMStudioFacade(portSetupInProgress, nil, excluded...)
		b.markLMStudioPortReady()
	}
	return true
}

func (b *Broker) refreshManagedJournalRecoveries(ctx context.Context) {
	for _, engine := range managedSettingsEngines {
		if ctx.Err() != nil {
			return
		}
		b.recoverManagedJournalWithHandoff(ctx, engine, true)
		if ctx.Err() == nil && b.managedPortOwnershipReady() {
			b.restoreLeftOutEngine(engine)
		}
	}
}
