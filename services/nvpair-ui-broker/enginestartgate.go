// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"

	settings "nvpair-shared/enginesettings"
)

// Called while the worker owns opMu. Never take settingsApplyMu/engineConfigMu
// or perform worker I/O here: an apply may own those locks and wait for opMu.
// Active configure tokens authorize both its candidate and rollback restart.
func (b *Broker) authorizeEngineStart(p settings.Request) error {
	return b.authorizeEngineStartFrom(b.getEngineMgr(), p)
}

func (b *Broker) authorizeEngineStartFrom(worker *rpcWorker, p settings.Request) error {
	if p.RequestID == "" {
		return errors.New(settingsRecoveryError)
	}
	b.settingsRelayMu.Lock()
	defer b.settingsRelayMu.Unlock()
	if op := b.managedJournalOperations[p.RequestID]; op != nil {
		// An acknowledged begin is authoritative for this live move.
		if !op.sealed && op.begun && !op.settled && op.kind == managedJournalMove &&
			op.engine == p.Engine && worker != nil && op.worker == worker && worker == b.getEngineMgr() {
			return nil
		}
		return errors.New(settingsRecoveryError)
	}
	operation, active := b.activeSettings[p.RequestID]
	if (active && !operation.Sealed && operation.Engine == p.Engine) ||
		(b.settingsStartGrants[p.Engine] == p.RequestID && !b.liveManagedMoveLocked(p.Engine)) {
		return nil
	}
	return errors.New(settingsRecoveryError)
}
