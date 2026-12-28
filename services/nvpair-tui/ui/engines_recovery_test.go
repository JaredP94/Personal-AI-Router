// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"errors"
	"strings"
	"testing"

	"nvpair-shared/engineinspection"
	"nvpair-tui/rpc"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func engineOffersKey(v *enginesView, k string) bool {
	for _, binding := range v.Help() {
		if key.Matches(engineKey(k), binding) {
			return true
		}
	}
	return false
}

func TestBlockedEngineInstallKeyAndHelp(t *testing.T) {
	for _, tc := range []struct {
		action string
		want   bool
	}{{"repair", false}, {"restart_computer", false}, {"reinstall", true}} {
		t.Run(tc.action, func(t *testing.T) {
			v, c := engineWire(t)
			v.merge(engineStatus{Engine: "ollama", Blocked: true, RecoveryAction: tc.action, Capabilities: engineCapabilities{Install: true}})
			if got := engineOffersKey(v, "i"); got != tc.want {
				t.Errorf("Help offers Install = %t, want %t", got, tc.want)
			}
			cmd := v.Update(engineKey("i"))
			if got := cmd != nil; got != tc.want {
				t.Fatalf("i submits Install = %t, want %t", got, tc.want)
			}
			if tc.want {
				engineRequest(t, cmd, c, "engine:install", `{"engine":"ollama"}`, `{}`)
			}
		})
	}
}

func TestEngineRecoveryTextFitsTerminal(t *testing.T) {
	const width, height = 80, 17
	v := newEnginesView(nil)
	v.SetSize(width, height)
	v.merge(engineStatus{
		Engine: "ollama", Blocked: true, RecoveryAction: "repair",
		BlockReason: "An engine install or uninstall is in progress in another PAIR process, or an earlier change did not finish. Wait if another PAIR window is active; otherwise use Repair before starting it again.",
	})
	assertFits := func(want string) {
		t.Helper()
		view := v.View()
		lines := strings.Split(view, "\n")
		for _, line := range lines {
			if lipgloss.Width(line) > width {
				t.Errorf("line exceeds %d columns: %q", width, line)
			}
		}
		if len(lines) < 3 || len(lines) > height || !strings.Contains(lines[0], "ENGINE") || !strings.Contains(lines[2], "ollama") {
			t.Errorf("engine table will not fit above recovery text: %q", view)
		}
		if !strings.Contains(strings.Join(strings.Fields(view), " "), want) {
			t.Errorf("missing %q in %q", want, view)
		}
	}
	assertFits("otherwise use Repair before starting it again.")
	v.Update(engineKey("R"))
	assertFits("You may need to restart the computer.")
	v.Update(engineKey("n"))
	v.intentStatus = engineIntentStatus{State: "damaged", CanReset: true, Message: strings.Repeat("Intent status needs attention. ", 4) + "Review your choices."}
	v.Update(engineKey("Z"))
	assertFits("needs no computer restart, and does not delete models or settings.")
	assertFits("Review your choices.")
	v.Update(engineKey("n"))
	v.Update(engineRecoveryReplyMsg{message: strings.Repeat("Recovery completed successfully. ", 4) + "Receipt ends here."})
	assertFits("Receipt ends here.")
}

func TestEngineRecoveryKeepsSelectedRowVisible(t *testing.T) {
	v := newEnginesView(nil)
	v.SetSize(80, 24)
	v.inspection.active = true
	var snapshot inspectionSnapshot
	for i, name := range []string{"ollama", "lmstudio", "omlx", "llamacpp"} {
		v.merge(engineStatus{Engine: name})
		snapshot.Entries[i] = engineinspection.Entry{Engine: name, State: "unavailable", Reason: "no bundle"}
	}
	v.inspection.last = &snapshot
	v.merge(engineStatus{
		Engine: "llamacpp", DisplayName: "Selected engine row", Blocked: true, RecoveryAction: "repair",
		BlockReason: "An engine install or uninstall is in progress in another PAIR process, or an earlier change did not finish. Wait if another PAIR window is active; otherwise use Repair before starting it again.",
	})
	v.intentStatus = engineIntentStatus{State: "damaged", CanReset: true, Message: "PAIR could not read the saved engine on/off choices. Reset on/off choices to forget the damaged settings."}
	v.table.SetCursor(3)
	if !strings.Contains(v.View(), "Selected engine row") {
		t.Fatal("selected fourth row was not visible before opening Repair")
	}
	v.Update(engineKey("R"))
	view := v.View()
	if !v.CapturingInput() || v.table.Height() >= 4 {
		t.Fatalf("Repair open: %t, viewport height: %d; expected an open confirmation and fewer than four rows", v.CapturingInput(), v.table.Height())
	}
	if !strings.Contains(view, "Selected engine row") {
		t.Fatalf("Repair hid the selected fourth row: %q", view)
	}
}

func TestEngineRecoveryInvalidatedOnConnectionChange(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  tea.Msg
	}{{"disconnect", DisconnectedMsg{}}, {"epoch change", epochChangedMsg{}}} {
		t.Run(tc.name, func(t *testing.T) {
			v, c := engineWire(t)
			v.merge(engineStatus{Engine: "lmstudio", Blocked: true, RecoveryAction: "repair"})
			oldIntent := v.loadIntentStatusCmd()
			v.Update(engineKey("R"))
			oldRepair := v.Update(engineKey("y"))
			v.Update(engineKey("R"))
			if !v.CapturingInput() {
				t.Fatal("repair confirmation not open before connection change")
			}
			v.Update(tc.msg)
			if v.CapturingInput() || v.Update(engineKey("y")) != nil {
				t.Fatal("repair confirmation survived connection change")
			}
			v.Update(engineRequest(t, oldIntent, c, "engine:intent-status", `{}`, `{"state":"damaged","can_reset":true}`))
			if engineOffersKey(v, "Z") {
				t.Fatal("stale intent reply offered Reset")
			}
			reply := engineRequest(t, oldRepair, c, "engine:repair", `{"engine":"lmstudio"}`, `{"message":"Stale receipt.","status":{"engine":"lmstudio","installed":true}}`)
			if v.Update(reply) != nil || v.status != "" || v.byName["lmstudio"].Installed {
				t.Fatal("stale repair reply modified engine facts or the receipt")
			}
		})
	}
}

func TestStopErrorRefreshRejectsStaleState(t *testing.T) {
	for _, change := range []string{"same engine push", "other engine push", "reload", "epoch change"} {
		t.Run(change, func(t *testing.T) {
			v, c := engineWire(t)
			v.merge(engineStatus{Engine: "lmstudio", Running: true})
			refresh := v.Update(engineOpMsg{what: "stop", engine: "lmstudio", err: errors.New("intent write failed")})
			switch change {
			case "same engine push":
				v.Update(NotificationMsg{Msg: &rpc.Message{Method: "engine:state-changed", Params: []byte(`{"engine":"lmstudio","running":true,"installed":true}`)}})
			case "other engine push":
				v.Update(NotificationMsg{Msg: &rpc.Message{Method: "engine:state-changed", Params: []byte(`{"engine":"ollama","running":true}`)}})
			case "reload":
				v.loadCommands()
			case "epoch change":
				v.Update(epochChangedMsg{})
			}
			v.Update(engineRequest(t, refresh, c, "engine:status", `{"engine":"lmstudio"}`, `{"engine":"lmstudio","running":false}`))
			if got, want := v.byName["lmstudio"].Running, change != "other engine push"; got != want {
				t.Fatalf("running = %t, want %t", got, want)
			}
		})
	}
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
