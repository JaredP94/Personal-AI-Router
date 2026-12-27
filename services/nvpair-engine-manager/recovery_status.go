// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import "nvpair-shared/enginecoord"

func engineRecord(parent, engine string) enginecoord.RecordStatus {
	if resource, err := engineResource(engine); err == nil {
		return enginecoord.InspectEngine(parent, resource)
	}
	return enginecoord.RecordStatus{State: enginecoord.RecordClear}
}

// recoveryPending is narrower than Blocked: it identifies engine files whose
// installation cannot be trusted, rather than a platform or folder refusal.
func recoveryPending(record enginecoord.RecordStatus) bool {
	switch record.State {
	case enginecoord.RecordUnfinishedSameBoot, enginecoord.RecordUnfinishedPriorBoot,
		enginecoord.RecordRepairSameBoot, enginecoord.RecordRepairPriorBoot, enginecoord.RecordUncertain:
		return true
	default:
		return false
	}
}

func recoveryBlock(engine string, record enginecoord.RecordStatus) (reason, action string) {
	processInstall := engine == "ollama" || engine == "llamacpp"
	switch record.State {
	case enginecoord.RecordUnfinishedSameBoot:
		if processInstall {
			return "A previous engine change did not finish. Restart the computer, then reinstall the engine.", "restart_computer"
		}
		return "A previous engine change did not finish. Use Repair before starting it again.", "repair"
	case enginecoord.RecordUnfinishedPriorBoot:
		if processInstall {
			return "A previous engine change did not finish. Reinstall the engine before starting it again.", "reinstall"
		}
		return "A previous engine change did not finish. Use Repair before starting it again.", "repair"
	case enginecoord.RecordRepairSameBoot:
		return "Restart the computer to finish the engine repair.", "restart_computer"
	case enginecoord.RecordRepairPriorBoot:
		return "The computer has restarted. Use Repair to clear the unfinished change.", "repair"
	case enginecoord.RecordUncertain:
		return "PAIR could not read or verify the previous engine change. Use Repair before starting the engine again.", "repair"
	case enginecoord.RecordUnsafe:
		return folderIssue(record.UnsafeCause), "fix_folder"
	case enginecoord.RecordUnsupported:
		return engineUnsupportedMessage, "unsupported"
	default:
		return "", ""
	}
}

func (e *Executor) withRecovery(status EngineStatus) EngineStatus {
	if _, err := engineResource(status.Engine); err != nil {
		status.Blocked, status.BlockReason, status.RecoveryAction = true, err.Error(), "unsupported"
		return status
	}
	record := engineRecord(e.baseDir, status.Engine)
	status.BlockReason, status.RecoveryAction = recoveryBlock(status.Engine, record)
	status.Blocked = status.RecoveryAction != ""
	if recoveryPending(record) {
		status.Installed = false // don't promote a partial installation
	}
	return status
}
