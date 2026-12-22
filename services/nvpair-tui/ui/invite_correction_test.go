// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"fmt"
	"strings"
	"testing"

	"nvpair-tui/rpc"

	tea "github.com/charmbracelet/bubbletea"
)

const correctionInvite = "inv-correction"

func correctionFixture(t *testing.T) (*clusterView, *inviteWire) {
	w := newInviteWire(t)
	v := newClusterView(w.client)
	v.SetSize(120, 24)
	deliver(v, inviteNotice("cluster:invite-received", correctionInvite, "pending", ""))
	return v, w
}

func startCorrection(t *testing.T, v *clusterView, w *inviteWire) *inviteCall {
	t.Helper()
	enterClusterPIN(v, outcomePinA)
	return w.start(t, v.Update(enterInviteKey), "cluster:respond-to-invite",
		fmt.Sprintf(`{"inviteId":%q,"accept":true,"pin":%q}`, correctionInvite, outcomePinA))
}

func TestCorrectionUsesReportedRemainingAttempts(t *testing.T) {
	v, w := correctionFixture(t)
	for _, step := range []struct {
		result, count string
	}{
		{`{"inviteId":"inv-correction","state":"pending","attemptsRemaining":2}`, "2 attempts remaining"},
		{`{"inviteId":"inv-correction","state":"pending","attemptsRemaining":1}`, "1 attempt remaining"},
		{`{"inviteId":"inv-correction","state":"pending"}`, ""},
	} {
		call := startCorrection(t, v, w) // each submission is explicit, including repeated digits
		if v.input.Value() != "" || v.CapturingInput() || v.Update(engineKey("a")) != nil || v.Update(engineKey("d")) != nil {
			t.Fatal("submission retained input or allowed overlapping response to the same invite")
		}
		deliver(v, w.respond(t, call, step.result))
		view := v.View()
		if v.pending == nil || v.pending.InviteID != correctionInvite || v.CapturingInput() || v.input.Value() != "" ||
			!strings.Contains(view, "press a to accept") || strings.Contains(view, outcomePinA) {
			t.Fatal("pending result did not keep the same invite with fresh input")
		}
		if step.count != "" && !strings.Contains(view, step.count) || step.count == "" && strings.Contains(view, "remaining") {
			t.Fatal("remaining attempts did not match the authoritative optional count")
		}
		if strings.Contains(view, "incorrect PIN") != (step.count != "") {
			t.Fatal("reason-free pending result did not distinguish confirmed correction from a plain pending result")
		}
	}
}

func TestCorrectionRejectsMalformedPINLocally(t *testing.T) {
	v, w := correctionFixture(t)
	deliver(v, w.respond(t, startCorrection(t, v, w), `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":2}`))
	for _, malformed := range []string{"", outcomePinA[:5], outcomePinA + "0", "x" + outcomePinA[1:], strings.Repeat("０", 6), " " + outcomePinA} {
		enterClusterPIN(v, malformed)
		if v.Update(enterInviteKey) != nil {
			t.Fatal("malformed input dispatched an RPC")
		}
		if v.pending == nil || v.pending.InviteID != correctionInvite || !strings.Contains(v.View(), "2 attempts remaining") || !strings.Contains(v.View(), "six ASCII digits") {
			t.Fatal("local validation did not preserve the prompt and prior count or show format guidance")
		}
		if v.input.Value() != "" || v.CapturingInput() {
			t.Fatal("invalid submission retained input")
		}
	}
	deliver(v, w.respond(t, startCorrection(t, v, w), `{"inviteId":"inv-correction","state":"paired"}`))
	if v.pending != nil || !strings.Contains(v.View(), "accept invite ok") {
		t.Fatal("explicit valid resubmission did not settle the invite")
	}
}

func TestCorrectionFormatGuidanceBelongsToPrompt(t *testing.T) {
	for _, scenario := range []string{"expiry", "replacement"} {
		t.Run(scenario, func(t *testing.T) {
			v, _ := correctionFixture(t)
			enterClusterPIN(v, outcomePinA[:5])
			if v.Update(enterInviteKey) != nil || !strings.Contains(v.View(), "six ASCII digits") {
				t.Fatal("expected local format guidance")
			}
			if scenario == "expiry" {
				deliver(v, inviteNotice("cluster:invite-expired", correctionInvite, "expired", ""))
				if !strings.Contains(v.View(), "expired") {
					t.Fatal("format guidance masked expiry")
				}
			} else {
				deliver(v, inviteNotice("cluster:invite-received", "inv-new", "pending", ""))
			}
			if strings.Contains(v.View(), "six ASCII digits") {
				t.Fatal("format guidance survived the original invitation")
			}
		})
	}
}

func TestCorrectionTerminalResultsClearPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, result, want string
	}{
		{"exhausted", `{"inviteId":"inv-correction","state":"failed","reason":"pin-attempts-exhausted"}`, "PIN attempts exhausted"},
		{"legacy", `{"inviteId":"inv-correction","state":"failed","reason":"incorrect-pin"}`, "incorrect PIN"},
		{"paired", `{"inviteId":"inv-correction","state":"paired"}`, "accept invite ok"},
		{"declined", `{"inviteId":"inv-correction","state":"declined"}`, "decline invite ok"},
		{"expired", `{"inviteId":"inv-correction","state":"expired"}`, "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, w := correctionFixture(t)
			deliver(v, w.respond(t, startCorrection(t, v, w), `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":2}`))
			var reply *inviteCall
			if tc.name == "declined" {
				reply = w.start(t, v.Update(engineKey("d")), "cluster:respond-to-invite", `{"inviteId":"inv-correction","accept":false}`)
			} else {
				reply = startCorrection(t, v, w)
			}
			deliver(v, w.respond(t, reply, tc.result))
			if view := v.View(); !strings.Contains(view, tc.want) || strings.Contains(view, "remaining") ||
				v.pending != nil || v.CapturingInput() || v.input.Value() != "" {
				t.Fatal("terminal result did not clear correction state and show its outcome")
			}
		})
	}
}

func TestCorrectionIgnoresLatePendingResponse(t *testing.T) {
	for _, scenario := range []string{"replacement", "expiry", "epoch", "disconnect"} {
		t.Run(scenario, func(t *testing.T) {
			v, w := correctionFixture(t)
			call := startCorrection(t, v, w)
			switch scenario {
			case "replacement":
				deliver(v, inviteNotice("cluster:invite-received", "inv-new", "pending", ""))
				enterClusterPIN(v, outcomePinB)
				if v.Update(enterInviteKey) != nil || v.input.Value() != outcomePinB {
					t.Fatal("another invite could submit while a response was in flight")
				}
			case "expiry":
				deliver(v, inviteNotice("cluster:invite-expired", correctionInvite, "expired", ""))
			case "epoch":
				deliver(v, epochChangedMsg{})
			case "disconnect":
				m := New(w.client, nil, []View{v})
				_, _ = m.Update(DisconnectedMsg{})
			}
			deliver(v, w.respond(t, call, `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":2}`))
			if strings.Contains(v.View(), "remaining") {
				t.Fatal("late response restored correction state")
			}
			if scenario == "replacement" {
				if v.pending == nil || v.pending.InviteID != "inv-new" || v.input.Value() != outcomePinB || strings.Contains(v.View(), "incorrect PIN") {
					t.Fatal("late response replaced the new invite or its input")
				}
			} else if v.pending != nil || v.CapturingInput() || v.input.Value() != "" {
				t.Fatal("teardown retained transient state")
			}
		})
	}
}

func TestCorrectionExpiryDoesNotOverlapResponses(t *testing.T) {
	v, w := correctionFixture(t)
	call := startCorrection(t, v, w)
	deliver(v, inviteNotice("cluster:invite-expired", correctionInvite, "expired", ""))
	deliver(v, inviteNotice("cluster:invite-received", "inv-new", "pending", ""))
	if v.Update(engineKey("d")) != nil {
		t.Fatal("expiry allowed a second response before the first returned")
	}
	deliver(v, w.respond(t, call, `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":2}`))
	deliver(v, w.request(t, v.Update(engineKey("d")), "cluster:respond-to-invite", `{"inviteId":"inv-new","accept":false}`,
		`{"inviteId":"inv-new","state":"declined"}`))
	if v.pending != nil || !strings.Contains(v.View(), "decline invite ok") {
		t.Fatal("expired response did not release the submission gate")
	}
}

func TestCorrectionSubmissionInvalidatesRemountSnapshot(t *testing.T) {
	v, w := correctionFixture(t)
	read := w.start(t, v.refreshInvite(), "cluster:invite-status", `{"inviteId":"inv-correction"}`)
	response := startCorrection(t, v, w)
	deliver(v, w.respond(t, response, `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":1}`))
	deliver(v, w.respond(t, read, `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":2}`))
	if !strings.Contains(v.View(), "1 attempt remaining") || strings.Contains(v.View(), "2 attempts remaining") {
		t.Fatal("pre-submission snapshot overwrote the more recent count")
	}
}

func TestCorrectionTransientFailureKeepsInviteForRefresh(t *testing.T) {
	v, w := correctionFixture(t)
	deliver(v, w.respond(t, startCorrection(t, v, w), `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":2}`))
	deliver(v, w.reply(t, startCorrection(t, v, w), rpc.Message{Error: &rpc.RPCError{Code: -32000, Message: "unavailable"}}))
	if !strings.Contains(v.View(), "accept invite failed") || !strings.Contains(v.View(), "press a to accept") ||
		strings.Contains(v.View(), "remaining") || v.input.Value() != "" {
		t.Fatal("transient failure lost prompt or retained stale count or input")
	}
	deliver(v, w.request(t, v.refreshInvite(), "cluster:invite-status", `{"inviteId":"inv-correction"}`,
		`{"inviteId":"inv-correction","state":"pending","attemptsRemaining":1}`))
	if !strings.Contains(v.View(), "1 attempt remaining") {
		t.Fatal("status refresh did not recover current count")
	}
	deliver(v, w.reply(t, startCorrection(t, v, w), rpc.Message{Error: &rpc.RPCError{Code: -32001, Message: "unknown invitation"}}))
	if v.pending != nil || v.refreshInvite() != nil {
		t.Fatal("unknown invite kept a stale prompt")
	}
}

func TestCorrectionRemountRefreshesKnownInvite(t *testing.T) {
	v, w := correctionFixture(t)
	m := New(w.client, nil, []View{v, newNodesView(w.client)})
	deliver(v, w.respond(t, startCorrection(t, v, w), `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":2}`))
	remount := func() *inviteCall {
		t.Helper()
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
		prev, cmd := next.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
		m = prev.(Model)
		return w.start(t, cmd, "cluster:invite-status", `{"inviteId":"inv-correction"}`)
	}
	deliver(v, w.respond(t, remount(), `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":1}`))
	if !strings.Contains(v.View(), "1 attempt remaining") || v.input.Value() != "" {
		t.Fatal("remount did not show current count with no input replay")
	}
	deliver(v, w.respond(t, remount(), `{"inviteId":"inv-correction","state":"pending"}`))
	if v.pending == nil || strings.Contains(v.View(), "remaining") {
		t.Fatal("remount inferred a count omitted from the current snapshot")
	}
	read := remount()
	deliver(v, inviteNotice("cluster:invite-expired", correctionInvite, "expired", ""))
	deliver(v, w.respond(t, read, `{"inviteId":"inv-correction","state":"pending","attemptsRemaining":1}`))
	if v.pending != nil || strings.Contains(v.View(), "remaining") {
		t.Fatal("stale remount snapshot resurrected expired invite")
	}
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if _, cmd := next.Update(tea.KeyMsg{Type: tea.KeyShiftTab}); cmd != nil {
		t.Fatal("remount queried without a known pending invite")
	}
}
