// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"eapnoob"
)

// Skipping negotiation used to panic while holding the session lock, leaving
// a session expiry could never reclaim. It must now fail as a protocol error
// and release the pending-session slot.
func TestPairingInitialRejectsKeyExchangeBeforeNegotiation(t *testing.T) {
	m := testManagerAt(t, t.TempDir(), 15211)
	env := &pairingEnvelope{InviteID: "skipped-negotiation", Phase: "initial"}

	discovery := httptest.NewRecorder()
	m.handlePairingInitial(discovery, env, []byte(`{"Type":1}`), "127.0.0.1")
	if discovery.Code != http.StatusOK {
		t.Fatalf("discovery status %d, want 200", discovery.Code)
	}
	if _, ok := m.getSession(env.InviteID); !ok {
		t.Fatal("discovery did not register a joiner session")
	}

	response := httptest.NewRecorder()
	m.handlePairingInitial(response, env, []byte(`{"Type":3,"PKs":{},"Ns":""}`), "127.0.0.1")
	if response.Code != http.StatusOK {
		t.Fatalf("key-exchange status %d, want 200 carrying an EAP-NOOB error", response.Code)
	}
	var reply pairingEnvelope
	if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	message, err := base64.StdEncoding.DecodeString(reply.Msg)
	if err != nil {
		t.Fatalf("decode message: %v", err)
	}
	var failure struct {
		ErrorCode int `json:"ErrorCode"`
	}
	if err := json.Unmarshal(message, &failure); err != nil {
		t.Fatalf("decode failure: %v", err)
	}
	if failure.ErrorCode != eapnoob.ErrStateMismatch {
		t.Fatalf("ErrorCode %d, want %d (state mismatch)", failure.ErrorCode, eapnoob.ErrStateMismatch)
	}
	if _, ok := m.getSession(env.InviteID); ok {
		t.Fatal("a terminal protocol error must release the pending session slot")
	}
}

// pairingGate serves the pairing path for a real joiner, holding the first
// Initial Exchange request it receives until released. The inviter has then
// registered its session and is waiting on network I/O for that round trip.
type pairingGate struct {
	joiner  *Manager
	entered chan string
	release chan struct{}
	once    sync.Once
}

func newPairingGate(t *testing.T, joiner *Manager) (*pairingGate, string) {
	t.Helper()
	g := &pairingGate{joiner: joiner, entered: make(chan string, 1), release: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(srv.Close)
	t.Cleanup(g.open)
	return g, strings.TrimPrefix(srv.URL, "http://")
}

func (g *pairingGate) open() { g.once.Do(func() { close(g.release) }) }

func (g *pairingGate) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	var env pairingEnvelope
	if json.Unmarshal(body, &env) == nil && env.Phase == "initial" {
		select {
		case g.entered <- env.InviteID:
			<-g.release
		default:
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	g.joiner.handlePairing(w, r)
}

// awaitGate returns the inviteId of the held Initial Exchange request.
func awaitGate(t *testing.T, g *pairingGate) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	select {
	case id := <-g.entered:
		return id
	case <-ctx.Done():
		t.Fatal("P2-ASSERT: initial exchange never reached the joiner")
		return ""
	}
}

// startInviteNode runs the real cluster:invite-node handler against one address
// in the background. The returned function waits for it to finish; cleanup
// releases any held exchange first so a failed test cannot wait on it.
func startInviteNode(t *testing.T, m *Manager, addr string, release func()) (wait func()) {
	t.Helper()
	host, port := splitAddr(addr, 0)
	params, err := json.Marshal(map[string]any{"address": host, "port": port})
	if err != nil {
		t.Fatal(err)
	}
	id := json.RawMessage("41")
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.handleInviteNode(&Message{JSONRPC: "2.0", ID: &id, Method: "cluster:invite-node", Params: params})
	}()
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(2 * pairingHTTPTimeout):
			t.Error("P2-ASSERT: invite-node did not finish during cleanup")
		}
	})
	return func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("P2-ASSERT: invite-node did not finish")
		}
	}
}

// inviteNodeResult decodes the invite-node RPC result from captured frames.
func inviteNodeResult(t *testing.T, capture *terminalNotificationCapture) (state InviteState, pin string) {
	t.Helper()
	if err := capture.codec.Flush(t.Context()); err != nil {
		t.Fatal("could not drain fixture frames")
	}
	dec := json.NewDecoder(bytes.NewReader(capture.frames.Bytes()))
	for {
		var msg Message
		if err := dec.Decode(&msg); errors.Is(err, io.EOF) {
			t.Fatal("P2-ASSERT: no invite-node result")
		} else if err != nil {
			t.Fatal("P2-ASSERT: a captured frame could not be decoded")
		}
		if msg.ID == nil || string(*msg.ID) != "41" {
			continue
		}
		var result struct {
			State InviteState `json:"state"`
			Pin   string      `json:"pin"`
		}
		if msg.Error != nil || json.Unmarshal(msg.Result, &result) != nil {
			t.Fatal("P2-ASSERT: invite-node returned an error")
		}
		return result.State, result.Pin
	}
}

func completionAttempt(m *Manager, inviteID string, msg []byte) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	m.handlePairingCompletion(rec, &pairingEnvelope{InviteID: inviteID, Phase: "completion"}, msg, "127.0.0.1")
	return rec
}

// boundedCompletion is completionAttempt for a moment when the inviter's
// Initial Exchange is waiting on the network: it must answer without waiting
// for that exchange, so blocking on it is a failure rather than a hang.
func boundedCompletion(t *testing.T, m *Manager, inviteID string, msg []byte) *httptest.ResponseRecorder {
	t.Helper()
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- completionAttempt(m, inviteID, msg) }()
	return awaitWithin(t, answered, promptBound, "a completion during setup")
}

// A Completion that arrives while the inviter is still running its Initial
// Exchange must be refused without touching that exchange's protocol state.
// Once setup succeeds and the PIN is published, Completion is accepted.
func TestCompletionWaitsForInitialSetup(t *testing.T) {
	inviter, joiner, capture := newTerminalOutcomeFixture(t)
	gate, addr := newPairingGate(t, joiner)
	wait := startInviteNode(t, inviter, addr, gate.open)
	inviteID := awaitGate(t, gate)

	sess, live := inviter.getSession(inviteID)
	if !live {
		t.Fatal("P2-ASSERT: no inviter session during the initial exchange")
	}
	for _, msg := range [][]byte{nil, []byte(`{"Type":1,"PeerState":0}`)} {
		rec := boundedCompletion(t, inviter, inviteID, msg)
		if rec.Code != http.StatusConflict {
			t.Fatalf("P2-ASSERT: completion during setup got status %d, want 409", rec.Code)
		}
		if strings.Contains(rec.Body.String(), `"msg"`) {
			t.Fatal("P2-ASSERT: completion during setup returned a protocol message")
		}
	}

	gate.open()
	wait()
	state, pin := inviteNodeResult(t, capture)
	if state != inviteStatePending || pin == "" {
		t.Fatalf("P2-ASSERT: initial exchange after refused completion ended %q (pin issued %v)", state, pin != "")
	}
	if current, ok := inviter.getSession(inviteID); !ok || current != sess {
		t.Fatal("P2-ASSERT: the published session is not the one that ran setup")
	}
	sess.mu.Lock()
	serverState := sess.server.State()
	sess.mu.Unlock()
	if serverState != eapnoob.StateWaiting {
		t.Fatalf("P2-ASSERT: inviter protocol state %s after setup, want Waiting", serverState)
	}
	if rec := completionAttempt(inviter, inviteID, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"msg"`) {
		t.Fatalf("P2-ASSERT: completion after setup got status %d, want 200 with a protocol message", rec.Code)
	}
}
