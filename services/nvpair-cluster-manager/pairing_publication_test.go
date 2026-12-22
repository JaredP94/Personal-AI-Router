// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"eapnoob"
)

type pairingPublicationWriter struct {
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	frames  []Message
}

func (w *pairingPublicationWriter) Read([]byte) (int, error) { return 0, io.EOF }
func (w *pairingPublicationWriter) Write(p []byte) (int, error) {
	var msg Message
	if err := json.Unmarshal(p, &msg); err != nil {
		return 0, err
	}
	if msg.Method == "cluster:pairing-completed" {
		w.entered <- struct{}{}
		<-w.release
	}
	w.mu.Lock()
	w.frames = append(w.frames, msg)
	w.mu.Unlock()
	return len(p), nil
}

// The real completion and removal execute concurrently. The publication seam
// stalls the ordered stream, and channels order the interleaving: no sleeps
// or assumption that the broker happened to receive the completion first.
func TestPairingCompletionPublicationOrdersConcurrentRemoval(t *testing.T) {
	m := newTestManager(t)
	peer := newPinFixture(t, "peer")
	pi, cert := pairingInfoFor(t, peer)
	pi.Addr = "" // no network removal leg is needed for the composition transaction
	m.putInvite(&Invite{InviteID: "ordered", ClusterID: "cluster-1", State: inviteStatePending})
	sess := putInviterSession(t, m, "ordered", "cluster-1")
	sess.joinerAddr = "192.0.2.51:14321"
	sess.joinerName = "overlay.example:14321"
	writer := &pairingPublicationWriter{entered: make(chan struct{}, 1), release: make(chan struct{})}
	m.codec = NewCodec(writer)
	var once sync.Once
	unblock := func() { once.Do(func() { close(writer.release) }) }
	t.Cleanup(unblock)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	completed := make(chan error, 1)
	go func() { completed <- m.finalizePairing("ordered", sess, pi, cert) }()
	select {
	case <-writer.entered:
	case <-ctx.Done():
		t.Fatal("completion never reached publication")
	}
	started, removed := make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		id := json.RawMessage("99")
		params, _ := json.Marshal(map[string]string{"nodeUuid": peer.uuid})
		m.handleNodesRemove(&Message{JSONRPC: "2.0", ID: &id, Method: "nodes:remove", Params: params})
		close(removed)
	}()
	<-started
	unblock()
	select {
	case err := <-completed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("completion stalled")
	}
	select {
	case <-removed:
	case <-ctx.Done():
		t.Fatal("removal stalled")
	}
	if err := m.codec.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	writer.mu.Lock()
	defer writer.mu.Unlock()
	completionIndex, removalIndex := -1, -1
	for i, msg := range writer.frames {
		if msg.Method == "cluster:pairing-completed" {
			completionIndex = i
		}
		if msg.ID != nil && string(*msg.ID) == "99" {
			var result struct {
				Removed bool `json:"removed"`
			}
			_ = json.Unmarshal(msg.Result, &result)
			if msg.Error != nil || !result.Removed {
				t.Fatalf("real removal failed: %+v", msg)
			}
			removalIndex = i
		}
	}
	if completionIndex < 0 || removalIndex <= completionIndex {
		t.Fatalf("completion/removal publication order: %d, %d", completionIndex, removalIndex)
	}
}

// captureNotifications replaces m's codec with one whose frames a test can read.
func captureNotifications(t *testing.T, m *Manager) *terminalNotificationCapture {
	t.Helper()
	_ = m.codec.Close()
	capture := &terminalNotificationCapture{}
	capture.codec = NewCodec(struct {
		io.Reader
		io.Writer
	}{strings.NewReader(""), &capture.frames})
	m.codec = capture.codec
	t.Cleanup(func() { _ = capture.codec.Close() })
	return capture
}

// Once the joiner has published an invitation, a recoverable protocol error on
// the Initial Exchange path must not strand it without its session: it stays
// respondable and is not published a second time.
func TestPairingInitialKeepsPublishedSessionOnProtocolError(t *testing.T) {
	inviter := newTestManager(t)
	inviter.addSelfMember()
	joiner := testManagerAt(t, t.TempDir(), 14998)
	capture := captureNotifications(t, joiner)

	// The inviter's protocol endpoint for the joiner-driven Completion: real
	// server state behind a loopback listener, without an inviter manager.
	var serverMu sync.Mutex
	var server *eapnoob.Server
	completion := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env pairingEnvelope
		if json.NewDecoder(r.Body).Decode(&env) != nil || env.Phase != "completion" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		msg, err := base64.StdEncoding.DecodeString(env.Msg)
		if err != nil {
			http.Error(w, "bad message", http.StatusBadRequest)
			return
		}
		serverMu.Lock()
		defer serverMu.Unlock()
		if len(msg) == 0 {
			blob, err := server.Start()
			if err != nil {
				http.Error(w, "start", http.StatusBadRequest)
				return
			}
			respondPairing(w, blob)
			return
		}
		out, err := server.Receive(msg)
		if err != nil {
			http.Error(w, "receive", http.StatusBadRequest)
			return
		}
		respondPairing(w, out.Send)
	}))
	t.Cleanup(completion.Close)
	info, err := inviter.localPairingInfo(strings.TrimPrefix(completion.URL, "http://")).toMap()
	if err != nil {
		t.Fatal(err)
	}
	server = newPairingServer(info)

	const id = "published-initial"
	env := &pairingEnvelope{InviteID: id, Phase: "initial"}
	initial := func(msg []byte) (int, []byte) {
		rec := httptest.NewRecorder()
		joiner.handlePairingInitial(rec, env, msg, "127.0.0.1")
		var reply pairingEnvelope
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &reply) != nil {
			return rec.Code, nil
		}
		blob, err := base64.StdEncoding.DecodeString(reply.Msg)
		if err != nil {
			t.Fatal("could not decode joiner reply")
		}
		return rec.Code, blob
	}

	// Run the real Initial Exchange to publication, keeping each request.
	serverMu.Lock()
	blob, err := server.Start()
	serverMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var sent [][]byte
	for range 8 {
		sent = append(sent, blob)
		code, reply := initial(blob)
		if code != http.StatusOK {
			t.Fatalf("P2-ASSERT: initial exchange step got status %d", code)
		}
		if len(reply) == 0 {
			break
		}
		serverMu.Lock()
		out, err := server.Receive(reply)
		serverMu.Unlock()
		if err != nil || out.Err != nil {
			t.Fatal("P2-ASSERT: inviter fixture rejected the initial exchange")
		}
		blob = out.Send
		if out.Done {
			if len(blob) > 0 {
				sent = append(sent, blob)
				initial(blob)
			}
			break
		}
	}
	serverMu.Lock()
	pin, noob, err := generatePIN()
	if err == nil {
		_, err = server.OOBOutputWith(noob)
	}
	serverMu.Unlock()
	if err != nil {
		t.Fatal("could not set inviter fixture input")
	}
	published, live := joiner.getSession(id)
	if inv, ok := joiner.getInvite(id); !live || !ok || inv.State != inviteStatePending {
		t.Fatal("P2-ASSERT: initial exchange did not publish a pending invitation")
	}
	if len(sent) < 3 {
		t.Fatal("fixture did not record the key exchange request")
	}

	for _, tc := range []struct {
		name string
		msg  []byte
	}{
		{"replayed key exchange", sent[2]},
		{"malformed", []byte("{")},
		{"unexpected type", []byte(`{"Type":9}`)},
		{"peer-reported error", []byte(`{"ErrorCode":1001}`)},
		{"rejected negotiation", []byte(`{"Type":2,"PeerId":"replacement-identity"}`)},
	} {
		code, reply := initial(tc.msg)
		if code != http.StatusOK {
			t.Fatalf("P2-ASSERT: %s got status %d, want the existing 200 protocol reply", tc.name, code)
		}
		if tc.name != "peer-reported error" && len(reply) == 0 {
			t.Fatalf("P2-ASSERT: %s returned no protocol error reply", tc.name)
		}
		current, ok := joiner.getSession(id)
		inv, invOK := joiner.getInvite(id)
		if !ok || current != published {
			t.Fatalf("P2-ASSERT: %s released the published session", tc.name)
		}
		if !invOK || inv.State != inviteStatePending {
			t.Fatalf("P2-ASSERT: %s ended the published invitation", tc.name)
		}
	}
	// A retried final Initial Exchange message after the errors republishes nothing.
	initial(sent[len(sent)-1])
	if got := countTerminalNotifications(t, capture, "cluster:invite-received", id, inviteStatePending, ""); got != 1 {
		t.Fatalf("P2-ASSERT: invitation published %d times, want 1", got)
	}
	if got := countTerminalNotifications(t, capture, "cluster:invite-canceled", id, inviteStateCanceled, ""); got != 0 {
		t.Fatalf("P2-ASSERT: invitation canceled %d times, want 0", got)
	}

	// The invitation is still respondable with the published PIN.
	published.mu.Lock()
	err = joiner.runCompletionExchangeLocked(published, pin, false)
	joinerState := published.peer.State()
	published.mu.Unlock()
	serverMu.Lock()
	serverState := server.State()
	serverMu.Unlock()
	if err != nil || joinerState != eapnoob.StateRegistered || serverState != eapnoob.StateRegistered {
		t.Fatalf("P2-ASSERT: published invitation was not respondable (joiner %s, inviter %s)", joinerState, serverState)
	}
}

// joinerInitial drives a fresh inviter protocol server through the Initial
// Exchange against the joiner's real handler. afterFirst runs once the first
// request has been answered. It returns the status of the last request sent.
func joinerInitial(t *testing.T, joiner *Manager, server *eapnoob.Server, id string, afterFirst func()) int {
	t.Helper()
	return joinerInitialReply(t, joiner, server, id, afterFirst).Code
}

// joinerInitialReply is joinerInitial returning the last reply itself. A
// successful final reply must be the empty protocol envelope.
func joinerInitialReply(t *testing.T, joiner *Manager, server *eapnoob.Server, id string, afterFirst func()) *httptest.ResponseRecorder {
	t.Helper()
	env := &pairingEnvelope{InviteID: id, Phase: "initial"}
	blob, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}
	for step := 0; step < 8; step++ {
		rec := httptest.NewRecorder()
		joiner.handlePairingInitial(rec, env, blob, "127.0.0.1")
		if step == 0 && afterFirst != nil {
			afterFirst()
		}
		var reply pairingEnvelope
		if rec.Code != http.StatusOK {
			return rec
		}
		if json.Unmarshal(rec.Body.Bytes(), &reply) != nil {
			t.Fatal("P2-ASSERT: the joiner answered with an undecodable envelope")
		}
		if reply.Msg == "" {
			return rec
		}
		msg, err := base64.StdEncoding.DecodeString(reply.Msg)
		if err != nil {
			t.Fatal("could not decode joiner reply")
		}
		out, err := server.Receive(msg)
		if err != nil || out.Err != nil {
			t.Fatal("P2-ASSERT: inviter fixture rejected the initial exchange")
		}
		if out.Done {
			if len(out.Send) == 0 {
				return rec
			}
			final := httptest.NewRecorder()
			joiner.handlePairingInitial(final, env, out.Send, "127.0.0.1")
			var last pairingEnvelope
			if final.Code == http.StatusOK && (final.Header().Get("Content-Type") != "application/json" ||
				json.Unmarshal(final.Body.Bytes(), &last) != nil || last != (pairingEnvelope{})) {
				t.Fatal("P2-ASSERT: the final setup reply was not the empty protocol envelope")
			}
			return final
		}
		blob = out.Send
	}
	t.Fatal("initial exchange fixture did not finish")
	return nil
}

// inviterServer builds a fresh inviter protocol endpoint carrying m's
// PairingInfo. Its advertised address is a closed loopback port.
func inviterServer(t *testing.T, m *Manager) *eapnoob.Server {
	t.Helper()
	info, err := m.localPairingInfo("127.0.0.1:1").toMap()
	if err != nil {
		t.Fatal(err)
	}
	return newPairingServer(info)
}

// A joiner that reaches the end of the Initial Exchange but cannot prepare the
// invitation releases that unpublished session at once, not at its TTL, and
// keeps the pending-session capacity for the next invitation.
func TestJoinerReleasesUnpublishedSessionOnPreparationFailure(t *testing.T) {
	joiner := testManagerAt(t, t.TempDir(), 14998)
	capture := captureNotifications(t, joiner)
	unusable := newPairingServer(map[string]any{"v": pairingInfoVersion})
	if code := joinerInitial(t, joiner, unusable, "prep-failed", nil); code != http.StatusBadRequest {
		t.Fatalf("P2-ASSERT: unusable inviter information got status %d, want 400", code)
	}
	if _, live := joiner.getSession("prep-failed"); live {
		t.Fatal("P2-ASSERT: unpublished session retained after preparation failure")
	}
	if _, recorded := joiner.getInvite("prep-failed"); recorded {
		t.Fatal("P2-ASSERT: preparation failure recorded an invitation")
	}
	if got := joiner.joinerSessionCount(); got != 0 {
		t.Fatalf("P2-ASSERT: %d pending sessions retained after preparation failure", got)
	}
	if len(joiner.snapshotNodes()) != 0 || countMethod(t, capture, "cluster:invite-received") != 0 {
		t.Fatal("P2-ASSERT: preparation failure left a pending member or published an invitation")
	}

	inviter := newTestManager(t)
	if code := joinerInitial(t, joiner, inviterServer(t, inviter), "prep-fresh", nil); code != http.StatusOK {
		t.Fatalf("P2-ASSERT: fresh invitation got status %d", code)
	}
	if inv, ok := joiner.getInvite("prep-fresh"); !ok || inv.State != inviteStatePending ||
		countMethod(t, capture, "cluster:invite-received") != 1 || joiner.joinerSessionCount() != 1 {
		t.Fatal("P2-ASSERT: a fresh invitation was not published after the released failure")
	}

	// Release is compare-and-delete: a stale handler cannot remove a replacement.
	stale := &pairingSession{inviteID: "prep-fresh", role: roleJoiner}
	current, _ := joiner.getSession("prep-fresh")
	joiner.deleteSessionIfCurrent(stale)
	if after, live := joiner.getSession("prep-fresh"); !live || after != current {
		t.Fatal("P2-ASSERT: a stale release removed the live session")
	}
}

// A recorded inbound outcome is final. A later Initial Exchange reusing that
// invite ID registers nothing and publishes nothing, and it cannot supersede
// a newer pending invitation from the same sender.
func TestJoinerRefusesReplacingRecordedInboundOutcome(t *testing.T) {
	setup := func(t *testing.T) (inviter, joiner *Manager, capture *terminalNotificationCapture) {
		t.Helper()
		inviter = newTestManager(t)
		joiner = testManagerAt(t, t.TempDir(), 14998)
		return inviter, joiner, captureNotifications(t, joiner)
	}
	expectNewerPendingKept := func(t *testing.T, joiner *Manager, capture *terminalNotificationCapture, wantReceived, wantCanceled int) {
		t.Helper()
		if inv, ok := joiner.getInvite("inv-newer"); !ok || inv.State != inviteStatePending {
			t.Fatal("P2-ASSERT: the newer pending invitation was superseded")
		}
		if _, live := joiner.getSession("inv-newer"); !live || joiner.joinerSessionCount() != 1 {
			t.Fatal("P2-ASSERT: the newer invitation lost its session or a stale session remained")
		}
		nodes := joiner.snapshotNodes()
		if len(nodes) != 1 || nodes[0].State != statePendingInbound {
			t.Fatal("P2-ASSERT: pending members changed")
		}
		if got := countMethod(t, capture, "cluster:invite-received"); got != wantReceived {
			t.Fatalf("P2-ASSERT: %d invitations published, want %d", got, wantReceived)
		}
		if got := countMethod(t, capture, "cluster:invite-canceled"); got != wantCanceled {
			t.Fatalf("P2-ASSERT: %d cancellations emitted, want %d", got, wantCanceled)
		}
	}

	t.Run("replayed initial after a terminal outcome", func(t *testing.T) {
		inviter, joiner, capture := setup(t)
		if joinerInitial(t, joiner, inviterServer(t, inviter), "inv-ended", nil) != http.StatusOK {
			t.Fatal("P2-ASSERT: first invitation was not published")
		}
		joiner.handlePairingCancel(httptest.NewRecorder(), &pairingEnvelope{InviteID: "inv-ended", Phase: "cancel"})
		ended, ok := joiner.getInvite("inv-ended")
		if !ok || ended.State != inviteStateCanceled || ended.RespondedAt == nil {
			t.Fatal("fixture invitation was not canceled")
		}
		if joinerInitial(t, joiner, inviterServer(t, inviter), "inv-newer", nil) != http.StatusOK {
			t.Fatal("P2-ASSERT: newer invitation was not published")
		}

		code := joinerInitial(t, joiner, inviterServer(t, inviter), "inv-ended", nil)
		expectNewerPendingKept(t, joiner, capture, 2, 1)
		if code != http.StatusConflict {
			t.Fatalf("P2-ASSERT: replayed initial for an ended invitation got status %d, want 409", code)
		}
		if inv, ok := joiner.getInvite("inv-ended"); !ok || inv.State != inviteStateCanceled ||
			inv.RespondedAt == nil || *inv.RespondedAt != *ended.RespondedAt || inv.CreatedAt != ended.CreatedAt {
			t.Fatal("P2-ASSERT: the recorded terminal outcome was replaced")
		}
		if _, live := joiner.getSession("inv-ended"); live {
			t.Fatal("P2-ASSERT: a session was registered for an ended invitation")
		}
	})

	t.Run("terminal outcome recorded before late publication", func(t *testing.T) {
		inviter, joiner, capture := setup(t)
		if joinerInitial(t, joiner, inviterServer(t, inviter), "inv-newer", nil) != http.StatusOK {
			t.Fatal("P2-ASSERT: newer invitation was not published")
		}
		var recorded *Invite
		rec := joinerInitialReply(t, joiner, inviterServer(t, inviter), "inv-late", func() {
			if _, live := joiner.getSession("inv-late"); !live {
				t.Fatal("fixture session was not registered")
			}
			now := time.Now().UnixMilli()
			recorded = &Invite{InviteID: "inv-late", FromNodeUUID: inviter.identity.NodeUUID,
				State: inviteStateDeclined, CreatedAt: now, RespondedAt: &now}
			joiner.putInvite(recorded)
		})
		expectNewerPendingKept(t, joiner, capture, 1, 0)
		var refusal pairingEnvelope
		if rec.Code != http.StatusConflict || (json.Unmarshal(rec.Body.Bytes(), &refusal) == nil && refusal.Rejected) {
			t.Fatalf("P2-ASSERT: late exchange got status %d, want a plain 409", rec.Code)
		}
		if inv, ok := joiner.getInvite("inv-late"); !ok || inv.State != inviteStateDeclined || inv.CreatedAt != recorded.CreatedAt {
			t.Fatal("P2-ASSERT: late publication replaced the recorded terminal outcome")
		}
		if _, live := joiner.getSession("inv-late"); live {
			t.Fatal("P2-ASSERT: the refused attempt kept its session")
		}
	})
}
