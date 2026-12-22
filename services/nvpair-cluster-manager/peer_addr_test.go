// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// unreachableAddr is in TEST-NET-1 (RFC 5737), which is reserved for
// documentation and routed nowhere, so a connection to it never completes.
const unreachableAddr = "192.0.2.1:14321"

// TestReconcileWithFailsOverToAnAnsweringAddress is the reported defect at the
// cluster layer: a peer's leading address was a direct-connect link this host
// could not reach, so every reconcile burned the full request timeout against it
// while the address that worked sat unused in the same candidate list.
func TestReconcileWithFailsOverToAnAnsweringAddress(t *testing.T) {
	mA, mB := newTestManager(t), newTestManager(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(mA.handleRoster))
	_, port := splitAddr(srv.Listener.Addr().String(), mA.port)
	mA.port = port
	srv.TLS = mA.buildServerTLSConfig()
	srv.StartTLS()
	defer srv.Close()
	pinTrusted(t, mA, mB.identity.NodeUUID, string(mB.identity.CertPEM), mB.identity.CertFingerprint)
	pinTrusted(t, mB, mA.identity.NodeUUID, string(mA.identity.CertPEM), mA.identity.CertFingerprint)
	mA.upsertMember(&ClusterNode{NodeUUID: mB.identity.NodeUUID, ID: "node-b", IPAddress: "127.0.0.1", Port: mB.port, ClusterID: "cluster-1", AdmissionEpoch: 1, State: stateMember})
	mB.upsertMember(&ClusterNode{NodeUUID: mA.identity.NodeUUID, ID: "node-a", IPAddress: "192.0.2.1", Port: port, ClusterID: "cluster-1", AdmissionEpoch: 1, State: stateMember})
	working := strings.TrimPrefix(srv.URL, "https://")
	mB.memMu.Lock()
	mB.members[mA.identity.NodeUUID].addresses.AddressCandidates = []addressCandidate{{Address: working, LearnedAt: time.Now().UnixMilli()}}
	mB.memMu.Unlock()
	outcome, _ := mB.reconcileWith([]string{net.JoinHostPort("192.0.2.1", strconv.Itoa(port)), working}, mA.identity.NodeUUID)
	if outcome != reconcileAccepted {
		t.Fatalf("reconcile outcome = %v, want accepted via the second candidate", outcome)
	}
}

// TestReconcileBudgetCoversTheWholeCandidateWalk: failover is worth one round
// trip, not one per address. Reconcile runs on a heartbeat and the self-removal
// verdict waits on every peer, so a peer whose four published addresses all
// blackhole must cost one budget rather than four.
func TestReconcileBudgetCoversTheWholeCandidateWalk(t *testing.T) {
	m := newTestManagerPort(t, 15041)
	peerUUID, certPEM, fingerprint, _ := makeNode(t, "192.0.2.9")
	pinTrusted(t, m, peerUUID, certPEM, fingerprint)

	blackholed := []string{"192.0.2.1:14321", "192.0.2.2:14321", "192.0.2.3:14321", "192.0.2.4:14321"}
	m.upsertMember(&ClusterNode{NodeUUID: peerUUID, ID: "peer", IPAddress: "192.0.2.1", Port: 14321, State: stateMember})
	m.memMu.Lock()
	for _, addr := range blackholed[1:] {
		m.members[peerUUID].addresses.AddressCandidates = append(m.members[peerUUID].addresses.AddressCandidates, addressCandidate{Address: addr, LearnedAt: time.Now().UnixMilli()})
	}
	m.memMu.Unlock()
	budget := 600 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	start := time.Now()
	outcome, _ := m.reconcileWithin(ctx, blackholed, peerUUID)
	elapsed := time.Since(start)

	if outcome != reconcileUnreachable {
		t.Fatalf("outcome = %v, want unreachable", outcome)
	}
	// Generous headroom over the budget, but far below the four-times-the-budget
	// cost of a per-address deadline.
	if limit := 2 * budget; elapsed > limit {
		t.Fatalf("the walk took %v with a %v budget (limit %v); the budget is being spent per address", elapsed, budget, limit)
	}
}

// Reachability confirmation only reorders hints; authentication remains mTLS.

func TestConfirmedFirst(t *testing.T) {
	addrs := []string{"a:1", "b:1", "c:1"}
	if got := confirmedFirst(addrs, ""); got[0] != "a:1" {
		t.Fatalf("no confirmation should keep the ranking, got %v", got)
	}
	got := confirmedFirst(addrs, "c:1")
	want := []string{"c:1", "a:1", "b:1"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("confirmedFirst = %v, want %v", got, want)
	}
}

// TestReachableEndpointFirstLeadsWithTheAddressThatAnswers: pairing is
// user-initiated and happens once, so it confirms the target rather than failing
// in front of the person who asked for it. It reorders only — an open port is not
// proof of which machine is behind it — so every address stays available.
func TestReachableEndpointFirstLeadsWithTheAddressThatAnswers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	answering := net.JoinHostPort("127.0.0.1", portStr)

	got := newTestManager(t).reachableEndpointFirst(t.Context(), []string{unreachableAddr, answering})
	if len(got) != 2 || got[0] != answering || got[1] != unreachableAddr {
		t.Fatalf("reachableEndpointFirst = %v, want the answering address first and the other retained", got)
	}
}

// TestReachableEndpointFirstSingleCandidateSkipsConfirmation: with one address
// there is nothing to choose between, so pairing must not spend a handshake before
// its own request.
func TestReachableEndpointFirstSingleCandidateSkipsConfirmation(t *testing.T) {
	m := newTestManager(t)
	start := time.Now()
	got := m.reachableEndpointFirst(t.Context(), []string{unreachableAddr})
	if len(got) != 1 || got[0] != unreachableAddr {
		t.Fatalf("reachableEndpointFirst = %v, want [%s]", got, unreachableAddr)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("single candidate took %v, want no connect attempt", elapsed)
	}
}

// pairingProbeServer serves the pairing path with a fixed status and body, and
// counts the requests it received. It stands in for a machine that accepts a
// connection at a published address without being able to pair.
func pairingProbeServer(t *testing.T, status int, body string) (addr string, requests *atomic.Int64) {
	t.Helper()
	requests = &atomic.Int64{}
	mux := http.NewServeMux()
	mux.HandleFunc(pairingPath, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), requests
}

// publishPendingInvite records the pending outbound invite that handleInviteNode
// publishes before it starts walking addresses. The walk re-reads it between
// attempts, so a test that drives the walk directly has to supply it.
func publishPendingInvite(t *testing.T, m *Manager, inviteID string) {
	t.Helper()
	cid, friendly := m.clusterIdentity()
	m.putInvite(&Invite{
		InviteID:            inviteID,
		FromNodeID:          m.identity.NodeID,
		FromNodeUUID:        m.identity.NodeUUID,
		FromNodeName:        m.identity.Name,
		ClusterID:           cid,
		ClusterFriendlyName: friendly,
		State:               inviteStatePending,
		CreatedAt:           time.Now().UnixMilli(),
	})
}

// TestPairingWalksPastAnEndpointThatAnswersButCannotPair is the reported gap. A
// TCP handshake only proves a port is open: identically-wired machines genuinely
// share a direct-connect address, so the endpoint that answers can be the wrong
// machine, and the remaining published addresses must still be tried.
func TestPairingWalksPastAnEndpointThatAnswersButCannotPair(t *testing.T) {
	m := newTestManager(t)
	m.addSelfMember()
	cid, _ := m.clusterIdentity()
	publishPendingInvite(t, m, "inv-walk")

	wrongMachine, wrongHits := pairingProbeServer(t, http.StatusInternalServerError, `{}`)
	alsoBroken, alsoHits := pairingProbeServer(t, http.StatusInternalServerError, `{}`)

	walk := m.pairAtFirstWorkingEndpoint(t.Context(), "inv-walk", frozenAt(wrongMachine, alsoBroken), cid, m.sessGen.Load())
	pin, err := walk.pin, walk.err
	if err == nil {
		t.Fatal("pairing reported success with every endpoint failing")
	}
	if pin != "" {
		t.Fatalf("pin = %q, want empty on failure", pin)
	}
	if got := wrongHits.Load(); got == 0 {
		t.Error("the first published address was never tried")
	}
	if got := alsoHits.Load(); got == 0 {
		t.Error("pairing stopped at the first address that answered; the second was never tried")
	}
}

// TestPairingStopsAtAnExplicitRefusal: a peer that answered and refused refuses at
// every address it has. Walking on would re-ask the same machine and report a
// transport failure over its actual answer.
func TestPairingStopsAtAnExplicitRefusal(t *testing.T) {
	m := newTestManager(t)
	m.addSelfMember()
	cid, _ := m.clusterIdentity()
	publishPendingInvite(t, m, "inv-refused")

	refusing, refusedHits := pairingProbeServer(t, http.StatusConflict,
		`{"rejected":true,"reason":"already-clustered"}`)
	second, secondHits := pairingProbeServer(t, http.StatusInternalServerError, `{}`)

	err := m.pairAtFirstWorkingEndpoint(t.Context(), "inv-refused", frozenAt(refusing, second), cid, m.sessGen.Load()).err
	var rejected *pairingRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("err = %v, want a pairing refusal", err)
	}
	if rejected.reason != "already-clustered" {
		t.Errorf("reason = %q, want already-clustered", rejected.reason)
	}
	if got := refusedHits.Load(); got == 0 {
		t.Error("the refusing address was never asked")
	}
	if got := secondHits.Load(); got != 0 {
		t.Errorf("a refusal must end the pairing, but %d further request(s) were made", got)
	}
}

// TestPairingDoesNotWalkAfterOurOwnClusterIsGone: no address of the peer's can fix
// a teardown on this side, and the abandoned pairing must stay abandoned.
func TestPairingDoesNotWalkAfterOurOwnClusterIsGone(t *testing.T) {
	m := newTestManager(t)
	m.addSelfMember()
	cid, _ := m.clusterIdentity()
	publishPendingInvite(t, m, "inv-gone")

	first, firstHits := pairingProbeServer(t, http.StatusInternalServerError, `{}`)
	second, secondHits := pairingProbeServer(t, http.StatusInternalServerError, `{}`)

	// A stale session generation is what a teardown leaves behind.
	err := m.pairAtFirstWorkingEndpoint(t.Context(), "inv-gone", frozenAt(first, second), cid, m.sessGen.Load()+1).err
	if !errors.Is(err, errPairingClusterGone) {
		t.Fatalf("err = %v, want %v", err, errPairingClusterGone)
	}
	if got := firstHits.Load() + secondHits.Load(); got != 0 {
		t.Errorf("an abandoned pairing made %d request(s); want none", got)
	}
}

// TestPairingStopsWhenTheInviteIsCanceledMidWalk: a cancel that lands while one
// address is being tried must end the pairing, not merely that attempt. The walk
// previously read only the error, which does not describe a cancel, so it advanced
// to the next address and paired the peer the user had just stopped inviting.
func TestPairingStopsWhenTheInviteIsCanceledMidWalk(t *testing.T) {
	m := newTestManager(t)
	m.addSelfMember()
	cid, _ := m.clusterIdentity()
	publishPendingInvite(t, m, "inv-cancel")

	// handleCancelInvite's authoritative section, run while the first address is
	// mid-exchange: the invite goes terminal and the running attempt's session
	// goes with it.
	canceling := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		m.inviteMu.Lock()
		m.finishInvite("inv-cancel", inviteStateCanceled)
		m.deleteSession("inv-cancel")
		m.inviteMu.Unlock()
		http.Error(w, "{}", http.StatusInternalServerError)
	}))
	t.Cleanup(canceling.Close)
	next, nextHits := pairingProbeServer(t, http.StatusInternalServerError, `{}`)

	first := strings.TrimPrefix(canceling.URL, "http://")
	walk := m.pairAtFirstWorkingEndpoint(t.Context(), "inv-cancel", frozenAt(first, next), cid, m.sessGen.Load())
	pin, err := walk.pin, walk.err
	if !errors.Is(err, errPairingAbandoned) {
		t.Fatalf("err = %v, want %v", err, errPairingAbandoned)
	}
	if pin != "" {
		t.Fatalf("pin = %q, want none for a canceled invite", pin)
	}
	if got := nextHits.Load(); got != 0 {
		t.Errorf("the walk made %d request(s) to another address after the invite was canceled; want none", got)
	}
	if inv, ok := m.getInvite("inv-cancel"); !ok || inv.State != inviteStateCanceled {
		t.Fatalf("invite = %+v, want it left canceled", inv)
	}
}

// TestCanceledInviteRefusesLaterSessionRegistration covers the window after the
// walk's pending-state check but before the next address registers its session.
func TestCanceledInviteRefusesLaterSessionRegistration(t *testing.T) {
	m := newTestManager(t)
	m.addSelfMember()
	cid, _ := m.clusterIdentity()
	publishPendingInvite(t, m, "inv-register")
	old := putInviterSession(t, m, "inv-register", cid)
	next := inviterSession("inv-register", cid)
	sessGen := m.sessGen.Load()

	m.inviteMu.Lock()
	started := make(chan struct{})
	registered := make(chan bool, 1)
	go func() {
		close(started)
		registered <- m.registerInviterSession(next, cid, sessGen)
	}()
	<-started
	m.finishInvite("inv-register", inviteStateCanceled)
	m.deleteSession(old.inviteID)
	m.inviteMu.Unlock()

	if <-registered {
		t.Fatal("a later address registered a session after the invite was canceled")
	}
	if _, live := m.getSession("inv-register"); live {
		t.Fatal("a canceled invite retained a pairing session")
	}
}

// TestCanceledInviteIsNotRepublishedByALaterAddress closes the same race one step
// later, where the cancel lands inside an attempt that then succeeds. The walk's
// next attempt registers a session of its own, so a liveness check alone passes;
// writing this attempt's PIN onto the invite captured before the exchange put the
// record back to pending with a fresh PIN, and the joiner could still complete.
func TestCanceledInviteIsNotRepublishedByALaterAddress(t *testing.T) {
	m := newTestManager(t)
	m.addSelfMember()
	cid, _ := m.clusterIdentity()
	publishPendingInvite(t, m, "inv-republish")

	m.inviteMu.Lock()
	m.finishInvite("inv-republish", inviteStateCanceled)
	m.deleteSession("inv-republish")
	m.inviteMu.Unlock()

	// The next address pairs, and registers cleanly: nothing about the session map
	// records that this invite was canceled.
	sess := putInviterSession(t, m, "inv-republish", cid)

	pin := "123456"
	m.inviteMu.Lock()
	recorded, applied := m.withPendingPairing("inv-republish", sess, func(cur *Invite) {
		cur.Pin = &pin
		m.putInvite(cur)
	})
	m.inviteMu.Unlock()

	if applied {
		t.Fatal("a canceled invite was republished by a later address's pairing")
	}
	if recorded != inviteStateCanceled {
		t.Fatalf("recorded state = %q, want %q reported back to the invite request", recorded, inviteStateCanceled)
	}
	inv, ok := m.getInvite("inv-republish")
	if !ok || inv.State != inviteStateCanceled {
		t.Fatalf("invite = %+v, want it left canceled", inv)
	}
	if inv.Pin != nil {
		t.Error("a PIN was published for a canceled invite")
	}
	if _, live := m.getSession("inv-republish"); live {
		t.Error("the pairing session outlived the canceled invite; a Completion could still be served")
	}
}

type walkResult struct {
	sess *pairingSession
	pin  string
	err  error
}

// supersededWalkFixture is an inviter listening for Completion on its own
// loopback port, a pending outbound invite, a first address that fails its
// Initial Exchange after the test observes that attempt's session, and a gated
// real joiner at the second address.
type supersededWalkFixture struct {
	inviter, joiner *Manager
	capture         *terminalNotificationCapture
	gate            *pairingGate
	first, second   string
	firstHit        chan *pairingSession
	onFirst         func()
	id, cid         string
}

func newSupersededWalkFixture(t *testing.T, id string) *supersededWalkFixture {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_, port := splitAddr(ln.Addr().String(), 0)
	f := &supersededWalkFixture{inviter: newTestManagerPort(t, port), id: id, firstHit: make(chan *pairingSession, 1)}
	inviterSrv := httptest.NewUnstartedServer(http.HandlerFunc(f.inviter.handlePairing))
	_ = inviterSrv.Listener.Close()
	inviterSrv.Listener = ln
	inviterSrv.Start()
	t.Cleanup(inviterSrv.Close)
	f.inviter.addSelfMember()
	f.capture = captureNotifications(t, f.inviter)
	f.cid, _ = f.inviter.clusterIdentity()
	publishPendingInvite(t, f.inviter, id)

	var once sync.Once
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var env pairingEnvelope
		if json.Unmarshal(body, &env) != nil || env.Phase != "initial" {
			respondPairing(w, nil) // best-effort cancel notification
			return
		}
		once.Do(func() {
			sess, _ := f.inviter.getSession(env.InviteID)
			f.firstHit <- sess
			if f.onFirst != nil {
				f.onFirst()
			}
		})
		http.Error(w, "{}", http.StatusInternalServerError)
	}))
	t.Cleanup(first.Close)
	f.first = strings.TrimPrefix(first.URL, "http://")
	f.joiner = testManagerAt(t, t.TempDir(), 14998)
	f.gate, f.second = newPairingGate(t, f.joiner)
	return f
}

// walk starts the real address walk in the background.
func (f *supersededWalkFixture) walk(t *testing.T) <-chan walkResult {
	t.Helper()
	result := make(chan walkResult, 1)
	done := make(chan struct{})
	gen := f.inviter.sessGen.Load()
	ctx := t.Context()
	go func() {
		defer close(done)
		walk := f.inviter.pairAtFirstWorkingEndpoint(ctx, f.id, frozenAt(f.first, f.second), f.cid, gen)
		result <- walkResult{walk.sess, walk.pin, walk.err}
	}()
	t.Cleanup(func() {
		f.gate.open()
		select {
		case <-done:
		case <-time.After(2 * pairingHTTPTimeout):
			t.Error("P2-ASSERT: the address walk did not finish during cleanup")
		}
	})
	return result
}

// cancel runs the real cancel-invite handler. It is called from server and
// helper goroutines, so it does not use the test's T.
func (f *supersededWalkFixture) cancel() {
	params, _ := json.Marshal(cancelInviteParams{InviteID: f.id})
	id := json.RawMessage("77")
	f.inviter.handleCancelInvite(&Message{JSONRPC: "2.0", ID: &id, Params: params})
}

func awaitResult[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	return awaitWithin(t, ch, 10*time.Second, what)
}

// promptBound limits work that must not wait on a held network round trip. It
// is well below pairingHTTPTimeout, so an exchange's own timeout cannot release
// a wrongly held lock first and mask the failure.
const promptBound = 3 * time.Second

func awaitWithin[T any](t *testing.T, ch <-chan T, bound time.Duration, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(bound):
		t.Fatalf("P2-ASSERT: timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func countMethod(t *testing.T, capture *terminalNotificationCapture, method string) int {
	t.Helper()
	count := 0
	for _, msg := range decodedFrames(t, capture) {
		if msg.Method == method {
			count++
		}
	}
	return count
}

// rpcInviteState returns the invitation state an RPC answered to request id,
// and whether it answered with a result rather than an error.
func rpcInviteState(t *testing.T, capture *terminalNotificationCapture, id string) (InviteState, bool) {
	t.Helper()
	for _, msg := range decodedFrames(t, capture) {
		if msg.ID == nil || string(*msg.ID) != id {
			continue
		}
		if msg.Error != nil {
			return "", false
		}
		var result struct {
			State InviteState `json:"state"`
		}
		if json.Unmarshal(msg.Result, &result) != nil {
			t.Fatal("P2-ASSERT: an RPC result could not be decoded")
		}
		return result.State, true
	}
	t.Fatal("P2-ASSERT: the RPC did not answer")
	return "", false
}

// expectNoReopen tears the cluster down and checks that nothing a finished
// pairing still holds can make its invitation pending again.
func (f *supersededWalkFixture) expectNoReopen(t *testing.T, sessions ...*pairingSession) {
	t.Helper()
	if err := f.inviter.teardownClusterLocal(); err != nil {
		t.Fatal(err)
	}
	for _, sess := range sessions {
		if sess == nil {
			continue
		}
		if _, applied := f.inviter.publishInitialSetup(context.Background(), f.id, sess, "000000"); applied {
			t.Fatal("P2-ASSERT: a session published after teardown")
		}
	}
	if rec := completionAttempt(f.inviter, f.id, nil); rec.Code != http.StatusConflict {
		t.Fatalf("P2-ASSERT: completion after teardown got status %d, want 409", rec.Code)
	}
	if inv, ok := f.inviter.getInvite(f.id); ok && inv.State == inviteStatePending {
		t.Fatal("P2-ASSERT: teardown reopened the invitation")
	}
	if _, live := f.inviter.getSession(f.id); live {
		t.Fatal("P2-ASSERT: a session survived teardown")
	}
}

// TestSupersededInitialSessionCannotComplete: the walk replaces the first
// address's failed session with the next address's. Only the active session may
// publish a PIN or complete, exactly one completion commits, a cancel between
// addresses or during the replacement's setup ends the pairing, and teardown
// never reopens the invitation.
func TestSupersededInitialSessionCannotComplete(t *testing.T) {
	t.Run("replacement after first address failure", func(t *testing.T) {
		f := newSupersededWalkFixture(t, "inv-superseded")
		result := f.walk(t)
		obsolete := awaitResult(t, f.firstHit, "the first address")
		awaitGate(t, f.gate)
		active, live := f.inviter.getSession(f.id)
		if obsolete == nil || !live || active == obsolete {
			t.Fatal("P2-ASSERT: the second address did not replace the first session")
		}
		// Mid-setup: nothing completes and the obsolete session cannot publish.
		if rec := boundedCompletion(t, f.inviter, f.id, nil); rec.Code != http.StatusConflict {
			t.Fatalf("P2-ASSERT: completion during replacement setup got status %d, want 409", rec.Code)
		}
		if _, applied := f.inviter.publishInitialSetup(context.Background(), f.id, obsolete, "000000"); applied {
			t.Fatal("P2-ASSERT: the obsolete session published during replacement setup")
		}
		f.gate.open()
		r := awaitResult(t, result, "the walk")
		if r.err != nil || r.sess != active || r.pin == "" {
			t.Fatalf("P2-ASSERT: replacement did not pair (err %v, active %v)", r.err != nil, r.sess == active)
		}
		if _, applied := f.inviter.publishInitialSetup(context.Background(), f.id, obsolete, "000000"); applied {
			t.Fatal("P2-ASSERT: the obsolete session published after replacement setup")
		}
		if current, _ := f.inviter.getSession(f.id); current != active {
			t.Fatal("P2-ASSERT: an obsolete publication attempt displaced the active session")
		}
		if state, applied := f.inviter.publishInitialSetup(context.Background(), f.id, r.sess, r.pin); !applied || state != inviteStatePending {
			t.Fatalf("P2-ASSERT: active session could not publish (state %q)", state)
		}
		if inv, _ := f.inviter.getInvite(f.id); inv.Pin == nil || *inv.Pin != r.pin {
			t.Fatal("P2-ASSERT: the published PIN is not the active session's")
		}

		// The joiner completes against the active session, exactly once.
		joined, ok := f.joiner.getSession(f.id)
		if !ok {
			t.Fatal("P2-ASSERT: joiner has no session to respond with")
		}
		joined.mu.Lock()
		err := f.joiner.runCompletionExchangeLocked(joined, r.pin, false)
		joined.mu.Unlock()
		if err != nil {
			t.Fatal("P2-ASSERT: completion against the active session failed")
		}
		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i := range codes {
			wg.Go(func() { codes[i] = completionAttempt(f.inviter, f.id, nil).Code })
		}
		wg.Wait()
		inv, _ := f.inviter.getInvite(f.id)
		if inv.State != inviteStatePaired || codes[0] != http.StatusOK || codes[1] != http.StatusOK {
			t.Fatalf("P2-ASSERT: duplicate completions after success: state %q, codes %v", inv.State, codes)
		}
		if got := countMethod(t, f.capture, "cluster:pairing-completed"); got != 1 {
			t.Fatalf("P2-ASSERT: %d completions committed, want 1", got)
		}
		if len(f.inviter.trust.List()) != 1 || len(f.inviter.snapshotNodes()) != 2 {
			t.Fatal("P2-ASSERT: completion did not admit exactly one peer")
		}
		f.expectNoReopen(t, obsolete, active)
	})

	t.Run("cancel between addresses", func(t *testing.T) {
		f := newSupersededWalkFixture(t, "inv-cancel-between")
		f.onFirst = func() { f.cancel() }
		result := f.walk(t)
		obsolete := awaitResult(t, f.firstHit, "the first address")
		r := awaitResult(t, result, "the walk")
		if !errors.Is(r.err, errPairingAbandoned) || r.pin != "" {
			t.Fatal("P2-ASSERT: cancel between addresses did not end the walk")
		}
		if state, ok := rpcInviteState(t, f.capture, "77"); !ok || state != inviteStateCanceled {
			t.Fatalf("P2-ASSERT: cancel answered %q (result=%v), want canceled", state, ok)
		}
		select {
		case <-f.gate.entered:
			t.Fatal("P2-ASSERT: the walk contacted the next address after cancel")
		default:
		}
		if state, applied := f.inviter.publishInitialSetup(context.Background(), f.id, obsolete, "000000"); applied || state != inviteStateCanceled {
			t.Fatalf("P2-ASSERT: canceled pairing published or reported %q", state)
		}
		if rec := completionAttempt(f.inviter, f.id, nil); rec.Code != http.StatusConflict {
			t.Fatalf("P2-ASSERT: completion after cancel got status %d, want 409", rec.Code)
		}
		if got := countMethod(t, f.capture, "cluster:pairing-completed"); got != 0 {
			t.Fatalf("P2-ASSERT: %d completions committed after cancel", got)
		}
		f.expectNoReopen(t, obsolete)
	})

	t.Run("cancel during replacement setup", func(t *testing.T) {
		f := newSupersededWalkFixture(t, "inv-cancel-setup")
		result := f.walk(t)
		awaitResult(t, f.firstHit, "the first address")
		awaitGate(t, f.gate)
		active, _ := f.inviter.getSession(f.id)
		canceled := make(chan struct{})
		go func() {
			defer close(canceled)
			f.cancel()
		}()
		// No lock is held across the held round trip, so cancel completes now.
		awaitWithin(t, canceled, promptBound, "cancel while setup waits on the network")
		if inv, ok := f.inviter.getInvite(f.id); !ok || inv.State != inviteStateCanceled {
			t.Fatal("P2-ASSERT: cancel during setup did not cancel the invitation")
		}
		if state, ok := rpcInviteState(t, f.capture, "77"); !ok || state != inviteStateCanceled {
			t.Fatalf("P2-ASSERT: cancel answered %q (result=%v), want canceled", state, ok)
		}
		f.gate.open()
		r := awaitResult(t, result, "the walk")
		if r.sess != nil {
			if state, applied := f.inviter.publishInitialSetup(context.Background(), f.id, r.sess, r.pin); applied || state != inviteStateCanceled {
				t.Fatalf("P2-ASSERT: setup finishing after cancel published or reported %q", state)
			}
		}
		if inv, _ := f.inviter.getInvite(f.id); inv.State != inviteStateCanceled || inv.Pin != nil {
			t.Fatal("P2-ASSERT: canceled invitation was republished")
		}
		if rec := completionAttempt(f.inviter, f.id, nil); rec.Code != http.StatusConflict {
			t.Fatalf("P2-ASSERT: completion after cancel got status %d, want 409", rec.Code)
		}
		f.expectNoReopen(t, active, r.sess)
	})
}
