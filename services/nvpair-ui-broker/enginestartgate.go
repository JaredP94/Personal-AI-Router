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
	defer b.settingsRelayMu.Unlock()
	operation, active := b.activeSettings[p.RequestID]
	if p.RequestID != "" && ((active && !operation.Sealed && operation.Engine == p.Engine) || b.settingsStartGrants[p.Engine] == p.RequestID) {
		return nil
	}
	return fmt.Errorf("%s", settingsRecoveryError)
}
