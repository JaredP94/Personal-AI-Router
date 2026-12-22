// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// joinerEndpoint serves a real joiner's pairing path at one address. With
// dropAfterPublish, the reply to the request that made the joiner show an
// invitation is lost once: the joiner processed it, then the connection closes.
// With deadAfterDrop, every later request to this address is lost as well, so a
// cancel sent here is never delivered.
type joinerEndpoint struct {
	joiner           *Manager
	dropAfterPublish bool
	deadAfterDrop    bool
	dropped          atomic.Bool
	cancels          atomic.Int32
	initials         atomic.Int32
	addr             string
}

func newJoinerEndpoint(t *testing.T, joiner *Manager, dropAfterPublish, deadAfterDrop bool) *joinerEndpoint {
	t.Helper()
	e := &joinerEndpoint{joiner: joiner, dropAfterPublish: dropAfterPublish, deadAfterDrop: deadAfterDrop}
	srv := httptest.NewServer(http.HandlerFunc(e.serve))
	t.Cleanup(srv.Close)
	e.addr = strings.TrimPrefix(srv.URL, "http://")
	return e
}

func loseConnection(w http.ResponseWriter) {
	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
		}
	}
}

func (e *joinerEndpoint) serve(w http.ResponseWriter, r *http.Request) {
	if e.deadAfterDrop && e.dropped.Load() {
		loseConnection(w)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	var env pairingEnvelope
	_ = json.Unmarshal(body, &env)
	switch env.Phase {
	case "cancel":
		e.cancels.Add(1)
	case "initial":
		e.initials.Add(1)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	rec := httptest.NewRecorder()
	e.joiner.handlePairing(rec, r)
	if e.dropAfterPublish && env.Phase == "initial" && !e.dropped.Load() {
		if inv, ok := e.joiner.getInvite(env.InviteID); ok && inv.State == inviteStatePending {
			e.dropped.Store(true)
			loseConnection(w)
			return
		}
	}
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

// listeningInviter is an inviter that serves Completion on its own loopback
// port, so a joiner can complete a real pairing against it.
func listeningInviter(t *testing.T) (*Manager, *terminalNotificationCapture) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("P2-ASSERT: could not listen on loopback")
	}
	_, port := splitAddr(ln.Addr().String(), 0)
	m := newTestManagerPort(t, port)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(m.handlePairing))
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	m.addSelfMember()
	return m, captureNotifications(t, m)
}

type inviteOutcome struct {
	inviteID string
	state    InviteState
	pin      string
}

// inviteVia runs the real invite path over endpoints, bounded, and returns
// the invite-node result answered to request id.
func inviteVia(t *testing.T, m *Manager, capture *terminalNotificationCapture, id string, endpoints ...string) inviteOutcome {
	t.Helper()
	raw := json.RawMessage(id)
	done := make(chan struct{})
	go func() {
		defer close(done)
		setup, total, cancel := newInviteBudget()
		defer cancel()
		m.inviteAtEndpoints(setup, total, &Message{JSONRPC: "2.0", ID: &raw, Method: "cluster:invite-node"}, nil, frozenAt(endpoints...))
	}()
	awaitWithin(t, done, 30*time.Second, "the invite to finish")
	for _, f := range decodedFrames(t, capture) {
		if f.ID == nil || string(*f.ID) != id {
			continue
		}
		var result struct {
			InviteID string      `json:"inviteId"`
			State    InviteState `json:"state"`
			Pin      string      `json:"pin"`
		}
		if f.Error != nil || json.Unmarshal(f.Result, &result) != nil {
			t.Fatal("P2-ASSERT: invite-node did not answer with a result")
		}
		return inviteOutcome{result.InviteID, result.State, result.Pin}
	}
	t.Fatal("P2-ASSERT: invite-node did not answer")
	return inviteOutcome{}
}

// acceptVia answers an inbound invitation through the joiner's real
// respond-to-invite handler and returns the resulting state.
func acceptVia(t *testing.T, joiner *Manager, capture *terminalNotificationCapture, id, inviteID, pin string) (InviteState, bool) {
	t.Helper()
	raw := json.RawMessage(id)
	params, _ := json.Marshal(map[string]any{"inviteId": inviteID, "accept": true, "pin": pin})
	done := make(chan struct{})
	go func() {
		defer close(done)
		joiner.handleRespondToInvite(&Message{JSONRPC: "2.0", ID: &raw, Method: "cluster:respond-to-invite", Params: params})
	}()
	awaitWithin(t, done, 30*time.Second, "the accept to finish")
	for _, f := range decodedFrames(t, capture) {
		if f.ID == nil || string(*f.ID) != id {
			continue
		}
		if f.Error != nil {
			return "", false
		}
		var result struct {
			State InviteState `json:"state"`
		}
		if json.Unmarshal(f.Result, &result) != nil {
			t.Fatal("P2-ASSERT: respond-to-invite result could not be decoded")
		}
		return result.State, true
	}
	t.Fatal("P2-ASSERT: respond-to-invite did not answer")
	return "", false
}

// expectDismissed checks that a joiner shows nothing usable for inviteID: the
// invitation it showed was dismissed, and no session or provisional member
// remains.
func expectDismissed(t *testing.T, joiner *Manager, capture *terminalNotificationCapture, inviteID string) {
	t.Helper()
	methods := methodsOf(t, decodedFrames(t, capture), inviteID)
	if len(methods) != 2 || methods[0] != "cluster:invite-received" || methods[1] != "cluster:invite-canceled" {
		t.Fatalf("P2-ASSERT: joiner notifications %s, want received then canceled", strings.Join(methods, ","))
	}
	if inv, ok := joiner.getInvite(inviteID); !ok || inv.State != inviteStateCanceled {
		t.Fatal("P2-ASSERT: the joiner kept a usable invitation after a lost reply")
	}
	if _, live := joiner.getSession(inviteID); live {
		t.Fatal("P2-ASSERT: the joiner kept the abandoned session")
	}
	for _, n := range joiner.snapshotNodes() {
		if n.State == statePendingInbound {
			t.Fatal("P2-ASSERT: the joiner kept a provisional member")
		}
	}
}

// completeFresh sends a fresh invitation to the joiner and completes it.
func completeFresh(t *testing.T, inviter *Manager, inviterCapture *terminalNotificationCapture, joiner *Manager, joinerCapture *terminalNotificationCapture, endpoint string) {
	t.Helper()
	fresh := inviteVia(t, inviter, inviterCapture, "52", endpoint)
	if fresh.state != inviteStatePending || fresh.pin == "" {
		t.Fatalf("P2-ASSERT: fresh invitation reported %q", fresh.state)
	}
	if inv, ok := joiner.getInvite(fresh.inviteID); !ok || inv.State != inviteStatePending {
		t.Fatal("P2-ASSERT: the joiner did not show the fresh invitation")
	}
	if state, ok := acceptVia(t, joiner, joinerCapture, "53", fresh.inviteID, fresh.pin); !ok || state != inviteStatePaired {
		t.Fatalf("P2-ASSERT: fresh invitation accept reported %q (ok=%v)", state, ok)
	}
	// The inviter's session then awaits the joiner's authenticated
	// acknowledgment, which this plain-HTTP fixture does not serve.
	eventually(t, promptBound, "the inviter to finish the fresh pairing", func() bool {
		inv, ok := inviter.getInvite(fresh.inviteID)
		return ok && inv.State == inviteStatePaired
	})
}

// Two addresses reach the same joiner. The reply to the request that made the
// joiner show the invitation is lost; a fresh same-ID setup at the second
// address cannot take its place. The invitation ends on both sides, the
// joiner's prompt is dismissed through the existing cancel, and a fresh
// invitation pairs.
func TestLostReplyAfterPublicationEndsBothSides(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deadAfterDrop bool
	}{
		{"cancel reaches the first address", false},
		{"first address is gone", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inviter, inviterCapture := listeningInviter(t)
			joiner := testManagerAt(t, t.TempDir(), 14995)
			joinerCapture := captureNotifications(t, joiner)
			first := newJoinerEndpoint(t, joiner, true, tc.deadAfterDrop)
			second := newJoinerEndpoint(t, joiner, false, false)

			got := inviteVia(t, inviter, inviterCapture, "51", first.addr, second.addr)
			if !first.dropped.Load() {
				t.Fatal("P2-ASSERT: the fixture never lost the publishing reply")
			}
			if got.state != inviteStateFailed || got.pin != "" {
				t.Fatalf("P2-ASSERT: invite-node reported %q (pin shown=%v), want failed", got.state, got.pin != "")
			}
			if inv, ok := inviter.getInvite(got.inviteID); !ok || inv.State != inviteStateFailed || inv.Pin != nil {
				t.Fatal("P2-ASSERT: inviter invitation not failed without a PIN")
			}
			if _, live := inviter.getSession(got.inviteID); live {
				t.Fatal("P2-ASSERT: inviter kept a session for the failed invitation")
			}
			if first.cancels.Load()+second.cancels.Load() == 0 {
				t.Fatal("P2-ASSERT: no cancel was sent for the abandoned attempt")
			}
			expectDismissed(t, joiner, joinerCapture, got.inviteID)
			completeFresh(t, inviter, inviterCapture, joiner, joinerCapture, second.addr)
		})
	}
}

// The first address refuses the connection, so nothing reached any joiner:
// the walk falls back to the next address, which completes, and nobody is sent
// a cancel.
func TestReachabilityFallbackCompletesWithoutDismissal(t *testing.T) {
	inviter, inviterCapture := listeningInviter(t)
	joiner := testManagerAt(t, t.TempDir(), 14994)
	joinerCapture := captureNotifications(t, joiner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("P2-ASSERT: could not reserve a loopback port")
	}
	closed := ln.Addr().String()
	_ = ln.Close()
	reachable := newJoinerEndpoint(t, joiner, false, false)

	got := inviteVia(t, inviter, inviterCapture, "51", closed, reachable.addr)
	if got.state != inviteStatePending || got.pin == "" {
		t.Fatalf("P2-ASSERT: fallback invitation reported %q", got.state)
	}
	if reachable.cancels.Load() != 0 {
		t.Fatal("P2-ASSERT: a cancel was sent although nothing reached the first address")
	}
	if methods := methodsOf(t, decodedFrames(t, joinerCapture), got.inviteID); len(methods) != 1 || methods[0] != "cluster:invite-received" {
		t.Fatalf("P2-ASSERT: joiner notifications %s, want one received", strings.Join(methods, ","))
	}
	if state, ok := acceptVia(t, joiner, joinerCapture, "53", got.inviteID, got.pin); !ok || state != inviteStatePaired {
		t.Fatalf("P2-ASSERT: fallback accept reported %q (ok=%v)", state, ok)
	}
	eventually(t, promptBound, "the inviter to finish pairing", func() bool {
		inv, ok := inviter.getInvite(got.inviteID)
		return ok && inv.State == inviteStatePaired
	})
}

// The first address reaches one joiner, which shows the invitation before its
// reply is lost; the second reaches a different joiner. The invite ID is not
// set up again at the second address: the invitation ends, the first joiner's
// prompt is dismissed, the second joiner receives only a cancel for an ID it
// never held, and a fresh invitation pairs with it. Old-ID traffic delayed in
// the network cannot disturb that pairing.
func TestLostReplyAtOneJoinerCannotDisturbAnother(t *testing.T) {
	inviter, inviterCapture := listeningInviter(t)
	stale := testManagerAt(t, t.TempDir(), 14993)
	staleCapture := captureNotifications(t, stale)
	valid := testManagerAt(t, t.TempDir(), 14992)
	validCapture := captureNotifications(t, valid)
	first := newJoinerEndpoint(t, stale, true, false)
	second := newJoinerEndpoint(t, valid, false, false)

	got := inviteVia(t, inviter, inviterCapture, "51", first.addr, second.addr)
	if !first.dropped.Load() {
		t.Fatal("P2-ASSERT: the fixture never lost the publishing reply")
	}
	if got.state != inviteStateFailed || got.pin != "" {
		t.Fatalf("P2-ASSERT: invite-node reported %q (pin shown=%v), want failed", got.state, got.pin != "")
	}
	expectDismissed(t, stale, staleCapture, got.inviteID)
	if state, ok := acceptVia(t, stale, staleCapture, "54", got.inviteID, "000000"); ok || state == inviteStatePaired {
		t.Fatal("P2-ASSERT: the dismissed joiner could still answer the invitation")
	}
	if second.initials.Load() != 0 {
		t.Fatal("P2-ASSERT: the invite ID was set up again at another address")
	}
	if second.cancels.Load() != 1 {
		t.Fatal("P2-ASSERT: the untried address was not sent the dismissal")
	}
	_, recorded := valid.getInvite(got.inviteID)
	_, live := valid.getSession(got.inviteID)
	if recorded || live || len(methodsOf(t, decodedFrames(t, validCapture), got.inviteID)) != 0 {
		t.Fatal("P2-ASSERT: the other joiner kept state for the abandoned invite ID")
	}

	completeFresh(t, inviter, inviterCapture, valid, validCapture, second.addr)

	// Delayed old-ID traffic reaches the paired joiner: a first setup request
	// and a cancel. Neither records, shows or disturbs anything.
	for _, env := range []pairingEnvelope{
		{InviteID: got.inviteID, Phase: "initial", Msg: base64.StdEncoding.EncodeToString([]byte(`{"Type":1}`))},
		{InviteID: got.inviteID, Phase: "cancel"},
	} {
		body, _ := json.Marshal(env)
		valid.handlePairing(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, pairingPath, bytes.NewReader(body)))
	}
	if _, recorded := valid.getInvite(got.inviteID); recorded {
		t.Fatal("P2-ASSERT: delayed old-ID traffic recorded an outcome on the paired joiner")
	}
	if _, live := valid.getSession(got.inviteID); live || len(methodsOf(t, decodedFrames(t, validCapture), got.inviteID)) != 0 {
		t.Fatal("P2-ASSERT: delayed old-ID traffic disturbed the paired joiner")
	}
	if cid, _ := valid.clusterIdentity(); cid == "" {
		t.Fatal("P2-ASSERT: delayed old-ID traffic undid the fresh pairing")
	}
}
