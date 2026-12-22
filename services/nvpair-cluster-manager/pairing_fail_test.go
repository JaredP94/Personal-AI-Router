// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"eapnoob"
)

func TestInviterTerminalOutcomeWithoutFollowup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		matching bool
		wantCode int
	}{
		{"identifier mismatch", false, eapnoob.ErrUnrecognizedOOBMsgID},
		{"completion authenticator mismatch", true, eapnoob.ErrHMACVerificationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inviter, joiner, frames := newTerminalOutcomeFixture(t)
			const id = "local-rejection"
			f := terminalOutcomeCase{inviter: inviter, id: id}
			peer, reply := prepareTerminalCompletion(t, inviter, joiner, id, tc.matching)
			if tc.matching {
				out, err := peer.Receive(terminalResponseBlob(t, f.complete(reply)))
				if err != nil || out.Done || out.Err != nil || len(out.Send) == 0 {
					t.Fatal("matching fixture did not reach the final completion step")
				}
				reply = corruptFixtureAuthenticator(t, out.Send)
			}
			out, err := peer.Receive(terminalResponseBlob(t, f.complete(reply)))
			if err != nil || !out.Done || out.Success || out.Err == nil || out.Err.Code != tc.wantCode {
				t.Fatal("expected the corresponding local verification rejection")
			}

			inv, ok := inviter.getInvite(id)
			if !ok || inv.State != inviteStateFailed {
				t.Fatal("want locally rejected invite to be failed before any follow-up")
			}
			if inv.Reason != reasonIncorrectPIN || inv.RespondedAt == nil {
				t.Fatal("terminal invite is missing its expected reason or completion timestamp")
			}
			if _, live := inviter.getSession(id); live {
				t.Fatal("locally rejected invite retained a live session")
			}
			if len(inviter.trust.List()) != 0 || len(inviter.snapshotNodes()) != 1 {
				t.Fatal("local rejection added a pin or changed the intentional solo membership")
			}
			if got := countTerminalNotifications(t, frames, "cluster:invite-failed", id, inviteStateFailed, reasonIncorrectPIN); got != 1 {
				t.Fatalf("failure notifications: got %d, want 1", got)
			}
		})
	}
}

// Preserve the valid fixture's message structure and identifier so the
// verifier rejects the authenticator itself rather than a malformed input.
func corruptFixtureAuthenticator(t *testing.T, blob []byte) []byte {
	t.Helper()
	var fields map[string]json.RawMessage
	var encoded string
	if json.Unmarshal(blob, &fields) != nil || json.Unmarshal(fields["MACp"], &encoded) != nil {
		t.Fatal("could not read final fixture authenticator")
	}
	mac, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(mac) == 0 {
		t.Fatal("could not decode final fixture authenticator")
	}
	mac[0] ^= 1
	fields["MACp"], err = json.Marshal(base64.RawURLEncoding.EncodeToString(mac))
	if err != nil {
		t.Fatal("could not encode the negative fixture authenticator")
	}
	blob, err = json.Marshal(fields)
	if err != nil {
		t.Fatal("could not encode the negative fixture message")
	}
	return blob
}

func TestInviterTerminalOutcomeTransportFailure(t *testing.T) {
	// The exchange creates its own HTTP client. Install its default transport in
	// a child test process so no other test or background worker sees the override.
	const child = "NVPAIR_TEST_TERMINAL_TRANSPORT_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.v", "-test.timeout=15s", "-test.run=^TestInviterTerminalOutcomeTransportFailure$")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("--- PASS: TestInviterTerminalOutcomeTransportFailure (")) {
			t.Fatal("isolated joiner exchange check did not pass")
		}
		return
	}

	inviter, joiner, frames := newTerminalOutcomeFixture(t)
	const id = "transport-failure"
	peer, pin := prepareWaitingTerminalCompletion(t, inviter, joiner, id)
	before, ok := inviter.getInvite(id)
	beforeSession, live := inviter.getSession(id)
	if !ok || !live || before.State != inviteStatePending {
		t.Fatal("expected a live pending fixture before transport failure")
	}
	sess := &pairingSession{inviteID: id, role: roleJoiner, peer: peer, addr: "completion.invalid:14999"}
	transport := &terminalTransportFailure{}
	previousTransport := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	sess.mu.Lock()
	err := joiner.runCompletionExchangeLocked(sess, pin, false)
	sess.mu.Unlock()
	var authErr *completionAuthError
	if transport.calls != 1 || !errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &authErr) {
		t.Fatal("joiner did not return the injected transport failure without auth classification")
	}
	after, ok := inviter.getInvite(id)
	afterSession, live := inviter.getSession(id)
	if !ok || !live || afterSession != beforeSession || after.State != inviteStatePending ||
		after.Reason != "" || after.RespondedAt != nil || after.CreatedAt != before.CreatedAt ||
		len(inviter.trust.List()) != 0 || len(inviter.snapshotNodes()) != 1 {
		t.Fatal("undelivered completion changed the inviter fixture")
	}
	if got := countTerminalNotifications(t, frames, "cluster:invite-failed", id, inviteStateFailed, reasonIncorrectPIN); got != 0 {
		t.Fatalf("failure notifications: got %d, want 0", got)
	}
}

func TestInviterTerminalOutcomeIsolation(t *testing.T) {
	const id = "isolated-outcome"
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, f terminalOutcomeCase) InviteState
	}{
		{"late duplicates", func(t *testing.T, f terminalOutcomeCase) InviteState {
			expectTerminalStatus(t, f.complete(f.reply), http.StatusOK)
			expectTerminalStatus(t, f.complete(f.reply), http.StatusConflict)
			f.inviter.handlePairingFailed(httptest.NewRecorder(), &pairingEnvelope{InviteID: id})
			f.inviter.handlePairingExpired(httptest.NewRecorder(), &pairingEnvelope{InviteID: id})
			return inviteStateFailed
		}},
		{"cancel wins", func(t *testing.T, f terminalOutcomeCase) InviteState {
			f.cancel(t)
			expectTerminalStatus(t, f.complete(f.reply), http.StatusConflict)
			return inviteStateCanceled
		}},
		{"concurrent cancellation", func(t *testing.T, f terminalOutcomeCase) InviteState {
			var response *httptest.ResponseRecorder
			runTerminalConcurrently(func() { response = f.complete(f.reply) }, func() { f.cancel(t) })
			if response.Code == http.StatusOK {
				return inviteStateFailed
			}
			expectTerminalStatus(t, response, http.StatusConflict)
			return inviteStateCanceled
		}},
		{"expiry wins at original deadline", func(t *testing.T, f terminalOutcomeCase) InviteState {
			deadline := time.UnixMilli(f.createdAt).Add(f.inviter.effectiveInviteTTL())
			f.inviter.expirePendingInvites(deadline.Add(-time.Millisecond))
			if inv, ok := f.inviter.getInvite(id); !ok || inv.State != inviteStatePending {
				t.Fatal("invite expired before the original deadline")
			}
			f.inviter.expirePendingInvites(deadline)
			expectTerminalStatus(t, f.complete(f.reply), http.StatusConflict)
			return inviteStateExpired
		}},
		{"concurrent completions", func(t *testing.T, f terminalOutcomeCase) InviteState {
			var first, second *httptest.ResponseRecorder
			runTerminalConcurrently(func() { first = f.complete(f.reply) }, func() { second = f.complete(f.reply) })
			if first.Code != http.StatusOK {
				first, second = second, first
			}
			expectTerminalStatus(t, first, http.StatusOK)
			expectTerminalStatus(t, second, http.StatusConflict)
			return inviteStateFailed
		}},
		{"sibling invitation keeps auto-created cluster", func(t *testing.T, f terminalOutcomeCase) InviteState {
			f.inviter.setInviteCreatedCluster(true)
			putPendingInviterSession(t, f.inviter, "sibling")
			before, _ := f.inviter.getSession("sibling")
			expectTerminalStatus(t, f.complete(f.reply), http.StatusOK)
			after, _ := f.inviter.getSession("sibling")
			sibling, ok := f.inviter.getInvite("sibling")
			if before == nil || after != before || !ok || sibling.State != inviteStatePending || !f.inviter.isInviteCreatedCluster() {
				t.Fatal("local rejection changed the sibling or its cluster provenance")
			}
			return inviteStateFailed
		}},
		{"malformed protocol input", func(t *testing.T, f terminalOutcomeCase) InviteState {
			var out struct{ ErrorCode int }
			if json.Unmarshal(terminalResponseBlob(t, f.complete([]byte("{"))), &out) != nil || out.ErrorCode != eapnoob.ErrInvalidMessageStructure {
				t.Fatal("malformed input did not receive its existing protocol error")
			}
			return inviteStatePending
		}},
		{"peer-reported error", func(t *testing.T, f terminalOutcomeCase) InviteState {
			msg, err := json.Marshal(struct{ Type, ErrorCode int }{ErrorCode: eapnoob.ErrHMACVerificationFailed})
			if err != nil || len(terminalResponseBlob(t, f.complete(msg))) != 0 {
				t.Fatal("peer-reported error did not receive its existing empty reply")
			}
			return inviteStatePending
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inviter, joiner, frames := newTerminalOutcomeFixture(t)
			_, reply := prepareTerminalCompletion(t, inviter, joiner, id, false)
			before, _ := inviter.getInvite(id)
			beforeSession, _ := inviter.getSession(id)
			admission, epoch := inviter.currentAdmission()
			want := tc.run(t, terminalOutcomeCase{inviter, id, before.CreatedAt, reply})
			reason, failed, expired := "", 0, 0
			if want == inviteStateFailed {
				reason, failed = reasonIncorrectPIN, 1
			} else if want == inviteStateExpired {
				expired = 1
			}
			inv, ok := inviter.getInvite(id)
			if !ok || inv.State != want || inv.Reason != reason || inv.CreatedAt != before.CreatedAt ||
				(inv.RespondedAt == nil) != (want == inviteStatePending) {
				t.Fatal("unexpected winning invitation outcome or timestamps")
			}
			if after, live := inviter.getSession(id); live != (want == inviteStatePending) || (live && after != beforeSession) {
				t.Fatal("unexpected session liveness or identity after completion")
			}
			if got := countTerminalNotifications(t, frames, "cluster:invite-failed", id, inviteStateFailed, reasonIncorrectPIN); got != failed {
				t.Fatalf("failure notifications: got %d, want %d", got, failed)
			}
			if got := countTerminalNotifications(t, frames, "cluster:invite-expired", id, inviteStateExpired, ""); got != expired {
				t.Fatalf("expiry notifications: got %d, want %d", got, expired)
			}
			if cid, gotEpoch := inviter.currentAdmission(); cid != admission || gotEpoch != epoch ||
				len(inviter.trust.List()) != 0 || len(inviter.snapshotNodes()) != 1 {
				t.Fatal("outcome changed the intentional or still-needed local admission")
			}
		})
	}

	t.Run("established peer is retained", func(t *testing.T) {
		inviter, joiner, frames := newTerminalOutcomeFixture(t)
		established := newPinFixture(t, "established")
		pinTrusted(t, inviter, established.uuid, established.cert, established.fp)
		inviter.upsertMember(&ClusterNode{NodeUUID: established.uuid, ClusterID: "cluster-1", State: stateMember})
		inviter.setInviteCreatedCluster(true)
		_, reply := prepareTerminalCompletion(t, inviter, joiner, id, false)
		f := terminalOutcomeCase{inviter: inviter, id: id}
		expectTerminalStatus(t, f.complete(reply), http.StatusOK)
		_, pin := inviter.trust.Get(established.uuid)
		_, member := inviter.memberByNodeID(established.uuid)
		if !pin || !member || len(inviter.trust.List()) != 1 || len(inviter.snapshotNodes()) != 2 {
			t.Fatal("local rejection changed established peer membership or pins")
		}
		if countTerminalNotifications(t, frames, "cluster:invite-failed", id, inviteStateFailed, reasonIncorrectPIN) != 1 {
			t.Fatal("expected one failure notification with an established peer")
		}
	})

	t.Run("undeliverable notification does not prevent terminal cleanup", func(t *testing.T) {
		inviter, joiner, frames := newTerminalOutcomeFixture(t)
		inviter.setInviteCreatedCluster(true)
		_, reply := prepareTerminalCompletion(t, inviter, joiner, id, false)
		if err := frames.codec.Close(); err != nil {
			t.Fatal("could not close the fixture notification stream")
		}
		f := terminalOutcomeCase{inviter: inviter, id: id}
		expectTerminalStatus(t, f.complete(reply), http.StatusOK)
		inv, ok := inviter.getInvite(id)
		_, live := inviter.getSession(id)
		cid, epoch := inviter.currentAdmission()
		if !ok || inv.State != inviteStateFailed || inv.Reason != reasonIncorrectPIN || live || cid != "" || epoch != 0 {
			t.Fatal("closed notification stream prevented terminal cleanup")
		}
	})

	t.Run("auto-created solo cluster is cleared and a fresh invitation works", func(t *testing.T) {
		inviter, joiner, frames := newTerminalOutcomeFixture(t)
		inviter.setInviteCreatedCluster(true)
		_, reply := prepareTerminalCompletion(t, inviter, joiner, id, false)
		f := terminalOutcomeCase{inviter: inviter, id: id}
		expectTerminalStatus(t, f.complete(reply), http.StatusOK)
		cid, epoch := inviter.currentAdmission()
		identity, _ := inviter.clusterIdentity()
		_, live := inviter.getSession(id)
		_, markerErr := os.Stat(inviter.inviteCreatedClusterPath())
		if live || cid != "" || epoch != 0 || identity != "" || !os.IsNotExist(markerErr) ||
			len(inviter.trust.List()) != 0 || len(inviter.snapshotNodes()) != 0 {
			t.Fatal("unused auto-created cluster retained local state")
		}
		if _, _, err := inviter.foundCluster("Lab"); err != nil {
			t.Fatal("could not found a fresh fixture cluster")
		}
		const fresh = "fresh-outcome"
		peer, reply := prepareTerminalCompletion(t, inviter, joiner, fresh, true)
		// Lost/late follow-up from the previous invite cannot affect a fresh one.
		inviter.handlePairingFailed(httptest.NewRecorder(), &pairingEnvelope{InviteID: id})
		f.id = fresh
		out, err := peer.Receive(terminalResponseBlob(t, f.complete(reply)))
		if err != nil || out.Err != nil || out.Done || len(out.Send) == 0 {
			t.Fatal("fresh pairing did not advance to completion")
		}
		out, err = peer.Receive(terminalResponseBlob(t, f.complete(out.Send)))
		old, oldOK := inviter.getInvite(id)
		paired, pairedOK := inviter.getInvite(fresh)
		_, pinned := inviter.trust.Get(joiner.identity.NodeUUID)
		_, member := inviter.memberByNodeID(joiner.identity.NodeUUID)
		if err != nil || !out.Done || !out.Success || !oldOK || old.State != inviteStateFailed ||
			!pairedOK || paired.State != inviteStatePaired || !pinned || !member {
			t.Fatal("fresh completion or prior terminal outcome was not preserved")
		}
		if got := countTerminalNotifications(t, frames, "cluster:invite-failed", id, inviteStateFailed, reasonIncorrectPIN); got != 1 {
			t.Fatalf("failure notifications: got %d, want 1", got)
		}
	})
}

type terminalOutcomeCase struct {
	inviter   *Manager
	id        string
	createdAt int64
	reply     []byte
}

func (f terminalOutcomeCase) complete(blob []byte) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	f.inviter.handlePairingCompletion(response, &pairingEnvelope{InviteID: f.id}, blob, "127.0.0.1")
	return response
}

func (f terminalOutcomeCase) cancel(t *testing.T) {
	t.Helper()
	params, err := json.Marshal(cancelInviteParams{InviteID: f.id})
	if err != nil {
		t.Error("could not prepare cancel fixture")
		return
	}
	id := json.RawMessage("1")
	f.inviter.handleCancelInvite(&Message{ID: &id, Params: params})
}

func expectTerminalStatus(t *testing.T, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("response status: got %d, want %d", response.Code, want)
	}
}

func runTerminalConcurrently(a, b func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, f := range []func(){a, b} {
		wg.Go(func() { <-start; f() })
	}
	close(start)
	wg.Wait()
}

type terminalTransportFailure struct{ calls int }

func (f *terminalTransportFailure) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	return nil, io.ErrUnexpectedEOF
}

type terminalNotificationCapture struct {
	frames bytes.Buffer
	codec  *Codec
}

func newTerminalOutcomeFixture(t *testing.T) (inviter, joiner *Manager, capture *terminalNotificationCapture) {
	t.Helper()
	inviter = newTestManager(t)
	inviter.addSelfMember()
	joiner = testManagerAt(t, t.TempDir(), 14998)
	_ = inviter.codec.Close()
	t.Cleanup(func() { _ = joiner.codec.Close() })
	capture = &terminalNotificationCapture{}
	capture.codec = NewCodec(struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(nil), &capture.frames})
	inviter.codec = capture.codec
	t.Cleanup(func() { _ = capture.codec.Close() })
	return inviter, joiner, capture
}

// prepareTerminalCompletion advances two real protocol endpoints in memory up
// to the joiner's OOB identifier response. Nothing is sent to a listener.
func prepareTerminalCompletion(t *testing.T, inviter, joiner *Manager, id string, matching bool) (*eapnoob.Peer, []byte) {
	t.Helper()
	peer, pin := prepareWaitingTerminalCompletion(t, inviter, joiner, id)
	noob := noobFromPIN(pin)
	if !matching {
		noob[len(noob)-1] ^= 1
	}
	if err := peer.OOBInputNoob(noob); err != nil {
		t.Fatal("could not set joiner fixture input")
	}
	f := terminalOutcomeCase{inviter: inviter, id: id}
	var reply []byte
	for range 2 {
		out, err := peer.Receive(terminalResponseBlob(t, f.complete(reply)))
		if err != nil || out.Err != nil || out.Done || len(out.Send) == 0 {
			t.Fatal("fixture did not advance to completion validation")
		}
		reply = out.Send
	}
	return peer, reply
}

// Prepare a waiting pair; the joiner, not the fixture, can now drive completion.
func prepareWaitingTerminalCompletion(t *testing.T, inviter, joiner *Manager, id string) (*eapnoob.Peer, string) {
	t.Helper()
	clusterID, _ := inviter.clusterIdentity()
	serverInfo, err := inviter.localPairingInfo("127.0.0.1:14999").toMap()
	if err != nil {
		t.Fatal("could not construct inviter fixture info")
	}
	epoch, err := joiner.reserveAdmissionEpoch()
	if err != nil {
		t.Fatal("could not reserve joiner fixture epoch")
	}
	peerInfo, err := joiner.localPairingInfo("127.0.0.1:14998", epoch).toMap()
	if err != nil {
		t.Fatal("could not construct joiner fixture info")
	}
	server, peer := newPairingServer(serverInfo), newPairingPeer(peerInfo)
	blob, err := server.Start()
	if err != nil {
		t.Fatal("could not start fixture exchange")
	}
	for range 8 {
		out, err := peer.Receive(blob)
		if err != nil || out.Err != nil {
			t.Fatal("joiner fixture rejected initial exchange")
		}
		if out.Done {
			break
		}
		out, err = server.Receive(out.Send)
		if err != nil || out.Err != nil {
			t.Fatal("inviter fixture rejected initial exchange")
		}
		blob = out.Send
	}
	if server.State() != eapnoob.StateWaiting || peer.State() != eapnoob.StateWaiting {
		t.Fatal("fixture did not reach the waiting state")
	}
	pin, noob, err := generatePIN()
	if err != nil {
		t.Fatal("could not generate disposable fixture input")
	}
	if _, err := server.OOBOutputWith(noob); err != nil {
		t.Fatal("could not set inviter fixture input")
	}
	created := time.Now().UnixMilli()
	inviter.putInvite(&Invite{InviteID: id, FromNodeUUID: inviter.identity.NodeUUID, ClusterID: clusterID,
		State: inviteStatePending, CreatedAt: created, Pin: &pin})
	// The fixture ran setup and published the PIN above.
	sess := &pairingSession{inviteID: id, role: roleInviter, server: server, clusterID: clusterID, createdAt: created, initialDone: true}
	if !inviter.registerInviterSession(sess, clusterID, inviter.sessGen.Load()) {
		t.Fatal("could not register fixture session")
	}
	return peer, pin
}

func terminalResponseBlob(t *testing.T, response *httptest.ResponseRecorder) []byte {
	t.Helper()
	var env pairingEnvelope
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" ||
		json.Unmarshal(response.Body.Bytes(), &env) != nil || env.Rejected || env.Reason != "" {
		t.Fatal("unexpected completion response envelope")
	}
	blob, err := base64.StdEncoding.DecodeString(env.Msg)
	if err != nil {
		t.Fatal("could not decode completion response")
	}
	return blob
}

func countTerminalNotifications(t *testing.T, capture *terminalNotificationCapture, method, id string, state InviteState, reason string) int {
	t.Helper()
	if err := capture.codec.Flush(t.Context()); err != nil {
		t.Fatal("could not drain fixture notifications")
	}
	count := 0
	dec := json.NewDecoder(bytes.NewReader(capture.frames.Bytes()))
	for {
		var msg Message
		if err := dec.Decode(&msg); err != nil {
			if err != io.EOF {
				t.Fatal("could not decode a fixture notification")
			}
			return count
		}
		if msg.Method != method {
			continue
		}
		var invite struct {
			InviteID string
			State    InviteState
			Reason   string
			Pin      *string
		}
		if json.Unmarshal(msg.Params, &invite) != nil {
			t.Fatal("could not decode a fixture invitation notification")
		}
		if invite.InviteID != id || invite.State != state || invite.Reason != reason || invite.Pin != nil {
			t.Fatal("notification did not contain just the expected invitation outcome")
		}
		count++
	}
}

// putPendingInviterSession registers a pending outbound invite plus its
// inviter-role EAP session, the state the inviter holds while it waits for the
// joiner to complete pairing. Mirrors what runInitialExchange records before a
// joiner-driven Completion (or, here, a terminal fail signal) lands.
func putPendingInviterSession(t *testing.T, m *Manager, inviteID string) {
	t.Helper()
	m.putInvite(&Invite{
		InviteID:     inviteID,
		FromNodeUUID: m.identity.NodeUUID,
		State:        inviteStatePending,
		CreatedAt:    time.Now().UnixMilli(),
	})
	m.putSession(&pairingSession{inviteID: inviteID, role: roleInviter})
}

// TestHandlePairingFailedReasonGuard verifies the inviter only honors a reason
// it recognizes when a joiner signals phase:"fail" over the un-pinned pairing
// channel. A wrong-PIN reason is stamped through; any other (attacker-chosen)
// text is sanitized to empty so a peer can't inject arbitrary copy onto the
// invite, and an empty reason (e.g. a transport-failure fail) still cleans up.
// Every case ends the invite in state:"failed".
func TestHandlePairingFailedReasonGuard(t *testing.T) {
	cases := []struct {
		name       string
		sentReason string
		wantReason string
	}{
		{"wrong pin is honored", reasonIncorrectPIN, reasonIncorrectPIN},
		{"arbitrary reason is sanitized", "evil-arbitrary-text", ""},
		{"empty reason is preserved", "", ""},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t) // clustered as cluster-1, inviteCreated=false
			m.addSelfMember()
			putPendingInviterSession(t, m, "inv-fail")

			m.handlePairingFailed(httptest.NewRecorder(), &pairingEnvelope{
				InviteID: "inv-fail", Phase: "fail", Reason: tc.sentReason,
			})

			inv, ok := m.getInvite("inv-fail")
			if !ok {
				t.Fatal("invite missing after fail signal; want a failed record")
			}
			if inv.State != inviteStateFailed {
				t.Fatalf("invite state = %q, want %q", inv.State, inviteStateFailed)
			}
			if inv.Reason != tc.wantReason {
				t.Fatalf("invite reason = %q, want %q", inv.Reason, tc.wantReason)
			}
			// The EAP session is always torn down (PIN invalidated), whatever
			// the reason.
			if _, ok := m.getSession("inv-fail"); ok {
				t.Fatal("fail signal must drop the inviter's EAP session")
			}
			// An intentional (non-invite-created) cluster is preserved.
			if id, _ := m.clusterIdentity(); id == "" {
				t.Fatal("intentional cluster erased by a fail signal")
			}
		})
	}
}

// TestHandlePairingFailedIdempotent verifies a duplicate or late fail signal is
// a silent no-op: once the invite is terminal and the session evicted, a second
// delivery (even one carrying a different reason) neither panics nor rewrites
// the already-stamped outcome.
func TestHandlePairingFailedIdempotent(t *testing.T) {
	m := newTestManager(t)
	m.addSelfMember()
	putPendingInviterSession(t, m, "inv-dup")

	first := &pairingEnvelope{InviteID: "inv-dup", Phase: "fail", Reason: reasonIncorrectPIN}
	m.handlePairingFailed(httptest.NewRecorder(), first)

	inv, ok := m.getInvite("inv-dup")
	if !ok || inv.State != inviteStateFailed || inv.Reason != reasonIncorrectPIN {
		t.Fatalf("after first fail: invite = %+v, want failed + incorrect-pin", inv)
	}

	// Redeliver with a different reason; the session is gone so it must no-op.
	m.handlePairingFailed(httptest.NewRecorder(), &pairingEnvelope{
		InviteID: "inv-dup", Phase: "fail", Reason: "something-else",
	})

	inv, ok = m.getInvite("inv-dup")
	if !ok || inv.State != inviteStateFailed || inv.Reason != reasonIncorrectPIN {
		t.Fatalf("after duplicate fail: invite = %+v, want unchanged failed + incorrect-pin", inv)
	}
}

// TestHandlePairingFailedNonInviterIgnored verifies the guard on session role:
// a fail signal that correlates to a non-inviter (or unknown) session is
// ignored, so it can't flip an unrelated or inbound invite to failed.
func TestHandlePairingFailedNonInviterIgnored(t *testing.T) {
	m := newTestManager(t)
	m.addSelfMember()

	// Unknown invite/session: no-op (no panic, nothing recorded).
	m.handlePairingFailed(httptest.NewRecorder(), &pairingEnvelope{
		InviteID: "inv-unknown", Phase: "fail", Reason: reasonIncorrectPIN,
	})
	if _, ok := m.getInvite("inv-unknown"); ok {
		t.Fatal("fail signal for an unknown invite must not create a record")
	}

	// A joiner-role session must not be torn down by an inviter fail signal.
	m.putInvite(&Invite{
		InviteID:     "inv-inbound",
		FromNodeUUID: "some-peer",
		State:        inviteStatePending,
		CreatedAt:    time.Now().UnixMilli(),
	})
	m.putSession(&pairingSession{inviteID: "inv-inbound", role: roleJoiner})

	m.handlePairingFailed(httptest.NewRecorder(), &pairingEnvelope{
		InviteID: "inv-inbound", Phase: "fail", Reason: reasonIncorrectPIN,
	})

	inv, ok := m.getInvite("inv-inbound")
	if !ok || inv.State != inviteStatePending {
		t.Fatalf("inbound invite state = %+v, want still pending (fail ignored for non-inviter)", inv)
	}
	if _, ok := m.getSession("inv-inbound"); !ok {
		t.Fatal("joiner session wrongly evicted by an inviter fail signal")
	}
}
