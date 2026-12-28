// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"fmt"

	tea "github.com/charmbracelet/bubbletea"
	"nvpair-tui/rpc"
)

type engineIntentStatus struct {
	State    string `json:"state"`
	CanReset bool   `json:"can_reset"`
	Message  string `json:"message"`
}

type engineIntentStatusMsg struct {
	generation uint64
	status     engineIntentStatus
}

type engineRecoveryReplyMsg struct {
	generation uint64
	action     string
	engine     string
	message    string
	status     engineStatus
	err        error
}

type engineStatusRefreshMsg struct {
	loadGeneration uint64
	stateGen       uint64
	status         engineStatus
}

func (v *enginesView) invalidateStatusRefreshes() {
	v.loadGeneration++
	clear(v.stateGen)
}

func (v *enginesView) canRepair() bool {
	return v.target == "" && v.byName[v.selectedEngine()].RecoveryAction == "repair"
}

func (v *enginesView) canResetIntent() bool {
	return v.target == "" && v.intentStatus.State == "damaged" && v.intentStatus.CanReset
}

func (v *enginesView) loadIntentStatusCmd() tea.Cmd {
	if v.target != "" {
		return nil
	}
	v.intentGeneration++
	generation := v.intentGeneration
	return call(v.client, "engine:intent-status", map[string]string{}, func(msg *rpc.Message, err error) tea.Msg {
		var status engineIntentStatus
		// Older brokers may not know this method. Clear stale controls without
		// disrupting engine list hydration or replacing operation messages.
		if err != nil || decodeParams(msg.Result, &status) != nil {
			status = engineIntentStatus{}
		}
		return engineIntentStatusMsg{generation: generation, status: status}
	})
}

func (v *enginesView) confirmRepair() {
	if !v.canRepair() {
		return
	}
	engine, generation := v.selectedEngine(), v.recoveryGeneration
	cmd := callWithTimeout(v.client, "engine:repair", map[string]string{"engine": engine}, lifecycleOpTimeout, func(msg *rpc.Message, err error) tea.Msg {
		var reply struct {
			Message string       `json:"message"`
			Status  engineStatus `json:"status"`
		}
		if err == nil {
			err = decodeParams(msg.Result, &reply)
		}
		return engineRecoveryReplyMsg{generation: generation, action: "repair " + engine, engine: engine, message: reply.Message, status: reply.Status, err: err}
	})
	v.confirm = newConfirm("Repair "+engine+"?", "Repair clears the interrupted-change block and saves this engine as off, so it will not auto-start. It does not start or stop any engine. You may need to restart the computer.", cmd)
}

func (v *enginesView) confirmIntentReset() {
	if !v.canResetIntent() {
		return
	}
	generation := v.recoveryGeneration
	cmd := callWithTimeout(v.client, "engine:reset-intent", map[string]string{}, lifecycleOpTimeout, func(msg *rpc.Message, err error) tea.Msg {
		var reply struct {
			Message string `json:"message"`
		}
		if err == nil {
			err = decodeParams(msg.Result, &reply)
		}
		return engineRecoveryReplyMsg{generation: generation, action: "reset on/off choices", message: reply.Message, err: err}
	})
	v.confirm = newConfirm("Reset engine on/off choices?", "This forgets the saved on/off startup choices for all four engines. It starts or stops nothing, needs no computer restart, and does not delete models or settings.", cmd)
}

func (v *enginesView) applyRecoveryReply(msg engineRecoveryReplyMsg) tea.Cmd {
	if v.target != "" || msg.generation != v.recoveryGeneration {
		return nil
	}
	if msg.err != nil {
		v.status = fmt.Sprintf("%s failed: %s", msg.action, msg.err)
	} else {
		v.status = msg.message
		if msg.engine != "" && msg.status.Engine == msg.engine {
			v.merge(msg.status)
		}
	}
	return v.loadIntentStatusCmd()
}

func (v *enginesView) refreshAfterStopError(engine string) tea.Cmd {
	generation, stateGen := v.loadGeneration, v.stateGen[engine]
	return call(v.client, "engine:status", map[string]string{"engine": engine}, func(msg *rpc.Message, err error) tea.Msg {
		var status engineStatus
		if err != nil || decodeParams(msg.Result, &status) != nil || status.Engine != engine {
			return nil
		}
		return engineStatusRefreshMsg{loadGeneration: generation, stateGen: stateGen, status: status}
	})
}
