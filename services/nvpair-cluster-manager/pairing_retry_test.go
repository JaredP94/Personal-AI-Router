// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the actual HTTP envelope, including how a pre-retry peer ignores
// the new fields. Do not include any message or invitation contents in failures.
func retryRequest(m *Manager, id, exchange string, msg []byte) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{
		"phase": "completion", "inviteId": id, "completionId": exchange,
		"msg": base64.StdEncoding.EncodeToString(msg),
	})
	w := httptest.NewRecorder()
	m.handlePairing(w, httptest.NewRequest(http.MethodPost, pairingPath, bytes.NewReader(body)))
	return w
}

func checkRetryCount(t *testing.T, m *Manager, id string, want int) {
	t.Helper()
	inv, ok := m.getInvite(id)
	if !ok || inv.State != inviteStatePending || inv.Reason != "" || inv.RespondedAt != nil {
		t.Fatal("expected the original invitation to remain pending")
	}
	body, err := json.Marshal(inv)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(body, &fields) != nil {
		t.Fatal("unexpected invitation encoding")
	}
	if want == 0 {
		if _, present := fields["attemptsRemaining"]; present {
			t.Fatal("unexpected initial count")
		}
		return
	}
	var n int
	if json.Unmarshal(fields["attemptsRemaining"], &n) != nil || n != want {
		t.Fatalf("want pending invitation count %d", want)
	}
}

func TestRetryJoinerOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		correctLast bool
		state       InviteState
		reason      string
	}{
		{"correction", true, inviteStatePaired, ""},
		{"exhaustion", false, inviteStateFailed, "pin-attempts-exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inviter, sent := listeningInviter(t)
			joiner := testManagerAt(t, t.TempDir(), 14995)
			received := captureNotifications(t, joiner)
			endpoint := newJoinerEndpoint(t, joiner, false, false)
			f := inviteVia(t, inviter, sent, "31", endpoint.addr)
			if f.state != inviteStatePending || len(f.pin) != 6 {
				t.Fatal("expected pending invitation")
			}
			if _, ok := acceptVia(t, joiner, received, "32", f.inviteID, "bad"); ok {
				t.Fatal("unexpected acceptance of malformed input")
			}
			checkRetryCount(t, joiner, f.inviteID, 0)
			for _, frame := range decodedFrames(t, received) {
				if frame.ID != nil && string(*frame.ID) == "32" && (frame.Error == nil || frame.Error.Code != -32602) {
					t.Fatal("expected invalid params for malformed input")
				}
			}
			wrong := string('0'+(f.pin[0]-'0'+1)%10) + f.pin[1:]
			for i, id := range []string{"33", "34"} {
				if state, ok := acceptVia(t, joiner, received, id, f.inviteID, wrong); !ok || state != inviteStatePending {
					t.Fatalf("want pending response to wrong submission %d", i+1)
				}
				for _, m := range []*Manager{inviter, joiner} {
					checkRetryCount(t, m, f.inviteID, 2-i)
				}
				// A late Initial message must not consume authorization to correct.
				joiner.handlePairingInitial(httptest.NewRecorder(), &pairingEnvelope{InviteID: f.inviteID}, []byte(`{"Type":1}`), "127.0.0.1")
			}
			last := wrong
			if tc.correctLast {
				last = f.pin
			}
			if state, ok := acceptVia(t, joiner, received, "35", f.inviteID, last); !ok || state != tc.state {
				t.Fatal("unexpected third submission outcome")
			}
			for _, m := range []*Manager{inviter, joiner} {
				inv, ok := m.getInvite(f.inviteID)
				if !ok || inv.State != tc.state || inv.Reason != tc.reason {
					t.Fatal("unexpected terminal disposition")
				}
				body, _ := json.Marshal(inv)
				if bytes.Contains(body, []byte(`"attemptsRemaining"`)) || (len(m.trust.List()) == 1) != tc.correctLast {
					t.Fatal("terminal count or trust mismatch")
				}
			}
			if tc.correctLast {
				checkReloadedCorrection(t, inviter, joiner)
				checkReloadedCorrection(t, joiner, inviter)
			}
		})
	}
}

func TestRetryReplyBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantReason string
		wantCount  int
		wantSends  int32
	}{
		{"older inviter", "incorrect-pin", 0, 1},
		{"lost before check", "", 0, 1},
		{"lost rejection", "", 2, 1},
		{"stale rejection", "", 2, 1},
		{"lost success", "", 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inviter, joiner, _ := newTerminalOutcomeFixture(t)
			const id = "reply-boundaries"
			peer, pin := prepareWaitingTerminalCompletion(t, inviter, joiner, id)
			var sends atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var env pairingEnvelope
				if json.NewDecoder(r.Body).Decode(&env) != nil {
					t.Error("unexpected fixture envelope")
					return
				}
				if env.Phase != "completion" {
					// Drop terminal signals independently of completion delivery.
					respondPairing(w, nil)
					return
				}
				msg, err := base64.StdEncoding.DecodeString(env.Msg)
				if err != nil {
					t.Error("unexpected fixture encoding")
					return
				}
				var wire struct{ Type int }
				_ = json.Unmarshal(msg, &wire)
				final := wire.Type == 5 && tc.name != "lost success" || wire.Type == 6
				if final {
					sends.Add(1)
					if tc.name == "lost before check" {
						loseConnection(w)
						return
					}
				}
				if tc.name == "older inviter" {
					env.CompletionID = ""
				}
				rec := httptest.NewRecorder()
				inviter.handlePairingCompletion(rec, &env, msg, "127.0.0.1")
				if final && (tc.name == "lost rejection" || tc.name == "lost success") {
					loseConnection(w)
					return
				}
				if final && tc.name == "stale rejection" {
					var reply pairingEnvelope
					_ = json.Unmarshal(rec.Body.Bytes(), &reply)
					reply.CompletionID = "different-exchange"
					_ = json.NewEncoder(w).Encode(reply)
					return
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
			}))
			t.Cleanup(server.Close)
			sess := &pairingSession{inviteID: id, role: roleJoiner, peer: peer, addr: server.Listener.Addr().String()}
			joiner.putSession(sess)
			joiner.putInvite(&Invite{InviteID: id, State: inviteStatePending, CreatedAt: time.Now().UnixMilli()})
			capture := captureNotifications(t, joiner)
			if tc.name != "lost success" {
				pin = string('0'+(pin[0]-'0'+1)%10) + pin[1:]
			}
			if state, ok := acceptVia(t, joiner, capture, "80", id, pin); !ok || state != inviteStateFailed {
				t.Fatal("expected failed joiner outcome")
			}
			inv, _ := joiner.getInvite(id)
			if inv.Reason != tc.wantReason || sends.Load() != tc.wantSends {
				t.Fatalf("unexpected disposition or send count (%d)", sends.Load())
			}
			switch tc.name {
			case "older inviter":
				inv, _ := inviter.getInvite(id)
				if inv.State != inviteStateFailed || inv.Reason != "incorrect-pin" {
					t.Fatal("expected first-error close")
				}
			case "lost success":
				inv, _ := inviter.getInvite(id)
				if inv.State != inviteStatePaired || len(inviter.trust.List()) != 1 {
					t.Fatal("expected durable admission to survive lost success")
				}
			default:
				checkRetryCount(t, inviter, id, tc.wantCount)
			}
		})
	}
}

func TestRetryFinalMessageAndTermination(t *testing.T) {
	for _, state := range []InviteState{inviteStateDeclined, inviteStateCanceled, inviteStateExpired} {
		t.Run(string(state), func(t *testing.T) {
			inviter, joiner, _ := newTerminalOutcomeFixture(t)
			const id = "final-rejection"
			peer, pin := prepareWaitingTerminalCompletion(t, inviter, joiner, id)
			exchange, err := newUUIDv4()
			if err != nil || peer.OOBInputNoob(noobFromPIN(pin)) != nil {
				t.Fatal("could not prepare final completion")
			}
			var msg []byte
			for range 3 {
				w := retryRequest(inviter, id, exchange, msg)
				out, err := peer.Receive(terminalResponseBlob(t, w))
				if err != nil || out.Done || out.Err != nil || len(out.Send) == 0 {
					t.Fatal("unexpected end before final message")
				}
				msg = out.Send
			}
			final := corruptFixtureAuthenticator(t, msg)
			first := retryRequest(inviter, id, exchange, final)
			expectTerminalStatus(t, first, http.StatusOK)
			for range 2 {
				replay := retryRequest(inviter, id, exchange, final)
				if replay.Code != http.StatusOK || !bytes.Equal(replay.Body.Bytes(), first.Body.Bytes()) {
					t.Fatal("duplicate final message was not answered from the rejection cache")
				}
			}
			expectTerminalStatus(t, retryRequest(inviter, id, exchange, msg), http.StatusConflict)
			checkRetryCount(t, inviter, id, 2)
			// A second pending invitation owns its own budget and deadline.
			prepareWaitingTerminalCompletion(t, inviter, joiner, "sibling")
			inv, _ := inviter.getInvite(id)
			switch state {
			case inviteStateDeclined:
				inviter.handlePairingDecline(httptest.NewRecorder(), &pairingEnvelope{InviteID: id})
			case inviteStateCanceled:
				terminalOutcomeCase{inviter: inviter, id: id}.cancel(t)
			case inviteStateExpired:
				sibling, _ := inviter.getInvite("sibling")
				sibling.CreatedAt = inv.CreatedAt + 1000
				inviter.putInvite(sibling)
				inviter.expirePendingInvites(time.UnixMilli(inv.CreatedAt).Add(inviteTTL))
			}
			expectTerminalStatus(t, retryRequest(inviter, id, exchange, final), http.StatusConflict)
			closed, ok := inviter.getInvite(id)
			if !ok || closed.State != state || closed.AttemptsRemaining != 0 {
				t.Fatal("terminal outcome lost or retained pending count")
			}
			checkRetryCount(t, inviter, "sibling", 0)
		})
	}
}

func TestRetryRejectionReplay(t *testing.T) {
	inviter, joiner, frames := newTerminalOutcomeFixture(t)
	const id = "retry-replay"
	peer, pin := prepareWaitingTerminalCompletion(t, inviter, joiner, id)
	wrong := noobFromPIN(pin)
	wrong[0] ^= 1
	if err := peer.OOBInputNoob(wrong); err != nil {
		t.Fatal("could not prepare fixture input")
	}
	checkRetryCount(t, inviter, id, 0)
	initial, _ := inviter.getInvite(id)
	var previous string
	var last []byte
	for _, remaining := range []int{2, 1, 0} {
		exchange, err := newUUIDv4()
		if err != nil {
			t.Fatal("could not allocate exchange")
		}
		// Reuse the same input deliberately. Only a new submission, not a
		// retransmission, should cost an attempt even with identical digits.
		var msg []byte
		for range 2 {
			w := retryRequest(inviter, id, exchange, msg)
			out, err := peer.Receive(terminalResponseBlob(t, w))
			if err != nil || out.Done || out.Err != nil || len(out.Send) == 0 {
				t.Fatal("unexpected end of completion setup")
			}
			msg = out.Send
		}
		if previous != "" {
			expectTerminalStatus(t, retryRequest(inviter, id, previous, last), http.StatusConflict)
		}
		var w, duplicate *httptest.ResponseRecorder
		runTerminalConcurrently(
			func() { w = retryRequest(inviter, id, exchange, msg) },
			func() { duplicate = retryRequest(inviter, id, exchange, msg) },
		)
		if w.Code == http.StatusConflict {
			w, duplicate = duplicate, w
		}
		var result struct {
			CompletionID string `json:"completionId"`
			Remaining    *int   `json:"attemptsRemaining"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Remaining == nil || *result.Remaining != remaining || result.CompletionID != exchange {
			t.Fatalf("want confirmed rejection with %d attempts remaining", remaining)
		}
		out, err := peer.Receive(terminalResponseBlob(t, w))
		if err != nil || !out.Done || out.Err == nil || out.Success {
			t.Fatal("expected a protocol rejection")
		}
		if remaining == 0 {
			expectTerminalStatus(t, duplicate, http.StatusConflict)
			break
		}
		if duplicate.Code != http.StatusOK || !bytes.Equal(duplicate.Body.Bytes(), w.Body.Bytes()) {
			t.Fatal("duplicate rejection differed from original")
		}
		checkRetryCount(t, inviter, id, remaining)
		inv, _ := inviter.getInvite(id)
		if inv.CreatedAt != initial.CreatedAt || len(inviter.trust.List()) != 0 {
			t.Fatal("retry changed the deadline or admitted a peer")
		}
		previous, last = exchange, msg
	}
	inv, ok := inviter.getInvite(id)
	if !ok || inv.State != inviteStateFailed || inv.Reason != "pin-attempts-exhausted" || inv.RespondedAt == nil {
		t.Fatal("expected terminal exhaustion on the third distinct submission")
	}
	body, _ := json.Marshal(inv)
	if _, live := inviter.getSession(id); live || bytes.Contains(body, []byte(`"attemptsRemaining"`)) || len(inviter.trust.List()) != 0 {
		t.Fatal("terminal exhaustion retained session, count or trust")
	}
	if countTerminalNotifications(t, frames, "cluster:invite-failed", id, inviteStateFailed, "pin-attempts-exhausted") != 1 {
		t.Fatal("expected a single exhaustion notification")
	}
}
