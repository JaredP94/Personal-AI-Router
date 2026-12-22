// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"eapnoob"
)

// These fixtures drive the joiner's real pairing handler with recorders and an
// in-memory manager. Each setup session is registered as the handler's first
// request would register it, so no request resolves a local route (which opens
// a UDP socket). Nothing listens, dials or persists. The kept invitations and
// the registration-order setups have no inviter address: it is omitted on
// purpose, in this synthetic in-memory fixture only, where a production
// inviter normally supplies one. A supersession still starts the existing
// inviter notification goroutine, which returns before any I/O when the
// address is empty. Identities are synthetic and generated in memory. Failure
// messages are fixed labels: no invite ID, PIN or payload.

const (
	publicationInviteID = "publication-correlation-marker"
	publicationKeptID   = "publication-kept-marker"
	publicationPeerMark = "publication-peer-marker"
	publicationBound    = 2 * time.Second
)

type publicationFixture struct {
	m       *Manager
	capture *terminalNotificationCapture
	sender  string
	cert    string
}

func newPublicationFixture(t *testing.T) *publicationFixture {
	t.Helper()
	sender, err := newUUIDv4()
	if err != nil {
		t.Fatal("fixture identity")
	}
	cert, _, err := generateLeaf(sender, "inviter.invalid")
	if err != nil {
		t.Fatal("fixture identity")
	}
	m := &Manager{
		port:     defaultPort,
		identity: &NodeIdentity{NodeUUID: "joiner-fixture", NodeID: "joiner-fixture", Name: "Joiner fixture"},
		members:  make(map[string]*ClusterNode),
		invites:  make(map[string]*Invite),
		sessions: make(map[string]*pairingSession),
	}
	capture := &terminalNotificationCapture{}
	capture.codec = NewCodec(struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(nil), &capture.frames})
	m.codec = capture.codec
	t.Cleanup(func() { _ = capture.codec.Close() })
	return &publicationFixture{m: m, capture: capture, sender: sender, cert: string(cert)}
}

// inviterInfo is the synthetic inviter's authenticated PairingInfo.
func (f *publicationFixture) inviterInfo(t *testing.T) map[string]any {
	t.Helper()
	info, err := (&PairingInfo{
		V: pairingInfoVersion, NodeUUID: f.sender, NodeID: "inviter-fixture", Name: "Inviter fixture",
		ClusterID: "fixture-cluster", ClusterFriendlyName: "Fixture", AdmissionEpoch: 1,
		Addr: "192.0.2.10:14321", Cert: f.cert,
	}).toMap()
	if err != nil {
		t.Fatal("fixture identity")
	}
	return info
}

// registerSetup installs a joiner setup session for id, as the first Initial
// Exchange request does after building the joiner's PairingInfo.
func (f *publicationFixture) registerSetup(t *testing.T, id string) *pairingSession {
	t.Helper()
	info, err := (&PairingInfo{
		V: pairingInfoVersion, NodeUUID: f.m.identity.NodeUUID, NodeID: f.m.identity.NodeID,
		Name: f.m.identity.Name, AdmissionEpoch: 1,
	}).toMap()
	if err != nil {
		t.Fatal("fixture identity")
	}
	sess := &pairingSession{inviteID: id, role: roleJoiner, createdAt: time.Now().UnixMilli(),
		peer: newPairingPeer(info), localAdmissionEpoch: 1}
	if registered, _ := f.m.registerJoinerSession(sess); !registered {
		t.Fatal("fixture session registration")
	}
	return sess
}

// keepPublishedInvitation records a shown, still pending invitation from the
// same inviter. It has no inviter address, so nothing could be sent for it.
func (f *publicationFixture) keepPublishedInvitation(id string) *pairingSession {
	pi := &PairingInfo{V: pairingInfoVersion, NodeUUID: f.sender, NodeID: "inviter-fixture",
		Name: "Inviter fixture", ClusterID: "fixture-cluster", AdmissionEpoch: 1}
	now := time.Now().UnixMilli()
	sess := &pairingSession{inviteID: id, role: roleJoiner, createdAt: now, peerPairing: pi, invitedEmitted: true}
	f.m.putSession(sess)
	toID := f.m.identity.NodeID
	f.m.putInvite(&Invite{InviteID: id, FromNodeID: pi.NodeID, FromNodeUUID: f.sender, FromNodeName: pi.Name,
		ToNodeID: &toID, ClusterID: pi.ClusterID, State: inviteStatePending, CreatedAt: now})
	f.m.recordMember(pi, statePendingInbound, nil)
	return sess
}

func (f *publicationFixture) request(t *testing.T, id string, msg []byte) *http.Request {
	t.Helper()
	body, err := json.Marshal(pairingEnvelope{InviteID: id, Phase: "initial", Msg: base64.StdEncoding.EncodeToString(msg)})
	if err != nil {
		t.Fatal("fixture setup round")
	}
	return httptest.NewRequest(http.MethodPost, pairingPath, bytes.NewReader(body))
}

func (f *publicationFixture) post(t *testing.T, id string, msg []byte) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	f.m.handlePairing(rec, f.request(t, id, msg))
	return rec
}

func publicationEnvelope(rec *httptest.ResponseRecorder) (pairingEnvelope, bool) {
	var env pairingEnvelope
	ok := rec.Header().Get("Content-Type") == "application/json" && json.Unmarshal(rec.Body.Bytes(), &env) == nil
	return env, ok
}

// protocolReply returns the protocol message carried by a normal reply.
func protocolReply(rec *httptest.ResponseRecorder) ([]byte, bool) {
	env, ok := publicationEnvelope(rec)
	if rec.Code != http.StatusOK || !ok || env.Rejected || env.Reason != "" || env.Msg == "" {
		return nil, false
	}
	msg, err := base64.StdEncoding.DecodeString(env.Msg)
	return msg, err == nil
}

// publishingRequest answers the setup rounds before the key exchange and
// returns that request: the joiner publishes its invitation while handling it.
func (f *publicationFixture) publishingRequest(t *testing.T, id string, server *eapnoob.Server) []byte {
	t.Helper()
	blob, err := server.Start()
	if err != nil {
		t.Fatal("fixture setup round")
	}
	for range 4 {
		var head struct{ Type int }
		if json.Unmarshal(blob, &head) != nil {
			t.Fatal("fixture setup round")
		}
		if head.Type == 3 {
			return blob
		}
		reply, ok := protocolReply(f.post(t, id, blob))
		if !ok {
			t.Fatal("fixture setup round")
		}
		out, err := server.Receive(reply)
		if err != nil || out.Err != nil || out.Done {
			t.Fatal("fixture inviter rejected setup")
		}
		blob = out.Send
	}
	t.Fatal("fixture setup incomplete")
	return nil
}

type publicationSnapshot struct {
	invites  map[string]*Invite
	sessions map[string]*pairingSession
	nodes    []ClusterNode
}

func (f *publicationFixture) snapshot() publicationSnapshot {
	s := publicationSnapshot{invites: make(map[string]*Invite), sessions: make(map[string]*pairingSession)}
	f.m.memMu.Lock()
	for id, inv := range f.m.invites {
		s.invites[id] = cloneInvite(inv)
	}
	f.m.memMu.Unlock()
	f.m.sessMu.Lock()
	maps.Copy(s.sessions, f.m.sessions)
	f.m.sessMu.Unlock()
	s.nodes = f.m.snapshotNodes()
	return s
}

// expectVeto checks a refused publication's reply: a conflict, never the
// protocol reply that would let the inviter continue.
func expectVeto(t *testing.T, rec *httptest.ResponseRecorder, rejected bool) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Error("veto status")
	}
	env, decoded := publicationEnvelope(rec)
	if rejected {
		if !decoded || !env.Rejected || env.Reason != reasonAlreadyClustered || env.Msg != "" {
			t.Error("refusal envelope")
		}
	} else if decoded && (env.Rejected || env.Msg != "") {
		t.Error("plain conflict envelope")
	}
}

// expectUnpublished checks that a refused publication changed nothing but the
// release of its own setup session (replacement, if any, stays live).
func (f *publicationFixture) expectUnpublished(t *testing.T, before publicationSnapshot, replacement *pairingSession) {
	t.Helper()
	after := f.snapshot()
	for id, inv := range before.invites {
		if id != publicationInviteID && (!reflect.DeepEqual(after.invites[id], inv) || after.sessions[id] != before.sessions[id]) {
			t.Error("kept invitation changed")
		}
	}
	if !reflect.DeepEqual(after.nodes, before.nodes) {
		t.Error("kept invitation changed")
	}
	if !reflect.DeepEqual(after.invites, before.invites) || len(after.sessions) != len(before.sessions)-1+btoi(replacement != nil) {
		t.Error("veto residue")
	}
	if current, live := after.sessions[publicationInviteID]; replacement == nil && live {
		t.Error("veto residue")
	} else if replacement != nil && current != replacement {
		t.Error("replacement session removed")
	}
	if methods := methodsOf(t, decodedFrames(t, f.capture), ""); len(methods) != 0 {
		t.Error("veto notified")
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// awaitPublication joins a handler goroutine within the fixture bound.
func awaitPublication(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-time.After(publicationBound):
		return false
	}
}

// A setup whose inviter information cannot be read is refused with the
// existing bad-request status, releases only its own session, and is logged
// without the invite ID or anything the peer supplied.
func TestJoinerPublicationRejectsInvalidPreparation(t *testing.T) {
	f := newPublicationFixture(t)
	f.keepPublishedInvitation(publicationKeptID)
	f.registerSetup(t, publicationInviteID)
	// Authenticated inviter information whose certificate names another node.
	info := f.inviterInfo(t)
	info["nodeUuid"] = publicationPeerMark
	request := f.publishingRequest(t, publicationInviteID, newPairingServer(info))
	before := f.snapshot()

	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	rec := f.post(t, publicationInviteID, request)
	log.SetOutput(io.Discard)

	if rec.Code != http.StatusBadRequest {
		t.Error("invalid preparation status")
	}
	if s := logs.String(); strings.Contains(s, publicationInviteID) || strings.Contains(s, publicationPeerMark) {
		t.Error("preparation log disclosure")
	}
	// Exactly the one fixed line, whatever prefix the logger adds.
	if lines := strings.Split(strings.TrimSuffix(logs.String(), "\n"), "\n"); len(lines) != 1 ||
		!strings.HasSuffix(lines[0], "pairing: cannot read inviter pairing info") {
		t.Error("preparation log text")
	}
	after := f.snapshot()
	if _, live := after.sessions[publicationInviteID]; live || !reflect.DeepEqual(after.invites, before.invites) ||
		!reflect.DeepEqual(after.nodes, before.nodes) || after.sessions[publicationKeptID] != before.sessions[publicationKeptID] ||
		len(methodsOf(t, decodedFrames(t, f.capture), "")) != 0 {
		t.Error("preparation residue")
	}
}

// A publication vetoed at its final check answers with the existing conflict
// statuses (a structured refusal only when this node is already clustered),
// releases only its own unpublished session, and leaves the same inviter's
// shown invitation, its session, member and notifications untouched.
func TestJoinerPublicationReportsVeto(t *testing.T) {
	teardown := func(t *testing.T, f *publicationFixture) {
		f.m.teardownPending.Store(true)
		t.Cleanup(func() { f.m.teardownPending.Store(false) })
	}
	clustered := func(_ *testing.T, f *publicationFixture) { f.m.setClusterIdentity("joiner-cluster", "Joiner") }
	for _, tc := range []struct {
		name     string
		rejected bool
		arrange  func(*testing.T, *publicationFixture)
	}{
		{"teardown_pending", false, teardown},
		{"already_clustered", true, clustered},
		{"clustered_during_teardown", true, func(t *testing.T, f *publicationFixture) {
			teardown(t, f)
			clustered(t, f)
		}},
		{"recorded_outcome", false, func(_ *testing.T, f *publicationFixture) {
			now := time.Now().UnixMilli()
			f.m.putInvite(&Invite{InviteID: publicationInviteID, FromNodeUUID: f.sender,
				State: inviteStateDeclined, CreatedAt: now, RespondedAt: &now})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublicationFixture(t)
			f.keepPublishedInvitation(publicationKeptID)
			f.registerSetup(t, publicationInviteID)
			request := f.publishingRequest(t, publicationInviteID, newPairingServer(f.inviterInfo(t)))
			tc.arrange(t, f)
			before := f.snapshot()

			rec := f.post(t, publicationInviteID, request)

			expectVeto(t, rec, tc.rejected)
			f.expectUnpublished(t, before, nil)
		})
	}

	// The setup's session is replaced after it was prepared and before it
	// publishes. The stale publication refuses and keeps the replacement.
	t.Run("stale_session", func(t *testing.T) {
		f := newPublicationFixture(t)
		f.keepPublishedInvitation(publicationKeptID)
		sess := f.registerSetup(t, publicationInviteID)
		req := f.request(t, publicationInviteID, f.publishingRequest(t, publicationInviteID, newPairingServer(f.inviterInfo(t))))
		replacement := &pairingSession{inviteID: publicationInviteID, role: roleJoiner, createdAt: time.Now().UnixMilli()}

		// Publication needs the invitation lock; preparation does not.
		f.m.inviteMu.Lock()
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.m.handlePairing(rec, req)
		}()
		// Positive barrier: preparation marks the session under its lock.
		prepared := false
		for deadline := time.Now().Add(publicationBound); !prepared && time.Now().Before(deadline); {
			sess.mu.Lock()
			prepared = sess.invitedEmitted
			sess.mu.Unlock()
			if !prepared {
				time.Sleep(time.Millisecond)
			}
		}
		before := f.snapshot()
		if prepared {
			f.m.putSession(replacement)
		}
		f.m.inviteMu.Unlock()
		if !awaitPublication(done) {
			t.Fatal("fixture join")
		}
		if !prepared {
			t.Fatal("fixture stale barrier")
		}

		expectVeto(t, rec, false)
		f.expectUnpublished(t, before, replacement)
	})
}

// An older invitation from the same inviter that is being accepted holds its
// session lock across network I/O. Publication of a newer one must not wait for
// it: it is refused with a plain conflict, releases every older lock it took,
// and changes nothing. The older locks are sorted by invite ID, so the free one
// is taken before the held one is found busy.
func TestJoinerPublicationVetoesBusyOlderAcceptance(t *testing.T) {
	f := newPublicationFixture(t)
	free := f.keepPublishedInvitation(publicationKeptID + "-a")
	held := f.keepPublishedInvitation(publicationKeptID + "-b")
	f.registerSetup(t, publicationInviteID)
	req := f.request(t, publicationInviteID, f.publishingRequest(t, publicationInviteID, newPairingServer(f.inviterInfo(t))))
	before := f.snapshot()

	held.mu.Lock() // stands in for an acceptance waiting on the network
	rec := httptest.NewRecorder()
	entered, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		close(entered)
		f.m.handlePairing(rec, req)
	}()
	<-entered
	if !awaitPublication(done) {
		// Watchdog: publication is waiting for the held lock. Veto it by
		// teardown before releasing, so the unblocked path can neither
		// supersede nor notify, then join it and restore.
		f.m.teardownPending.Store(true)
		held.mu.Unlock()
		joined := awaitPublication(done)
		f.m.teardownPending.Store(false)
		if !joined {
			t.Fatal("fixture join")
		}
		t.Fatal("busy veto blocked on older lock")
	}
	// The handler answered while this test still held the older lock.
	if held.mu.TryLock() {
		t.Error("busy veto released the caller's lock")
	}
	held.mu.Unlock()
	if !free.mu.TryLock() {
		t.Fatal("busy veto held an older lock")
	}
	free.mu.Unlock()

	expectVeto(t, rec, false)
	f.expectUnpublished(t, before, nil)
}

// A normal publication answers the publishing request with its protocol reply
// and the final setup message with the empty envelope, shows the invitation
// once and keeps its session.
func TestJoinerPublicationAnswersEmptyFinalReply(t *testing.T) {
	f := newPublicationFixture(t)
	sess := f.registerSetup(t, publicationInviteID)
	server := newPairingServer(f.inviterInfo(t))
	reply, ok := protocolReply(f.post(t, publicationInviteID, f.publishingRequest(t, publicationInviteID, server)))
	if !ok {
		t.Fatal("publication reply")
	}
	out, err := server.Receive(reply)
	if err != nil || out.Err != nil || !out.Done || len(out.Send) == 0 {
		t.Fatal("fixture inviter rejected setup")
	}

	final := f.post(t, publicationInviteID, out.Send)

	env, decoded := publicationEnvelope(final)
	if final.Code != http.StatusOK || !decoded || env != (pairingEnvelope{}) {
		t.Error("final reply envelope")
	}
	inv, recorded := f.m.getInvite(publicationInviteID)
	current, live := f.m.getSession(publicationInviteID)
	nodes := f.m.snapshotNodes()
	if !recorded || inv.State != inviteStatePending || inv.FromNodeUUID != f.sender || inv.Pin != nil ||
		!live || current != sess || len(nodes) != 1 || nodes[0].NodeUUID != f.sender || nodes[0].State != statePendingInbound {
		t.Error("publication state")
	}
	methods := methodsOf(t, decodedFrames(t, f.capture), "")
	if len(methods) != 1 || countOf(methodsOf(t, decodedFrames(t, f.capture), publicationInviteID), "cluster:invite-received") != 1 {
		t.Error("publication notifications")
	}
}

// After publication, a recoverable protocol error and repeated setup messages
// keep the shown invitation and its session, and never show it again.
func TestJoinerPublishedSessionSurvivesRecoverableError(t *testing.T) {
	f := newPublicationFixture(t)
	sess := f.registerSetup(t, publicationInviteID)
	server := newPairingServer(f.inviterInfo(t))
	request := f.publishingRequest(t, publicationInviteID, server)
	reply, ok := protocolReply(f.post(t, publicationInviteID, request))
	if !ok {
		t.Fatal("fixture published")
	}
	out, err := server.Receive(reply)
	if err != nil || out.Err != nil || !out.Done || len(out.Send) == 0 {
		t.Fatal("fixture inviter rejected setup")
	}
	final := out.Send
	if f.post(t, publicationInviteID, final).Code != http.StatusOK {
		t.Fatal("fixture published")
	}

	for _, msg := range [][]byte{[]byte("{"), request, final} {
		rec := f.post(t, publicationInviteID, msg)
		if _, decoded := publicationEnvelope(rec); rec.Code != http.StatusOK || !decoded {
			t.Error("recoverable error reply")
		}
		current, live := f.m.getSession(publicationInviteID)
		inv, recorded := f.m.getInvite(publicationInviteID)
		if !live || current != sess || !recorded || inv.State != inviteStatePending {
			t.Error("published session released")
		}
	}
	methods := methodsOf(t, decodedFrames(t, f.capture), "")
	if len(methods) != 1 || methods[0] != "cluster:invite-received" {
		t.Error("duplicate publication")
	}
}

// awaitPrepared waits, under the session lock, for preparation to mark sess as
// shown. It is the positive barrier before publication, which needs the
// invitation lock the caller holds.
func awaitPrepared(sess *pairingSession) bool {
	for deadline := time.Now().Add(publicationBound); time.Now().Before(deadline); {
		sess.mu.Lock()
		prepared := sess.invitedEmitted
		sess.mu.Unlock()
		if prepared {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

// A cancel delivered between preparation and publication is authoritative:
// it records the canceled outcome and drops the session, and publication then
// answers the existing plain conflict, leaves that record unchanged, and shows
// and notifies nothing.
func TestJoinerPublicationGapCancel(t *testing.T) {
	f := newPublicationFixture(t)
	f.keepPublishedInvitation(publicationKeptID)
	sess := f.registerSetup(t, publicationInviteID)
	req := f.request(t, publicationInviteID, f.publishingRequest(t, publicationInviteID, newPairingServer(f.inviterInfo(t))))
	kept := f.snapshot()

	f.m.inviteMu.Lock()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.m.handlePairing(rec, req)
	}()
	prepared := awaitPrepared(sess)
	cancelRec := httptest.NewRecorder()
	if prepared {
		body, _ := json.Marshal(pairingEnvelope{InviteID: publicationInviteID, Phase: "cancel"})
		f.m.handlePairing(cancelRec, httptest.NewRequest(http.MethodPost, pairingPath, bytes.NewReader(body)))
	}
	canceled := f.snapshot()
	f.m.inviteMu.Unlock()
	if !awaitPublication(done) {
		t.Fatal("fixture join")
	}
	if !prepared {
		t.Fatal("fixture stale barrier")
	}

	if env, ok := publicationEnvelope(cancelRec); cancelRec.Code != http.StatusOK || !ok || env != (pairingEnvelope{}) {
		t.Error("gap cancel delivery")
	}
	expectVeto(t, rec, false)
	after := f.snapshot()
	record, recorded := after.invites[publicationInviteID]
	_, live := after.sessions[publicationInviteID]
	if !recorded || record.State != inviteStateCanceled || live || !reflect.DeepEqual(after.invites, canceled.invites) ||
		!reflect.DeepEqual(after.nodes, kept.nodes) || after.sessions[publicationKeptID] != kept.sessions[publicationKeptID] ||
		len(methodsOf(t, decodedFrames(t, f.capture), "")) != 0 {
		t.Error("gap cancel residue")
	}
}

// After a veto, follow-up setup traffic for the vetoed ID, such as an older
// inviter's replay of the publishing request or its final message, is refused
// with an existing status and registers, records and shows nothing.
func TestJoinerPublicationVetoFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*testing.T, *publicationFixture)
	}{
		{"teardown_pending", func(t *testing.T, f *publicationFixture) {
			f.m.teardownPending.Store(true)
			t.Cleanup(func() { f.m.teardownPending.Store(false) })
		}},
		{"already_clustered", func(_ *testing.T, f *publicationFixture) { f.m.setClusterIdentity("joiner-cluster", "Joiner") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublicationFixture(t)
			f.keepPublishedInvitation(publicationKeptID)
			f.registerSetup(t, publicationInviteID)
			request := f.publishingRequest(t, publicationInviteID, newPairingServer(f.inviterInfo(t)))
			tc.arrange(t, f)
			if rec := f.post(t, publicationInviteID, request); rec.Code != http.StatusConflict {
				t.Fatal("veto status")
			}
			before := f.snapshot()

			for _, msg := range [][]byte{request, []byte(`{"eap":"failure"}`)} {
				rec := f.post(t, publicationInviteID, msg)
				if rec.Code != http.StatusBadRequest && rec.Code != http.StatusConflict {
					t.Error("veto follow-up status")
				}
				if env, ok := publicationEnvelope(rec); ok && env.Msg != "" {
					t.Error("veto follow-up status")
				}
			}
			after := f.snapshot()
			if !reflect.DeepEqual(after.invites, before.invites) || !reflect.DeepEqual(after.nodes, before.nodes) ||
				len(after.sessions) != len(before.sessions) || len(methodsOf(t, decodedFrames(t, f.capture), "")) != 0 {
				t.Error("veto follow-up residue")
			}
		})
	}
}

const (
	// The older setup's ID sorts after the newer one's, so invite ID order
	// cannot stand in for registration order.
	registrationOlderID = "publication-order-z-older"
	registrationFreshID = "publication-order-a-fresh"
)

// registrationOrder is two setups from the same inviter, registered older
// first, each prepared up to its publishing request, which is held unsent.
type registrationOrder struct {
	older, fresh             *pairingSession
	olderServer, freshServer *eapnoob.Server
	olderRequest             []byte
	freshRequest             []byte
}

// callbacklessInviterInfo is inviterInfo without the advertised callback
// address, which PairingInfo may omit. The omission is a property of this
// synthetic in-memory fixture only; a production inviter normally supplies
// the address. A session prepared from it has no inviter to signal, so the
// existing decline goroutine a supersession starts returns before any I/O.
func (f *publicationFixture) callbacklessInviterInfo(t *testing.T) map[string]any {
	t.Helper()
	info := f.inviterInfo(t)
	delete(info, "addr")
	return info
}

// registerInOrder registers the older setup, then the newer one, with the
// same creation millisecond so a clock tie cannot order them, and runs each
// to its publishing request in that order.
func (f *publicationFixture) registerInOrder(t *testing.T) registrationOrder {
	t.Helper()
	var s registrationOrder
	s.older = f.registerSetup(t, registrationOlderID)
	s.fresh = f.registerSetup(t, registrationFreshID)
	s.older.mu.Lock()
	stamp := s.older.createdAt
	s.older.mu.Unlock()
	s.fresh.mu.Lock()
	s.fresh.createdAt = stamp
	s.fresh.mu.Unlock()
	s.olderServer = newPairingServer(f.callbacklessInviterInfo(t))
	s.freshServer = newPairingServer(f.callbacklessInviterInfo(t))
	s.olderRequest = f.publishingRequest(t, registrationOlderID, s.olderServer)
	s.freshRequest = f.publishingRequest(t, registrationFreshID, s.freshServer)
	return s
}

// publishHeld delivers a held publishing request and then the final setup
// message the inviter answers with. It reports whether the invitation was
// shown and whether the final message received the empty envelope.
func (f *publicationFixture) publishHeld(t *testing.T, id string, server *eapnoob.Server, request []byte) (shown, finalEmpty bool) {
	t.Helper()
	reply, ok := protocolReply(f.post(t, id, request))
	if !ok {
		return false, false
	}
	out, err := server.Receive(reply)
	if err != nil || out.Err != nil || !out.Done || len(out.Send) == 0 {
		t.Fatal("fixture inviter rejected setup")
	}
	final := f.post(t, id, out.Send)
	env, decoded := publicationEnvelope(final)
	return true, final.Code == http.StatusOK && decoded && env == (pairingEnvelope{})
}

// noCallback reports, under the session lock, that sess holds no inviter
// address to signal and, when published, was prepared without one.
func noCallback(sess *pairingSession, published bool) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if published && sess.peerPairing == nil {
		return false
	}
	return sess.addr == "" && (sess.peerPairing == nil || sess.peerPairing.Addr == "")
}

// completesInMemory drives the Completion Exchange between the joiner's live
// session and the inviter's protocol server directly, with no transport, and
// reports whether both reached Registered.
func completesInMemory(sess *pairingSession, server *eapnoob.Server) bool {
	_, noob, err := generatePIN()
	if err != nil {
		return false
	}
	if _, err := server.OOBOutputWith(noob); err != nil {
		return false
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.peer.OOBInputNoob(noob) != nil {
		return false
	}
	blob, err := server.Start()
	if err != nil {
		return false
	}
	for range 8 {
		out, err := sess.peer.Receive(blob)
		if err != nil || out.Err != nil {
			return false
		}
		if out.Done {
			return out.Success && sess.peer.State() == eapnoob.StateRegistered &&
				server.State() == eapnoob.StateRegistered
		}
		reply, err := server.Receive(out.Send)
		if err != nil || reply.Err != nil {
			return false
		}
		blob = reply.Send
	}
	return false
}

// registrationOrderNotice is one notification as the fixture decoded it.
type registrationOrderNotice struct {
	method   string
	inviteID string
	state    InviteState
	pinShown bool
}

// registrationOrderNotices returns every notification sent so far, in order.
func registrationOrderNotices(t *testing.T, f *publicationFixture) []registrationOrderNotice {
	t.Helper()
	var notices []registrationOrderNotice
	for _, msg := range decodedFrames(t, f.capture) {
		if msg.Method == "" {
			continue
		}
		var inv struct {
			InviteID string
			State    InviteState
			Pin      *string
		}
		if json.Unmarshal(msg.Params, &inv) != nil {
			t.Fatal("fixture notifications")
		}
		notices = append(notices, registrationOrderNotice{msg.Method, inv.InviteID, inv.State, inv.Pin != nil})
	}
	return notices
}

// Two setups from the same inviter are registered older first. Only an
// invitation registered later may supersede a shown one.
//
// delayed_older: the older setup's publishing request is delayed in the
// network after its inviter gave up, and the dismissal sent for it never
// arrives. The newer setup is shown first. When the older request finally
// arrives it is refused with the existing plain conflict, releases only its
// own setup, and leaves the newer invitation, its session, member and
// notification untouched and completable.
//
// newer_replaces: delivered in registration order, the newer invitation
// supersedes the older one as before.
//
// Both inputs omit the inviter's callback address, proven absent before the
// competing delivery, so a supersession, right or wrong, signals nobody.
func TestJoinerPublicationRegistrationOrder(t *testing.T) {
	t.Run("delayed_older", func(t *testing.T) {
		f := newPublicationFixture(t)
		captureLog(t)
		s := f.registerInOrder(t)
		shown, finalEmpty := f.publishHeld(t, registrationFreshID, s.freshServer, s.freshRequest)
		if !shown {
			t.Fatal("newer invitation not shown")
		}
		if !finalEmpty {
			t.Error("newer final reply")
		}
		if !noCallback(s.fresh, true) || !noCallback(s.older, false) {
			t.Fatal("fixture callback address")
		}
		before := f.snapshot()

		rec := f.post(t, registrationOlderID, s.olderRequest)

		if rec.Code != http.StatusConflict {
			t.Fatal("late setup replaced newer invitation")
		}
		expectVeto(t, rec, false)
		after := f.snapshot()
		if _, live := after.sessions[registrationOlderID]; live {
			t.Error("late setup kept its session")
		}
		if _, recorded := after.invites[registrationOlderID]; recorded || !reflect.DeepEqual(after.invites, before.invites) {
			t.Error("late setup published")
		}
		if inv := after.invites[registrationFreshID]; inv == nil || inv.State != inviteStatePending ||
			after.sessions[registrationFreshID] != s.fresh || len(after.sessions) != 1 {
			t.Error("newer invitation not kept")
		}
		if !reflect.DeepEqual(after.nodes, before.nodes) || len(after.nodes) != 1 ||
			after.nodes[0].NodeUUID != f.sender || after.nodes[0].State != statePendingInbound {
			t.Error("newer invitation member changed")
		}
		want := []registrationOrderNotice{{"cluster:invite-received", registrationFreshID, inviteStatePending, false}}
		if !reflect.DeepEqual(registrationOrderNotices(t, f), want) {
			t.Error("newer invitation notifications")
		}
		current, live := f.m.getSession(registrationFreshID)
		if !live || current != s.fresh {
			t.Fatal("newer invitation session replaced")
		}
		if !completesInMemory(current, s.freshServer) {
			t.Error("newer invitation not completable")
		}
	})

	t.Run("newer_replaces", func(t *testing.T) {
		f := newPublicationFixture(t)
		captureLog(t)
		s := f.registerInOrder(t)
		shown, finalEmpty := f.publishHeld(t, registrationOlderID, s.olderServer, s.olderRequest)
		if !shown {
			t.Fatal("older invitation not shown")
		}
		if !finalEmpty {
			t.Error("older final reply")
		}
		if !noCallback(s.older, true) || !noCallback(s.fresh, false) {
			t.Fatal("fixture callback address")
		}

		shown, finalEmpty = f.publishHeld(t, registrationFreshID, s.freshServer, s.freshRequest)

		if !shown {
			t.Fatal("newer setup did not replace older invitation")
		}
		if !finalEmpty {
			t.Error("newer final reply")
		}
		after := f.snapshot()
		if old := after.invites[registrationOlderID]; old == nil || old.State != inviteStateCanceled ||
			old.RespondedAt == nil || old.Pin != nil {
			t.Error("older invitation not canceled")
		}
		if _, live := after.sessions[registrationOlderID]; live {
			t.Error("older session kept")
		}
		if inv := after.invites[registrationFreshID]; inv == nil || inv.State != inviteStatePending ||
			after.sessions[registrationFreshID] != s.fresh || len(after.sessions) != 1 {
			t.Error("newer invitation not available")
		}
		if len(after.nodes) != 1 || after.nodes[0].NodeUUID != f.sender || after.nodes[0].State != statePendingInbound {
			t.Error("newer invitation member")
		}
		want := []registrationOrderNotice{
			{"cluster:invite-received", registrationOlderID, inviteStatePending, false},
			{"cluster:invite-canceled", registrationOlderID, inviteStateCanceled, false},
			{"cluster:invite-received", registrationFreshID, inviteStatePending, false},
		}
		if !reflect.DeepEqual(registrationOrderNotices(t, f), want) {
			t.Error("supersession notifications")
		}
		current, live := f.m.getSession(registrationFreshID)
		if !live || current != s.fresh {
			t.Fatal("newer invitation session replaced")
		}
		if !completesInMemory(current, s.freshServer) {
			t.Error("newer invitation not completable")
		}
	})
}
