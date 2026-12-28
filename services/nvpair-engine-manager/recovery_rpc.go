// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"

	"nvpair-shared/enginecoord"
)

const (
	intentDamagedID         = "engine-manager:intent-damaged"
	completeRepairsFailedID = "engine-manager:complete-repairs-failed"
	folderPrivateFailedID   = "engine-manager:folder-private-failed"
)

type intentStatusReply struct {
	State    string `json:"state"`
	CanReset bool   `json:"can_reset"`
	Message  string `json:"message,omitempty"`
}

type intentResetReply struct {
	Reset   bool   `json:"reset"`
	Message string `json:"message"`
}

type repairReply struct {
	Engine       string       `json:"engine"`
	Outcome      string       `json:"outcome"`
	RestartFirst bool         `json:"restart_first,omitempty"`
	Message      string       `json:"message"`
	Status       EngineStatus `json:"status"`
}

func (e *Executor) inspectIntent() intentStatusReply {
	status := enginecoord.InspectDesiredState(e.baseDir, rejectsIntent)
	switch status.State {
	case enginecoord.IntentClear:
		return intentStatusReply{State: "ok"}
	case enginecoord.IntentDamaged:
		return intentStatusReply{State: "damaged", CanReset: true, Message: damagedIntentMessage}
	case enginecoord.IntentUnsafe:
		return intentStatusReply{State: "unsafe", Message: unsafeIntentMessage + " " + folderIssue(status.UnsafeCause)}
	case enginecoord.IntentUnsupported:
		return intentStatusReply{State: "unsupported", Message: engineUnsupportedMessage}
	default:
		return intentStatusReply{State: "unreadable", Message: "PAIR could not read the engine on/off choices. Check the PAIR data folder and try again."}
	}
}

func (e *Executor) reportDamagedIntent() {
	e.reporter.report(serviceError{ID: intentDamagedID, Severity: "error", Action: "none", Message: damagedIntentMessage})
}

func (m *Manager) runRepair(msg *Message) {
	var p engineParam
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" {
		m.codec.RespondError(msg.ID, -32602, "engine is required")
		return
	}
	result, err := m.exec.repairEngine(p.Engine)
	if err != nil {
		message := "PAIR could not complete the repair. The engine may be off."
		if errors.Is(err, enginecoord.ErrUnsafe) {
			message += " " + unsafeRepairMessage(m.exec, err)
		} else if why := m.exec.coordinationMessage(p.Engine, err); why != "" {
			message += " " + why
		}
		m.codec.RespondError(msg.ID, -32000, message)
		return
	}
	// repairEngine emits the state on Done. A restart-needed result changed
	// the record (or confirmed an existing block) without changing runtime state.
	if result.Outcome == enginecoord.RepairRestartNeeded {
		m.exec.emitState(p.Engine)
	}
	st, err := m.exec.state(p.Engine)
	if err != nil {
		m.codec.RespondError(msg.ID, -32000, "PAIR could not read the engine’s status after checking the repair. The engine may be off.")
		return
	}
	// Repair bypasses the broker's port gate, so do not probe or adopt a
	// listener to construct this reply.
	status := m.exec.snapshot(p.Engine, st)
	reply := repairReply{Engine: p.Engine, RestartFirst: result.RestartFirst, Status: status}
	switch result.Outcome {
	case enginecoord.RepairDone:
		reply.Outcome = "done"
		if status.Running {
			reply.Message = "The engine block was cleared. PAIR did not stop the running engine and won’t start it automatically next time. If it misbehaves, uninstall and reinstall it."
		} else {
			reply.Message = "The engine block was cleared. It stays off until you start it. If it misbehaves, uninstall and reinstall it."
		}
	case enginecoord.RepairRestartNeeded:
		reply.Outcome, reply.Message = "restart_needed", "Restart the computer to finish the engine repair. PAIR will not start it automatically."
	case enginecoord.RepairReinstall:
		reply.Outcome, reply.Message = "reinstall", "Reinstall the engine to finish recovering from the interrupted change."
		if result.RestartFirst {
			reply.Message = "Restart the computer before reinstalling the engine."
		}
	default:
		reply.Outcome, reply.Message = "not_needed", "This engine does not need repair."
	}
	m.codec.Respond(msg.ID, reply)
}

func (m *Manager) runResetIntent(msg *Message) {
	reset, err := m.exec.resetIntent()
	if err != nil {
		message := "PAIR could not reset the engine on/off choices. Check their status and try again."
		if errors.Is(err, enginecoord.ErrUnsafe) {
			message = unsafeIntentMessage + " " + folderFailureMessage(err)
		} else if why := m.exec.coordinationMessage("", err); why != "" {
			message += " " + why
		}
		m.codec.RespondError(msg.ID, -32000, message)
		return
	}
	m.exec.reporter.clear(intentDamagedID)
	message := "The on/off choices file is not damaged. Nothing was reset."
	if reset {
		message = "PAIR forgot the on/off choices for all four engines. No engine was started or stopped, and no computer restart is needed."
	}
	m.codec.Respond(msg.ID, intentResetReply{Reset: reset, Message: message})
}

func unsafeRepairMessage(e *Executor, err error) string {
	if status := e.inspectIntent(); status.State == "unsafe" {
		return status.Message
	}
	return "An unsafe engine file or folder must be fixed by hand. Reset only applies to the on/off choices file. " + folderFailureMessage(err)
}

func (e *Executor) reportCompletedRepairs() {
	cleared, err := e.completeRepairs()
	for _, engine := range cleared {
		display := e.engineDisplayName(engine)
		e.reporter.report(serviceError{
			ID: "engine-manager:repair-completed:" + engine, Severity: "warning", Action: "none", EngineType: engine,
			Message: fmt.Sprintf("The block on %s was cleared after the computer restarted. It stays off until you start it. If it misbehaves, uninstall and reinstall it.", display),
		})
	}
	if err != nil {
		message := "PAIR could not clear one or more engines after restart. They may be off."
		if errors.Is(err, enginecoord.ErrUnsafe) {
			message += " " + unsafeRepairMessage(e, err)
		} else if why := e.coordinationMessage("", err); why != "" {
			message += " " + why
		}
		e.reporter.report(serviceError{ID: completeRepairsFailedID, Severity: "error", Action: "none", Message: message})
		return
	}
	e.clearRepairFailure()
}

// clearRepairFailure withdraws the startup report once no engine is left blocked.
func (e *Executor) clearRepairFailure() {
	for _, engine := range e.reg.Names() {
		record := engineRecord(e.baseDir, engine)
		if recoveryPending(record) || record.State == enginecoord.RecordUnsafe {
			return
		}
	}
	e.reporter.clear(completeRepairsFailedID)
}

// clearRepaired withdraws an engine's repair warning once it works again.
func (e *Executor) clearRepaired(engine string, err *error) {
	if *err == nil {
		e.reporter.clear("engine-manager:repair-completed:" + engine)
	}
}
