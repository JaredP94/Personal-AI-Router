// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	settings "nvpair-shared/enginesettings"
	serviceerrors "nvpair-shared/errors"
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
	if err != nil {
		return true // preserve component stores; recovery reports the journal error
	}
	if !ok {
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
	if !b.settingsRecoveryBlocked[engine] {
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
	if !b.settingsRecoveryBlocked[engine] {
		return
	}
	if service := engineSettingsService(engine); service != "" {
		b.unregisterService(service)
	}
	proxy := b.settingsProxy(engine)
	go func() {
		b.engineConfigMu.Lock()
		blocked := b.settingsRecoveryBlocked[engine]
		b.engineConfigMu.Unlock()
		if blocked {
			b.setProxyLocalBackend(proxy, engine, 0, false)
		}
	}()
}

// followManagedMove saves a port that PAIR moved and the manager confirmed.
func (b *Broker) followManagedMove(engine string, from, to int) {
	parent, err := b.engineSettingsJournalDir()
	followed := false
	if err == nil {
		followed, err = followServerPort(parent, engine, from, to)
	}
	if err != nil {
		slog.Warn("failed to save the port of a managed move; the next start repairs it", "engine", engine)
	}
	if followed {
		b.wakeEngineRefresh("settings")
	}
}

// repairSavedPorts is the one repair at start of records a managed move left behind.
func (b *Broker) repairSavedPorts(ctx context.Context) {
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return
	}
	fresh, err := readSettingsJournal(parent)
	if err != nil {
		return
	}
	for _, engine := range managedSettingsEngines {
		record := fresh[engine]
		if !mirrorsConfiguration(record) {
			continue
		}
		var launch settings.LaunchState
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := b.settingsWorkerCall(callCtx, "engine:get-launch", map[string]string{"engine": engine}, &launch)
		cancel()
		if err != nil {
			continue
		}
		b.followManagedMove(engine, record.Snapshot.Settings.ServerPort, launch.ServerPort)
	}
}
