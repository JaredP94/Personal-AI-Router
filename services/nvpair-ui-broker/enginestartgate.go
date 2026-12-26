// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	settings "nvpair-shared/enginesettings"
)

// Called while the worker owns opMu. Never take settingsApplyMu/engineConfigMu
// or perform worker I/O here: an apply may own those locks and wait for opMu.
// Active configure tokens authorize both its candidate and rollback restart.
func (b *Broker) authorizeEngineStart(p settings.Request) error {
	b.settingsRelayMu.Lock()
	operation, active := b.activeSettings[p.RequestID]
	ordinary := (active && !operation.Sealed && operation.Engine == p.Engine) || b.settingsStartGrants[p.Engine] == p.RequestID
	managed, moving := b.managedPortOperations[p.RequestID]
	b.settingsRelayMu.Unlock()
	if p.RequestID == "" {
		return fmt.Errorf("%s", settingsRecoveryError)
	}
	if ordinary {
		return nil
	}
	if !moving || managed.Engine != p.Engine {
		return fmt.Errorf("%s", settingsRecoveryError)
	}

	// The worker owns the engine lock. Another PAIR may have applied a
	// choice after prepare-start, including one that kept the source port.
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return fmt.Errorf("%s", settingsRecoveryError)
	}
	fresh, err := readSettingsJournal(parent)
	if record := fresh[p.Engine]; err != nil || (record != nil && !mirrorsConfiguration(record)) {
		return fmt.Errorf("%s", settingsRecoveryError)
	}
	b.settingsRelayMu.Lock()
	current, moving := b.managedPortOperations[p.RequestID]
	b.settingsRelayMu.Unlock()
	if !moving || current != managed || managed.Worker != b.getEngineMgr() {
		return fmt.Errorf("%s", settingsRecoveryError)
	}
	return nil
}
