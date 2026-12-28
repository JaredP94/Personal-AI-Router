// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"errors"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/key"
)

func engineOffersKey(v *enginesView, k string) bool {
	for _, binding := range v.Help() {
		if key.Matches(engineKey(k), binding) {
			return true
		}
	}
	return false
}

func TestEngineRecoveryRepair(t *testing.T) {
	v, c := engineWire(t)
	e := engineStatus{Engine: "lmstudio", Blocked: true, BlockReason: "Wait for restart.", RecoveryAction: "restart_computer"}
	v.merge(e)
	if !strings.Contains(v.View(), e.BlockReason) {
		t.Fatalf("missing block reason: %s", v.View())
	}
	if engineOffersKey(v, "R") || v.Update(engineKey("R")) != nil || v.CapturingInput() {
		t.Fatal("repair offered for a non-repair block")
	}
	e.RecoveryAction = "repair"
	v.merge(e)
	v.target = "peer-uuid"
	if engineOffersKey(v, "R") || v.Update(engineKey("R")) != nil || v.CapturingInput() {
		t.Fatal("repair offered on peer")
	}
	v.target = ""
	if !engineOffersKey(v, "R") || v.Update(engineKey("R")) != nil || !v.CapturingInput() {
		t.Fatal("repair did not require confirmation")
	}
	if v.Update(engineKey("n")) != nil || v.CapturingInput() {
		t.Fatal("cancel submitted repair")
	}
	v.Update(engineKey("R"))
	msg := engineRequest(t, v.Update(engineKey("y")), c, "engine:repair", `{"engine":"lmstudio"}`, `{"engine":"lmstudio","outcome":"done","message":"Repaired.","status":{"engine":"lmstudio","installed":true}}`)
	refresh := v.Update(msg)
	if got := v.byName[e.Engine]; got.Blocked || !got.Installed || v.status != "Repaired." {
		t.Fatalf("repair reply was not applied: %+v, %s", got, v.status)
	}
	v.Update(engineRequest(t, refresh, c, "engine:intent-status", `{}`, `{"state":"ok","can_reset":false}`))
}

func TestEngineRecoveryResetIntent(t *testing.T) {
	v, c := engineWire(t)
	for _, state := range []string{"unsafe", "ok"} {
		v.Update(engineRequest(t, v.loadIntentStatusCmd(), c, "engine:intent-status", `{}`, `{"state":"`+state+`","can_reset":false,"message":"Intent message."}`))
		if engineOffersKey(v, "Z") || v.Update(engineKey("Z")) != nil || v.CapturingInput() {
			t.Fatalf("unexpected reset for %s intent", state)
		}
		if strings.Contains(v.View(), "Intent message.") != (state != "ok") {
			t.Fatalf("unexpected intent message visibility for %s", state)
		}
	}
	v.Update(engineRequest(t, v.loadIntentStatusCmd(), c, "engine:intent-status", `{}`, `{"state":"damaged","can_reset":true,"message":"Damaged."}`))
	if !strings.Contains(v.View(), "Press Z") {
		t.Fatal("missing reset hint for damaged choices")
	}
	v.target = "peer-uuid"
	if engineOffersKey(v, "Z") || v.Update(engineKey("Z")) != nil || v.CapturingInput() {
		t.Fatal("intent reset offered on peer")
	}
	v.target = ""
	if !engineOffersKey(v, "Z") || v.Update(engineKey("Z")) != nil || !v.CapturingInput() {
		t.Fatal("reset did not require confirmation")
	}
	msg := engineRequest(t, v.Update(engineKey("y")), c, "engine:reset-intent", `{}`, `{"reset":true,"message":"Choices reset."}`)
	v.Update(engineRequest(t, v.Update(msg), c, "engine:intent-status", `{}`, `{"state":"ok","can_reset":false}`))
	if v.status != "Choices reset." || engineOffersKey(v, "Z") {
		t.Fatal("reset receipt or refreshed intent status missing")
	}
}

func TestEngineIntentStatusUnavailableOnOlderBroker(t *testing.T) {
	v, c := engineWire(t)
	v.intentStatus = engineIntentStatus{State: "damaged", CanReset: true, Message: "Stale damage report."}
	v.status = "Existing engine result."
	v.Update(engineErrorReply(t, v.loadIntentStatusCmd(), c, "engine:intent-status", `{}`, "method not found"))
	if engineOffersKey(v, "Z") || strings.Contains(v.View(), "Stale damage report.") || v.status != "Existing engine result." {
		t.Fatalf("unavailable intent status affected engine controls or operation status: %s", v.View())
	}
}

func TestLocalStopFailureRefreshKeepsError(t *testing.T) {
	v, c := engineWire(t)
	v.merge(engineStatus{Engine: "lmstudio", Running: true})
	refresh := v.Update(engineOpMsg{what: "stop", engine: "lmstudio", err: errors.New("intent write failed")})
	v.Update(engineRequest(t, refresh, c, "engine:status", `{"engine":"lmstudio"}`, `{"engine":"lmstudio","running":false,"blocked":true}`))
	if got := v.byName["lmstudio"]; got.Running || !got.Blocked {
		t.Fatalf("stop refresh not applied: %+v", got)
	}
	if !strings.Contains(v.status, "intent write failed") {
		t.Fatalf("stop error lost: %s", v.status)
	}
}
