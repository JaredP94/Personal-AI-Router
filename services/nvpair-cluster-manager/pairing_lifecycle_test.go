// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// decodedFrames returns every frame a capture holds. Anything other than a
// clean end of the stream is a broken fixture, not an absent frame.
func decodedFrames(t *testing.T, capture *terminalNotificationCapture) []Message {
	t.Helper()
	if err := capture.codec.Flush(t.Context()); err != nil {
		t.Fatal("P2-ASSERT: could not drain fixture frames")
	}
	var frames []Message
	dec := json.NewDecoder(bytes.NewReader(capture.frames.Bytes()))
	for {
		var msg Message
		err := dec.Decode(&msg)
		if errors.Is(err, io.EOF) {
			return frames
		}
		if err != nil {
			t.Fatal("P2-ASSERT: a captured frame could not be decoded")
		}
		frames = append(frames, msg)
	}
}

// methodsOf lists the notification methods in frames, only those about
// inviteID when it is set. Params that are not JSON are a broken fixture;
// params of another shape (no inviteId object) are about something else.
func methodsOf(t *testing.T, frames []Message, inviteID string) []string {
	t.Helper()
	var methods []string
	for _, f := range frames {
		if f.Method == "" {
			continue
		}
		if len(f.Params) > 0 && !json.Valid(f.Params) {
			t.Fatal("P2-ASSERT: a captured notification carried malformed params")
		}
		var p struct {
			InviteID string `json:"inviteId"`
		}
		if inviteID != "" && (json.Unmarshal(f.Params, &p) != nil || p.InviteID != inviteID) {
			continue
		}
		methods = append(methods, f.Method)
	}
	return methods
}

func countOf(methods []string, method string) int {
	n := 0
	for _, m := range methods {
		if m == method {
			n++
		}
	}
	return n
}

// eventually polls cond until it holds or the bound passes. It joins
// asynchronous delivery (a best-effort signal) without an unbounded wait.
func eventually(t *testing.T, bound time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("P2-ASSERT: timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// roundGate serves a real joiner's pairing path. It holds the Initial Exchange
// request numbered hold (1-based) until released, counts requests by phase and
// can drop cancel envelopes to model an undeliverable cancel. canceled receives
// once the joiner's handler has returned for each delivered cancel.
type roundGate struct {
	joiner     *Manager
	hold       int
	dropCancel bool
	initial    atomic.Int32
	cancels    atomic.Int32
	held       chan struct{}
	release    chan struct{}
	canceled   chan struct{}
	once       sync.Once
}

func newRoundGate(t *testing.T, joiner *Manager, hold int, dropCancel bool) (*roundGate, string) {
	t.Helper()
	g := &roundGate{joiner: joiner, hold: hold, dropCancel: dropCancel, held: make(chan struct{}),
		release: make(chan struct{}), canceled: make(chan struct{}, 4)}
	srv := httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(srv.Close)
	t.Cleanup(g.open)
	return g, strings.TrimPrefix(srv.URL, "http://")
}

func (g *roundGate) open() { g.once.Do(func() { close(g.release) }) }

func (g *roundGate) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	var env pairingEnvelope
	if json.Unmarshal(body, &env) == nil {
		switch env.Phase {
		case "initial":
			if int(g.initial.Add(1)) == g.hold {
				close(g.held)
				<-g.release
			}
		case "cancel":
			g.cancels.Add(1)
			if g.dropCancel {
				respondPairing(w, nil)
				return
			}
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	g.joiner.handlePairing(w, r)
	if env.Phase == "cancel" {
		select {
		case g.canceled <- struct{}{}:
		default:
		}
	}
}

// onlySessionID returns the single live pairing session's invite ID.
func onlySessionID(t *testing.T, m *Manager) string {
	t.Helper()
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	if len(m.sessions) != 1 {
		t.Fatalf("P2-ASSERT: %d live sessions, want 1", len(m.sessions))
	}
	for id := range m.sessions {
		return id
	}
	return ""
}

func cancelInvite(m *Manager, inviteID string) {
	params, _ := json.Marshal(cancelInviteParams{InviteID: inviteID})
	id := json.RawMessage("78")
	m.handleCancelInvite(&Message{JSONRPC: "2.0", ID: &id, Params: params})
}

// The inviter cancels while its Initial Exchange round is in flight and the
// joiner already holds the in-flight session. Both sides must end: the
// delivered cancel is authoritative on the joiner even before publication, the
// inviter sends no further round, and nothing is ever shown or admitted.
func TestDeliveredCancelEndsUnpublishedSetupOnBothSides(t *testing.T) {
	inviter, joiner, inviterCapture := newTerminalOutcomeFixture(t)
	joinerCapture := captureNotifications(t, joiner)
	gate, addr := newRoundGate(t, joiner, 2, false)
	wait := startInviteNode(t, inviter, addr, gate.open)
	awaitWithin(t, gate.held, promptBound, "the second setup round")

	inviteID := onlySessionID(t, inviter)
	if _, live := joiner.getSession(inviteID); !live {
		t.Fatal("P2-ASSERT: the joiner holds no in-flight setup session")
	}
	cancelInvite(inviter, inviteID)
	// Join the best-effort cancel delivery (the joiner's handler has returned)
	// before the held round continues.
	awaitWithin(t, gate.canceled, promptBound, "the joiner to apply the delivered cancel")
	if inv, ok := joiner.getInvite(inviteID); !ok || inv.State != inviteStateCanceled {
		t.Fatal("P2-ASSERT: the joiner did not apply the delivered cancel")
	}
	if _, live := joiner.getSession(inviteID); live {
		t.Fatal("P2-ASSERT: the joiner kept a canceled setup session")
	}
	gate.open()
	wait()

	if state, _ := inviteNodeResult(t, inviterCapture); state != inviteStateCanceled {
		t.Fatalf("P2-ASSERT: invite-node reported %q, want canceled", state)
	}
	if inv, ok := inviter.getInvite(inviteID); !ok || inv.State != inviteStateCanceled || inv.Pin != nil {
		t.Fatal("P2-ASSERT: inviter invitation not left canceled without a PIN")
	}
	if _, live := inviter.getSession(inviteID); live {
		t.Fatal("P2-ASSERT: inviter kept a canceled session")
	}
	if got := gate.initial.Load(); got != 2 {
		t.Fatalf("P2-ASSERT: %d setup rounds reached the joiner, want 2", got)
	}
	methods := methodsOf(t, decodedFrames(t, joinerCapture), inviteID)
	if countOf(methods, "cluster:invite-received") != 0 || countOf(methods, "cluster:invite-canceled") != 0 {
		t.Fatalf("P2-ASSERT: joiner notified about an unpublished invitation: %s", strings.Join(methods, ","))
	}
	if inv, _ := joiner.getInvite(inviteID); inv.State != inviteStateCanceled {
		t.Fatal("P2-ASSERT: a later setup round reopened the canceled invitation")
	}
	if len(joiner.snapshotNodes()) != 0 {
		t.Fatal("P2-ASSERT: the joiner kept a provisional member")
	}
	// A fresh exchange for the canceled ID is refused rather than restarted.
	rec := httptest.NewRecorder()
	joiner.handlePairingInitial(rec, &pairingEnvelope{InviteID: inviteID, Phase: "initial"}, []byte(`{"Type":1}`), "127.0.0.1")
	if rec.Code != http.StatusConflict {
		t.Fatalf("P2-ASSERT: fresh setup for a canceled ID got %d, want 409", rec.Code)
	}
}

// A cancel the joiner never receives must still stop the inviter: no round
// after the cancel, so the joiner never reaches a shown invitation.
func TestInviterStopsSetupRoundsAfterCancel(t *testing.T) {
	inviter, joiner, inviterCapture := newTerminalOutcomeFixture(t)
	joinerCapture := captureNotifications(t, joiner)
	gate, addr := newRoundGate(t, joiner, 2, true)
	wait := startInviteNode(t, inviter, addr, gate.open)
	awaitWithin(t, gate.held, promptBound, "the second setup round")

	inviteID := onlySessionID(t, inviter)
	cancelInvite(inviter, inviteID)
	gate.open()
	wait()

	if state, _ := inviteNodeResult(t, inviterCapture); state != inviteStateCanceled {
		t.Fatalf("P2-ASSERT: invite-node reported %q, want canceled", state)
	}
	if got := gate.initial.Load(); got != 2 {
		t.Fatalf("P2-ASSERT: the inviter sent %d setup rounds, want 2 (none after cancel)", got)
	}
	methods := methodsOf(t, decodedFrames(t, joinerCapture), inviteID)
	if countOf(methods, "cluster:invite-received") != 0 {
		t.Fatal("P2-ASSERT: the joiner showed an invitation the inviter had canceled")
	}
	if inv, ok := joiner.getInvite(inviteID); ok && inv.State == inviteStatePending {
		t.Fatal("P2-ASSERT: the joiner published a canceled invitation")
	}
	if len(joiner.snapshotNodes()) != 0 {
		t.Fatal("P2-ASSERT: the joiner recorded a provisional member")
	}
}

// joinerFixture records a published inbound invitation from sender on m.
func publishInboundInvite(t *testing.T, m *Manager, inviteID, sender string) *pairingSession {
	t.Helper()
	pi := &PairingInfo{V: 1, NodeUUID: sender, NodeID: sender + "-host", Name: "Sender", ClusterID: "sender-cluster", Addr: "127.0.0.1:1"}
	sess := &pairingSession{inviteID: inviteID, role: roleJoiner, createdAt: time.Now().UnixMilli(), peerPairing: pi, addr: "127.0.0.1:1", invitedEmitted: true}
	m.putSession(sess)
	toID := m.identity.NodeID
	m.putInvite(&Invite{InviteID: inviteID, FromNodeID: pi.NodeID, FromNodeUUID: sender, FromNodeName: pi.Name, ToNodeID: &toID, ClusterID: pi.ClusterID, State: inviteStatePending, CreatedAt: time.Now().UnixMilli()})
	m.recordMember(pi, statePendingInbound, nil)
	return sess
}

// newerInboundSetup is a completed but unpublished setup from sender.
func newerInboundSetup(m *Manager, inviteID, sender string) (*Invite, *pairingSession) {
	pi := &PairingInfo{V: 1, NodeUUID: sender, NodeID: sender + "-host", Name: "Sender", ClusterID: "sender-cluster", Addr: "127.0.0.1:1"}
	sess := &pairingSession{inviteID: inviteID, role: roleJoiner, createdAt: time.Now().UnixMilli(), peerPairing: pi, addr: "127.0.0.1:1", invitedEmitted: true}
	m.putSession(sess)
	toID := m.identity.NodeID
	return &Invite{InviteID: inviteID, FromNodeID: pi.NodeID, FromNodeUUID: sender, FromNodeName: pi.Name, ToNodeID: &toID, ClusterID: pi.ClusterID, State: inviteStatePending, CreatedAt: time.Now().UnixMilli()}, sess
}

// A newer invitation that cannot be published (teardown pending, or this node
// already clustered) must not first destroy the sender's older invitation.
func TestJoinerVetoPrecedesSupersession(t *testing.T) {
	for _, veto := range []string{"teardown", "clustered"} {
		t.Run(veto, func(t *testing.T) {
			joiner := testManagerAt(t, t.TempDir(), 14997)
			capture := captureNotifications(t, joiner)
			old := publishInboundInvite(t, joiner, "inv-old", "sender-uuid")
			inv, sess := newerInboundSetup(joiner, "inv-new", "sender-uuid")
			if veto == "teardown" {
				joiner.teardownPending.Store(true)
				t.Cleanup(func() { joiner.teardownPending.Store(false) })
			} else {
				joiner.setClusterIdentity("other-cluster", "Other")
			}

			joiner.onJoinerInitialComplete(inv, sess)

			if cur, ok := joiner.getInvite("inv-old"); !ok || cur.State != inviteStatePending {
				t.Fatal("P2-ASSERT: a vetoed publication superseded the older invitation")
			}
			if cur, live := joiner.getSession("inv-old"); !live || cur != old {
				t.Fatal("P2-ASSERT: a vetoed publication removed the older session")
			}
			if _, recorded := joiner.getInvite("inv-new"); recorded {
				t.Fatal("P2-ASSERT: a vetoed invitation was published")
			}
			if _, live := joiner.getSession("inv-new"); live {
				t.Fatal("P2-ASSERT: a vetoed setup kept its session")
			}
			if methods := methodsOf(t, decodedFrames(t, capture), ""); len(methods) != 0 {
				t.Fatalf("P2-ASSERT: a vetoed publication notified: %s", strings.Join(methods, ","))
			}
		})
	}
}

// Publication and its notifications are one step: a cancel delivered while
// the newer invitation publishes is applied after it, so clients see the
// prompt and then its dismissal, never a dismissal followed by a stale prompt.
func TestJoinerPublicationOrdersBeforeDeliveredCancel(t *testing.T) {
	joiner := testManagerAt(t, t.TempDir(), 14996)
	capture := captureNotifications(t, joiner)
	publishInboundInvite(t, joiner, "inv-old", "sender-uuid")
	inv, sess := newerInboundSetup(joiner, "inv-new", "sender-uuid")

	canceled := make(chan struct{})
	testJoinerPublished = func(inviteID string) {
		if inviteID != "inv-new" {
			return
		}
		go func() {
			defer close(canceled)
			rec := httptest.NewRecorder()
			joiner.handlePairingCancel(rec, &pairingEnvelope{InviteID: "inv-new", Phase: "cancel"})
		}()
		// A cancel that does not wait for publication to finish completes here.
		// This is a negative-only detection window, not a deterministic
		// proof: Go offers no barrier for "blocked on the session lock"
		// without a production hook, so a wrongly ordered cancel is caught
		// only if it completes within the window.
		select {
		case <-canceled:
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Cleanup(func() { testJoinerPublished = nil })

	joiner.onJoinerInitialComplete(inv, sess)
	awaitWithin(t, canceled, promptBound, "the delivered cancel")

	methods := methodsOf(t, decodedFrames(t, capture), "inv-new")
	if len(methods) != 2 || methods[0] != "cluster:invite-received" || methods[1] != "cluster:invite-canceled" {
		t.Fatalf("P2-ASSERT: notification order %s, want received then canceled", strings.Join(methods, ","))
	}
	if cur, _ := joiner.getInvite("inv-new"); cur.State != inviteStateCanceled {
		t.Fatal("P2-ASSERT: the delivered cancel was not applied")
	}
	if cur, _ := joiner.getInvite("inv-old"); cur.State != inviteStateCanceled {
		t.Fatal("P2-ASSERT: the older invitation was not superseded")
	}
	if len(joiner.snapshotNodes()) != 0 {
		t.Fatal("P2-ASSERT: a canceled invitation left a provisional member")
	}
}

// A joiner's decline or expiry can arrive while the inviter's address walk is
// replacing one attempt's session with the next. The signal must end the
// invitation through whichever session is live when it is applied.
func TestTerminalSignalDuringReplacementEndsInvitation(t *testing.T) {
	cases := []struct {
		name   string
		state  InviteState
		method string
		signal func(*Manager, http.ResponseWriter, *pairingEnvelope)
	}{
		{"decline", inviteStateDeclined, "cluster:invite-declined", (*Manager).handlePairingDecline},
		{"expire", inviteStateExpired, "cluster:invite-expired", (*Manager).handlePairingExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t)
			m.addSelfMember()
			capture := captureNotifications(t, m)
			cid, _ := m.clusterIdentity()
			publishPendingInvite(t, m, "inv-replace")
			putInviterSession(t, m, "inv-replace", cid)
			replacement := inviterSession("inv-replace", cid)

			m.inviteMu.Lock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.signal(m, httptest.NewRecorder(), &pairingEnvelope{InviteID: "inv-replace", Phase: "decline"})
			}()
			// Let the signal reach the invitation lock, then replace the
			// attempt's session as the next address's registration does.
			// This is a detection window, not a barrier: if the signal has not
			// reached the lock yet, the test still passes through the plain
			// path, so it proves the replacement case only when it lands.
			time.Sleep(50 * time.Millisecond)
			m.putSession(replacement)
			m.inviteMu.Unlock()
			awaitWithin(t, done, promptBound, "the terminal signal")

			if inv, ok := m.getInvite("inv-replace"); !ok || inv.State != tc.state {
				t.Fatalf("P2-ASSERT: invitation not %s after a signal during replacement", tc.state)
			}
			if _, live := m.getSession("inv-replace"); live {
				t.Fatal("P2-ASSERT: the replacement session survived the terminal signal")
			}
			if got := countOf(methodsOf(t, decodedFrames(t, capture), "inv-replace"), tc.method); got != 1 {
				t.Fatalf("P2-ASSERT: %d %s notifications, want 1", got, tc.method)
			}
			if _, applied := m.publishInitialSetup(context.Background(), "inv-replace", replacement, "000000"); applied {
				t.Fatal("P2-ASSERT: the replacement published after the invitation ended")
			}
		})
	}
}
