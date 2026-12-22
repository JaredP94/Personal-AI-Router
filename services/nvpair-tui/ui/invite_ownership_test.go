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

func TestInviteDispatchRetiresVisiblePIN(t *testing.T) {
	for _, s := range outboundScreens() {
		t.Run(s.name, func(t *testing.T) {
			v, w := screenWire(t, s)
			deliver(v, s.invite(t, v, w, pendingResult("inv-first", outcomePinA)))
			if !strings.Contains(v.View(), outcomePinA) {
				t.Fatal("fixture initial PIN not shown")
			}
			next := w.start(t, s.start(v), "cluster:invite-node", s.params)
			if strings.Contains(v.View(), outcomePinA) {
				t.Fatal("dispatch retained previous PIN")
			}
			deliver(v, inviteNotice("cluster:invite-expired", "inv-first", "expired", ""))
			deliver(v, w.respond(t, next, pendingResult("inv-next", outcomePinB)))
			if !strings.Contains(v.View(), outcomePinB) {
				t.Fatal("next request lost its PIN")
			}
		})
	}
}

func TestLatestInviteRequestOwnsStatus(t *testing.T) {
	for _, s := range outboundScreens() {
		for _, kind := range []string{"old_pending", "old_failed", "old_rejected", "old_rpc_error", "old_transport_error", "old_before_latest", "latest_failed", "latest_transport_error"} {
			t.Run(s.name+"/"+kind, func(t *testing.T) {
				v, w := screenWire(t, s)
				old := w.start(t, s.start(v), "cluster:invite-node", s.params)
				latest := w.start(t, s.start(v), "cluster:invite-node", s.params)
				newResult := pendingResult("inv-latest", outcomePinB)
				if kind == "latest_failed" {
					newResult = `{"inviteId":"inv-latest","state":"failed"}`
				}
				var held tea.Msg
				if kind == "latest_transport_error" {
					held = w.respond(t, old, pendingResult("inv-old", outcomePinA))
					if w.server.Close() != nil {
						t.Fatal("fixture disconnect")
					}
					deliver(v, latest.finish(t))
				}
				if kind != "old_before_latest" {
					if kind != "latest_transport_error" {
						deliver(v, w.respond(t, latest, newResult))
					}
					if kind == "latest_failed" || kind == "latest_transport_error" {
						if !strings.Contains(v.View(), "failed") || strings.Contains(v.View(), "sent") {
							t.Fatal("latest failure not shown")
						}
					} else if !strings.Contains(v.View(), outcomePinB) {
						t.Fatal("latest PIN not shown")
					}
				}
				before := v.View()
				var stale tea.Msg
				switch kind {
				case "old_failed":
					stale = w.respond(t, old, `{"inviteId":"inv-old","state":"canceled"}`)
				case "old_rejected":
					stale = w.respond(t, old, `{"inviteId":"inv-old","state":"rejected","reason":"already-clustered"}`)
				case "old_rpc_error":
					stale = w.reply(t, old, rpc.Message{Error: &rpc.RPCError{Code: -32000, Message: "synthetic refusal"}})
				case "old_transport_error":
					if w.server.Close() != nil {
						t.Fatal("fixture disconnect")
					}
					stale = old.finish(t)
				case "latest_transport_error":
					stale = held
				default:
					stale = w.respond(t, old, pendingResult("inv-old", outcomePinA))
				}
				deliver(v, stale)
				if v.View() != before || strings.Contains(v.View(), outcomePinA) {
					t.Fatal("stale invite result changed status")
				}
				if kind == "old_before_latest" {
					deliver(v, w.respond(t, latest, newResult))
					if !strings.Contains(v.View(), outcomePinB) {
						t.Fatal("latest delayed PIN not shown")
					}
				}
				before = v.View()
				deliver(v, inviteNotice("cluster:invite-declined", "inv-old", "declined", ""))
				if v.View() != before {
					t.Fatal("old terminal event changed latest status")
				}
				deliver(v, inviteNotice("cluster:invite-expired", "inv-latest", "expired", ""))
				if kind == "latest_failed" || kind == "latest_transport_error" {
					if v.View() != before {
						t.Fatal("failed request claimed terminal ownership")
					}
				} else if strings.Contains(v.View(), outcomePinB) || !strings.Contains(v.View(), "expired") {
					t.Fatal("latest PIN lost terminal ownership")
				}
			})
		}
	}
}

func TestPendingInviteConsultsEarlyEnds(t *testing.T) {
	for _, s := range outboundScreens() {
		for _, kind := range []string{"unrelated_burst", "overflow", "untracked_overflow", "unrelated_only"} {
			t.Run(s.name+"/"+kind, func(t *testing.T) {
				v, w := screenWire(t, s)
				result := s.invite(t, v, w, pendingResult("inv-early", outcomePinA))
				end := inviteNotice("cluster:invite-canceled", "inv-early", "canceled", "")
				if kind == "unrelated_burst" || kind == "overflow" {
					deliver(v, end)
				}
				n := 20
				if kind == "overflow" || kind == "untracked_overflow" {
					n = 160
				}
				for i := 0; i < n; i++ {
					if kind == "untracked_overflow" && i == 130 {
						deliver(v, end)
					}
					deliver(v, inviteNotice("cluster:invite-expired", fmt.Sprintf("inv-unrelated-%d", i), "expired", ""))
				}
				deliver(v, result)
				view := v.View()
				switch kind {
				case "unrelated_burst":
					if strings.Contains(view, outcomePinA) || !strings.Contains(view, "canceled") {
						t.Fatal("early terminal resurrected invitation")
					}
				case "overflow", "untracked_overflow":
					if strings.Contains(view, outcomePinA) || strings.Contains(view, "sent") {
						t.Fatal("overflow resurrected invitation")
					}
				case "unrelated_only":
					if !strings.Contains(view, outcomePinA) {
						t.Fatal("unrelated burst blocked pending PIN")
					}
				}
				deliver(v, s.invite(t, v, w, pendingResult("inv-fresh", outcomePinB)))
				if !strings.Contains(v.View(), outcomePinB) {
					t.Fatal("fresh invite did not clear early ledger")
				}
			})
		}
	}
}

func TestInvalidPendingInviteDoesNotClaimStatus(t *testing.T) {
	cases := []struct{ name, result string }{
		{"missing_id", `{"state":"pending","pin":"246810"}`},
		{"missing_pin", `{"inviteId":"inv-bad","state":"pending"}`},
		{"invalid_pin", `{"inviteId":"inv-bad","state":"pending","pin":"not-digits"}`},
		{"invalid_reply", `{"inviteId":"inv-bad","state":"pending","pin":"246810","reason":true}`},
	}
	for _, s := range outboundScreens() {
		for _, tc := range cases {
			t.Run(s.name+"/"+tc.name, func(t *testing.T) {
				v, w := screenWire(t, s)
				deliver(v, s.invite(t, v, w, tc.result))
				view := v.View()
				if !strings.Contains(view, "failed") || strings.Contains(view, "sent") ||
					strings.Contains(view, outcomePinA) || strings.Contains(view, "not-digits") {
					t.Fatal("invalid pending invite shown as sent")
				}
				deliver(v, s.invite(t, v, w, pendingResult("inv-fresh", outcomePinB)))
				if !strings.Contains(v.View(), outcomePinB) {
					t.Fatal("invalid response blocked fresh invite")
				}
			})
		}
	}
}

func TestInviteBroadcastKeepsTabsIndependent(t *testing.T) {
	w := newInviteWire(t)
	screens := outboundScreens()
	var views []View
	for _, s := range screens {
		views = append(views, s.view(w.client))
	}
	m := New(w.client, nil, views)
	pins := []string{outcomePinA, outcomePinB, "424242"}
	ids := []string{"inv-cluster", "inv-nodes", "inv-manual"}
	var results []tea.Msg
	for i, s := range screens {
		results = append(results, s.invite(t, views[i], w, pendingResult(ids[i], pins[i])))
	}
	for _, i := range []int{2, 0, 1} {
		m.broadcast(results[i])
	}
	for i, v := range views {
		for j, pin := range pins {
			if strings.Contains(v.View(), pin) != (i == j) {
				t.Fatal("broadcast crossed PIN ownership")
			}
		}
	}
	m.broadcast(inviteNotice("cluster:invite-expired", ids[1], "expired", ""))
	for i, v := range views {
		if strings.Contains(v.View(), pins[i]) != (i != 1) {
			t.Fatal("broadcast crossed terminal ownership")
		}
	}
}

func manualSaveKey(v View, key string) tea.Cmd {
	v.Update(engineKey(key))
	v.Update(engineKey("save.example"))
	return v.Update(enterInviteKey)
}

func TestManualActionOwnsInviteFlow(t *testing.T) {
	s := outboundScreens()[2]
	for _, kind := range []string{"old_save_success", "old_save_error", "old_engine_save", "new_add", "new_remove", "current_save_error"} {
		t.Run(kind, func(t *testing.T) {
			v, w := screenWire(t, s)
			const addPair = `{"address":"save.example","kind":"pair"}`
			const addEngine = `{"address":"save.example","kind":"engine"}`
			const saved = `{"id":"manual:save.example","kind":"pair"}`
			bad := rpc.Message{Error: &rpc.RPCError{Code: -32000, Message: "synthetic refusal"}}
			switch kind {
			case "old_save_success", "old_save_error", "old_engine_save":
				key, params := "a", addPair
				if kind == "old_engine_save" {
					key, params = "e", addEngine
				}
				old := w.start(t, manualSaveKey(v, key), "node/add", params)
				latest := w.start(t, s.start(v), "cluster:invite-node", s.params)
				if kind != "old_save_success" {
					deliver(v, w.respond(t, latest, pendingResult("inv-latest", outcomePinB)))
				}
				var oldResult tea.Msg
				switch kind {
				case "old_save_error":
					oldResult = w.reply(t, old, bad)
				case "old_engine_save":
					oldResult = w.respond(t, old, `{"id":"manual:save.example","kind":"engine"}`)
				default:
					oldResult = w.respond(t, old, saved)
				}
				before := v.View()
				if cmd := v.Update(oldResult); cmd != nil || v.View() != before {
					t.Fatal("stale manual save took ownership")
				}
				if kind == "old_save_success" {
					deliver(v, w.respond(t, latest, pendingResult("inv-latest", outcomePinB)))
				}
				if !strings.Contains(v.View(), outcomePinB) {
					t.Fatal("manual latest pairing lost PIN")
				}
			case "new_add", "new_remove":
				deliver(v, s.invite(t, v, w, pendingResult("inv-first", outcomePinA)))
				var action *inviteCall
				if kind == "new_add" {
					action = w.start(t, manualSaveKey(v, "a"), "node/add", addPair)
				} else {
					v.Update(engineKey("r"))
					action = w.start(t, v.Update(engineKey("y")), "node/remove", `{"id":"manual:peer.example"}`)
				}
				if strings.Contains(v.View(), outcomePinA) {
					t.Fatal("manual dispatch retained previous PIN")
				}
				deliver(v, w.reply(t, action, bad))
				if view := v.View(); !strings.Contains(view, "failed") || strings.Contains(view, outcomePinA) {
					t.Fatal("manual action failure lost status")
				}
			case "current_save_error":
				action := w.start(t, manualSaveKey(v, "a"), "node/add", addPair)
				cmd := v.Update(w.reply(t, action, bad))
				if cmd != nil || !strings.Contains(v.View(), "failed") {
					t.Fatal("manual failed save started pairing")
				}
			}
		})
	}
}

func enterClusterPIN(v View, pin string) {
	v.Update(engineKey("a"))
	v.Update(engineKey(pin))
}

func TestClusterPINEntryOwnsItsPrompt(t *testing.T) {
	for _, kind := range []string{"replacement", "escape", "terminal", "submission", "unrelated_end"} {
		t.Run(kind, func(t *testing.T) {
			w := newInviteWire(t)
			v := newClusterView(w.client)
			v.SetSize(120, 24)
			deliver(v, inviteNotice("cluster:invite-received", "inv-old", "pending", ""))
			enterClusterPIN(v, outcomePinA)
			if v.input.Value() != outcomePinA || !v.CapturingInput() {
				t.Fatal("fixture PIN entry not active")
			}
			switch kind {
			case "replacement":
				deliver(v, inviteNotice("cluster:invite-received", "inv-new", "pending", ""))
				if cmd := v.Update(enterInviteKey); cmd != nil || v.CapturingInput() || v.input.Value() != "" {
					t.Fatal("replacement retained PIN entry")
				}
				enterClusterPIN(v, outcomePinB)
				deliver(v, w.request(t, v.Update(enterInviteKey), "cluster:respond-to-invite",
					`{"inviteId":"inv-new","accept":true,"pin":"135791"}`, `{"inviteId":"inv-new","state":"paired"}`))
				if !strings.Contains(v.View(), "accept invite ok") || v.input.Value() != "" {
					t.Fatal("fresh PIN submission not settled")
				}
			case "escape":
				v.Update(tea.KeyMsg{Type: tea.KeyEsc})
				if v.CapturingInput() || v.input.Value() != "" || v.pending == nil {
					t.Fatal("escape retained PIN entry")
				}
			case "terminal":
				deliver(v, inviteNotice("cluster:invite-canceled", "inv-old", "canceled", ""))
				if v.CapturingInput() || v.input.Value() != "" || v.pending != nil {
					t.Fatal("terminal event retained PIN entry")
				}
			case "submission":
				cmd := v.Update(enterInviteKey)
				if v.CapturingInput() || v.input.Value() != "" {
					t.Fatal("submission retained PIN entry")
				}
				deliver(v, w.request(t, cmd, "cluster:respond-to-invite", `{"inviteId":"inv-old","accept":true,"pin":"246810"}`,
					`{"inviteId":"inv-old","state":"failed","reason":"incorrect-pin"}`))
				if view := v.View(); !strings.Contains(view, "incorrect PIN") || strings.Contains(view, outcomePinA) {
					t.Fatal("current incorrect PIN not reported safely")
				}
			case "unrelated_end":
				deliver(v, inviteNotice("cluster:invite-expired", "inv-other", "expired", ""))
				if !v.CapturingInput() || v.input.Value() != outcomePinA || v.pending == nil {
					t.Fatal("unrelated terminal event changed PIN entry")
				}
			}
		})
	}
}

func TestClusterResponseOwnsOnlyCurrentStatus(t *testing.T) {
	for _, kind := range []string{"accept_success", "decline_success", "accept_error", "decline_error", "matching_end", "unrelated_end", "new_outbound", "new_inbound", "prompt_survives_outbound"} {
		t.Run(kind, func(t *testing.T) {
			s := outboundScreens()[0]
			v, w := screenWire(t, s)
			const paired = `{"inviteId":"inv-old","state":"paired"}`
			const declined = `{"inviteId":"inv-old","state":"declined"}`
			if kind == "new_inbound" || kind == "prompt_survives_outbound" {
				if kind == "prompt_survives_outbound" {
					deliver(v, inviteNotice("cluster:invite-received", "inv-old", "pending", ""))
				}
				out := s.invite(t, v, w, pendingResult("inv-out", outcomePinB))
				if kind == "new_inbound" {
					deliver(v, inviteNotice("cluster:invite-received", "inv-new", "pending", ""))
					deliver(v, out)
					if view := v.View(); !strings.Contains(view, "press a to accept") || !strings.Contains(view, outcomePinB) {
						t.Fatal("outbound result did not coexist with inbound prompt")
					}
				} else {
					deliver(v, out)
					if view := v.View(); !strings.Contains(view, "press a to accept") || !strings.Contains(view, outcomePinB) {
						t.Fatal("outbound result hid inbound prompt")
					}
					deliver(v, inviteNotice("cluster:invite-expired", "inv-old", "expired", ""))
					if view := v.View(); strings.Contains(view, "press a to accept") || !strings.Contains(view, outcomePinB) {
						t.Fatal("inbound terminal event changed outbound status")
					}
				}
				return
			}
			deliver(v, inviteNotice("cluster:invite-received", "inv-old", "pending", ""))
			var respond tea.Cmd
			params, result := `{"inviteId":"inv-old","accept":true,"pin":"246810"}`, paired
			if strings.HasPrefix(kind, "decline") {
				params, result = `{"inviteId":"inv-old","accept":false}`, declined
				respond = v.Update(engineKey("d"))
			} else {
				enterClusterPIN(v, outcomePinA)
				respond = v.Update(enterInviteKey)
			}
			call := w.start(t, respond, "cluster:respond-to-invite", params)
			switch kind {
			case "matching_end", "unrelated_end":
				id := "inv-old"
				if kind == "unrelated_end" {
					id = "inv-other"
				}
				deliver(v, inviteNotice("cluster:invite-expired", id, "expired", ""))
			case "new_outbound":
				deliver(v, s.invite(t, v, w, pendingResult("inv-out", outcomePinB)))
			default:
				deliver(v, inviteNotice("cluster:invite-received", "inv-new", "pending", ""))
			}
			before := v.View()
			if strings.HasSuffix(kind, "error") {
				deliver(v, w.reply(t, call, rpc.Message{Error: &rpc.RPCError{Code: -32000, Message: "synthetic refusal"}}))
			} else {
				deliver(v, w.respond(t, call, result))
			}
			view := v.View()
			switch kind {
			case "matching_end":
				if !strings.Contains(view, "expired") || strings.Contains(view, " ok") {
					t.Fatal("terminal response overwritten by late result")
				}
			case "unrelated_end":
				if !strings.Contains(view, "accept invite ok") {
					t.Fatal("unrelated terminal event blocked current response")
				}
			case "new_outbound":
				if view != before || !strings.Contains(view, outcomePinB) {
					t.Fatal("stale response changed outbound status")
				}
			default:
				action := "accept invite"
				if strings.HasPrefix(kind, "decline") {
					action = "decline invite"
				}
				want := action + " ok"
				if strings.HasSuffix(kind, "error") {
					want = action + " failed"
				}
				if !strings.Contains(view, want) || !strings.Contains(view, "press a to accept") || strings.Contains(view, outcomePinA) {
					t.Fatal("current response did not coexist with new prompt")
				}
			}
		})
	}
}

func TestClusterPassivePromptKeepsOutboundStatus(t *testing.T) {
	const prompt = "press a to accept"
	s := outboundScreens()[0]
	for _, kind := range []string{"displayed", "inbound_ends_first", "early_end", "failed", "rejected", "rpc_error", "local_supersession"} {
		t.Run(kind, func(t *testing.T) {
			w := newInviteWire(t)
			v := newClusterView(w.client)
			v.SetSize(120, 24)
			arrival := inviteNotice("cluster:invite-received", "inv-in", "pending", "")
			endIn := inviteNotice("cluster:invite-expired", "inv-in", "expired", "")
			endOut := inviteNotice("cluster:invite-canceled", "inv-out", "canceled", "")
			pending := pendingResult("inv-out", outcomePinA)
			if kind == "displayed" || kind == "inbound_ends_first" {
				deliver(v, s.invite(t, v, w, pending))
				deliver(v, arrival)
				if view := v.View(); !strings.Contains(view, prompt) || !strings.Contains(view, outcomePinA) {
					t.Fatal("passive prompt changed displayed outbound status")
				}
				enterClusterPIN(v, outcomePinB)
				if kind == "inbound_ends_first" {
					deliver(v, endIn)
					if view := v.View(); strings.Contains(view, prompt) || !strings.Contains(view, outcomePinA) ||
						strings.Contains(view, outcomePinB) || strings.Contains(view, "expired") || v.CapturingInput() || v.input.Value() != "" {
						t.Fatal("inbound end did not clear only its own prompt and input")
					}
				}
				deliver(v, endOut)
				if view := v.View(); !strings.Contains(view, "invite canceled") || strings.Contains(view, outcomePinA) ||
					strings.Contains(view, prompt) != (kind == "displayed") {
					t.Fatal("outbound end did not retire only its own PIN")
				}
				if kind == "displayed" {
					if !v.CapturingInput() || v.input.Value() != outcomePinB {
						t.Fatal("outbound end changed fresh PIN entry")
					}
					deliver(v, endIn)
					if view := v.View(); strings.Contains(view, prompt) || !strings.Contains(view, "invite canceled") ||
						strings.Contains(view, outcomePinB) || v.CapturingInput() || v.input.Value() != "" {
						t.Fatal("inbound end replaced outbound terminal status or retained input")
					}
				}
				return
			}

			out := w.start(t, s.start(v), "cluster:invite-node", s.params)
			if kind == "early_end" {
				deliver(v, endOut)
			}
			deliver(v, arrival)
			want := "invite failed"
			switch kind {
			case "early_end":
				deliver(v, inviteNotice("cluster:invite-received", "inv-replacement", "pending", ""))
				deliver(v, w.respond(t, out, pending))
				want = "invite canceled"
			case "failed":
				deliver(v, w.respond(t, out, `{"inviteId":"inv-out","state":"failed"}`))
			case "rejected":
				deliver(v, w.respond(t, out, `{"inviteId":"inv-out","state":"rejected","reason":"already-clustered"}`))
				want = "invite rejected"
			case "rpc_error":
				deliver(v, w.reply(t, out, rpc.Message{Error: &rpc.RPCError{Code: -32000, Message: "synthetic refusal"}}))
			case "local_supersession":
				deliver(v, w.request(t, v.Update(engineKey("d")), "cluster:respond-to-invite",
					`{"inviteId":"inv-in","accept":false}`, `{"inviteId":"inv-in","state":"declined"}`))
				deliver(v, w.respond(t, out, pending))
				deliver(v, endOut)
				if view := v.View(); !strings.Contains(view, "decline invite ok") || strings.Contains(view, prompt) || strings.Contains(view, outcomePinA) {
					t.Fatal("explicit decline did not supersede outbound action")
				}
				return
			}
			if view := v.View(); !strings.Contains(view, prompt) || !strings.Contains(view, want) ||
				strings.Contains(view, "invite sent") || strings.Contains(view, outcomePinA) {
				t.Fatal("passive prompt lost delayed outbound outcome")
			}
		})
	}
}

func TestClusterPromptTerminalRespectsStatus(t *testing.T) {
	for _, kind := range []string{"prompt_outcome", "local_validation"} {
		t.Run(kind, func(t *testing.T) {
			v := newClusterView(nil)
			want := "address required"
			if kind == "prompt_outcome" {
				deliver(v, inviteNotice("cluster:invite-received", "inv-first", "pending", ""))
				deliver(v, inviteNotice("cluster:invite-canceled", "inv-first", "canceled", ""))
				want = "invite from Sender canceled"
			} else {
				v.Update(engineKey("i"))
				if v.Update(enterInviteKey) != nil {
					t.Fatal("empty address attempted a request")
				}
			}
			deliver(v, inviteNotice("cluster:invite-received", "inv-second", "pending", ""))
			if view := v.View(); !strings.Contains(view, "press a to accept") || !strings.Contains(view, want) {
				t.Fatal("passive prompt changed previous status")
			}
			deliver(v, inviteNotice("cluster:invite-expired", "inv-second", "expired", ""))
			if kind == "prompt_outcome" {
				want = "invite from Sender expired"
			}
			if view := v.View(); strings.Contains(view, "press a to accept") || !strings.Contains(view, want) ||
				strings.Contains(view, "expired") != (kind == "prompt_outcome") {
				t.Fatal("prompt terminal status was assigned to the wrong owner")
			}
		})
	}
}

func TestClusterResponseKeepsFreshPINEntry(t *testing.T) {
	for _, kind := range []string{"incorrect_pin", "rpc_error", "matching_end"} {
		t.Run(kind, func(t *testing.T) {
			w := newInviteWire(t)
			v := newClusterView(w.client)
			v.SetSize(120, 24)
			deliver(v, inviteNotice("cluster:invite-received", "inv-old", "pending", ""))
			enterClusterPIN(v, outcomePinA)
			old := w.start(t, v.Update(enterInviteKey), "cluster:respond-to-invite",
				fmt.Sprintf(`{"inviteId":"inv-old","accept":true,"pin":%q}`, outcomePinA))
			deliver(v, inviteNotice("cluster:invite-received", "inv-new", "pending", ""))
			if v.CapturingInput() || v.input.Value() != "" || strings.Contains(v.View(), outcomePinA) {
				t.Fatal("submitted PIN survived into replacement prompt")
			}
			enterClusterPIN(v, outcomePinB)
			want := "accept invite failed"
			switch kind {
			case "incorrect_pin":
				deliver(v, w.respond(t, old, `{"inviteId":"inv-old","state":"failed","reason":"incorrect-pin"}`))
				want += " (incorrect PIN)"
			case "rpc_error":
				deliver(v, w.reply(t, old, rpc.Message{Error: &rpc.RPCError{Code: -32000, Message: "synthetic refusal"}}))
			case "matching_end":
				deliver(v, inviteNotice("cluster:invite-expired", "inv-old", "expired", ""))
				deliver(v, w.respond(t, old, `{"inviteId":"inv-old","state":"paired"}`))
				want = "invite expired"
			}
			if v.status != want || !strings.Contains(v.View(), want) {
				t.Fatal("current response outcome lost during fresh entry")
			}
			if view := v.View(); v.pending == nil || v.pending.InviteID != "inv-new" || !v.CapturingInput() ||
				v.input.Value() != outcomePinB || !strings.Contains(view, "press a to accept") || strings.Contains(view, outcomePinA) {
				t.Fatal("earlier response changed fresh prompt or entry")
			}
			deliver(v, w.request(t, v.Update(enterInviteKey), "cluster:respond-to-invite",
				fmt.Sprintf(`{"inviteId":"inv-new","accept":true,"pin":%q}`, outcomePinB), `{"inviteId":"inv-new","state":"paired"}`))
			if view := v.View(); !strings.Contains(view, "accept invite ok") || strings.Contains(view, "press a to accept") ||
				strings.Contains(view, outcomePinA) || strings.Contains(view, outcomePinB) || v.input.Value() != "" {
				t.Fatal("fresh submission did not settle independently")
			}
		})
	}
}

func TestClusterMembershipStatusSurvivesPrompt(t *testing.T) {
	for _, kind := range []string{"remove", "leave"} {
		t.Run(kind, func(t *testing.T) {
			// The confirmation command only writes to this synthetic net.Pipe;
			// neither the fake reply nor the call can reach a membership service.
			w := newInviteWire(t)
			v := newClusterView(w.client)
			v.SetSize(120, 24)
			key, method, params, want := "r", "nodes:remove", `{"nodeUuid":"test-peer"}`, "remove member ok"
			if kind == "leave" {
				key, method, params, want = "L", "cluster:leave", "null", "leave cluster failed"
				deliver(v, clusterIdentityMsg{id: clusterIdentity{NodeUUID: "test-local", ClusterID: "test-cluster"}})
			} else {
				deliver(v, clusterNodesMsg{nodes: []clusterNode{{ID: "member", NodeUUID: "test-peer"}}})
			}
			if v.Update(engineKey(key)) != nil || !v.CapturingInput() {
				t.Fatal("fixture membership confirmation did not gate the command")
			}
			call := w.start(t, v.Update(engineKey("y")), method, params)
			deliver(v, inviteNotice("cluster:invite-received", "inv-in", "pending", ""))
			if kind == "leave" {
				deliver(v, w.reply(t, call, rpc.Message{Error: &rpc.RPCError{Code: -32000, Message: "synthetic refusal"}}))
			} else {
				deliver(v, w.respond(t, call, `{}`))
			}
			if view := v.View(); !strings.Contains(view, want) || !strings.Contains(view, "press a to accept") {
				t.Fatal("passive prompt lost membership outcome")
			}
			deliver(v, inviteNotice("cluster:invite-canceled", "inv-in", "canceled", ""))
			if view := v.View(); !strings.Contains(view, want) || strings.Contains(view, "press a to accept") || strings.Contains(view, "canceled") {
				t.Fatal("prompt end replaced membership outcome")
			}
		})
	}
}
