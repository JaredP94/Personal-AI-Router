// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Hold the final response after the inviter has processed it, but before the
// joiner's handler can publish an outcome. Both sides run the real protocol.
func heldJoinerResponse(t *testing.T, correct, failReply bool) (*Manager, *terminalNotificationCapture, inviteOutcome, func(), <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("could not open fixture listener")
	}
	_, port := splitAddr(ln.Addr().String(), 0)
	inviter := newTestManagerPort(t, port)
	inviter.addSelfMember()
	sent := captureNotifications(t, inviter)
	arrived, release := make(chan struct{}), make(chan struct{})
	markArrived := sync.OnceFunc(func() { close(arrived) })
	unblock := sync.OnceFunc(func() { close(release) })
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env pairingEnvelope
		if json.NewDecoder(r.Body).Decode(&env) != nil {
			t.Error("invalid fixture envelope")
			return
		}
		if env.Phase != "completion" {
			respondPairing(w, nil)
			return
		}
		msg, err := base64.StdEncoding.DecodeString(env.Msg)
		if err != nil {
			t.Error("invalid fixture encoding")
			return
		}
		var wire struct{ Type int }
		_ = json.Unmarshal(msg, &wire)
		rec := httptest.NewRecorder()
		inviter.handlePairingCompletion(rec, &env, msg, "127.0.0.1")
		if !correct && wire.Type == 5 || correct && wire.Type == 6 {
			markArrived()
			<-release
			if failReply {
				w.WriteHeader(http.StatusConflict)
				return
			}
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	t.Cleanup(unblock)

	joiner := testManagerAt(t, t.TempDir(), 14995)
	received := captureNotifications(t, joiner)
	endpoint := newJoinerEndpoint(t, joiner, false, false)
	f := inviteVia(t, inviter, sent, "60", endpoint.addr)
	if f.state != inviteStatePending || len(f.pin) != 6 {
		t.Fatal("expected pending fixture invite")
	}
	pin := f.pin
	if !correct {
		pin = string('0'+(pin[0]-'0'+1)%10) + pin[1:]
	}
	done := startJoinerResponse(joiner, "61", f.inviteID, pin)
	awaitWithin(t, arrived, 4*time.Second, "held fixture response")
	return joiner, received, f, unblock, done
}

func startJoinerResponse(m *Manager, id, inviteID, pin string) <-chan struct{} {
	raw := json.RawMessage(id)
	params, _ := json.Marshal(map[string]any{"inviteId": inviteID, "accept": true, "pin": pin})
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.handleRespondToInvite(&Message{JSONRPC: "2.0", ID: &raw, Method: "cluster:respond-to-invite", Params: params})
	}()
	return done
}

func checkJoinerResponseError(t *testing.T, frames []Message, id string) {
	t.Helper()
	for _, f := range frames {
		if f.ID != nil && string(*f.ID) == id {
			if f.Error == nil || f.Error.Code != codeInvalidState || len(f.Result) != 0 || bytes.Contains(f.Error.Data, []byte(`"attemptsRemaining"`)) {
				t.Error("expected a state error without an invitation result or retry count")
			}
			return
		}
	}
	t.Error("missing response to local submission")
}

func TestJoinerResponseAfterSessionLoss(t *testing.T) {
	for _, tc := range []struct {
		name    string
		correct bool
		failure bool
		replace bool
		lost    bool
	}{
		{name: "success after teardown", correct: true},
		{name: "success after reinitialization", correct: true, replace: true},
		{name: "failure after replacement", failure: true, replace: true},
		{name: "rejection after replacement", replace: true},
		{name: "rejection after session loss", lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, capture, f, unblock, done := heldJoinerResponse(t, tc.correct, tc.failure)
			old, _ := m.getSession(f.inviteID)
			var replacement *pairingSession
			var clusterID string
			if tc.lost {
				m.deleteSessionIfCurrent(old)
			} else if err := m.teardownClusterLocal(); err != nil {
				t.Fatal("could not tear down joiner fixture")
			}
			if tc.replace {
				clusterID = "replacement-cluster"
				activateTestCluster(t, m, clusterID)
				m.addSelfMember()
				if err := m.persistMembersErr(); err != nil {
					t.Fatal("could not persist replacement roster")
				}
				replacement = &pairingSession{inviteID: f.inviteID, role: roleJoiner}
				m.putSession(replacement)
				m.putInvite(&Invite{InviteID: f.inviteID, State: inviteStatePending, ClusterID: clusterID, FromNodeUUID: old.peerPairing.NodeUUID, CreatedAt: time.Now().UnixMilli()})
				m.recordMember(old.peerPairing, statePendingInbound, nil)
			}
			before := len(decodedFrames(t, capture))
			unblock()
			awaitWithin(t, done, 4*time.Second, "local response to finish")
			frames := decodedFrames(t, capture)[before:]
			checkJoinerResponseError(t, frames, "61")
			for _, frame := range frames {
				if frame.ID == nil {
					t.Error("stale response emitted a notification")
				}
			}
			if got, _ := m.clusterIdentity(); got != clusterID || len(m.trust.List()) != 0 {
				t.Error("stale response changed cluster identity or trust")
			}
			inv, hasInvite := m.getInvite(f.inviteID)
			if tc.lost || tc.replace {
				if !hasInvite || inv.State != inviteStatePending || inv.AttemptsRemaining != 0 {
					t.Error("stale response changed the pending invite")
				}
				if member, ok := m.memberByNodeID(old.peerPairing.NodeUUID); !ok || member.State != statePendingInbound {
					t.Error("stale response removed the tentative member")
				}
			} else if hasInvite {
				t.Error("stale response restored a cleared invite")
			}
			if current, _ := m.getSession(f.inviteID); current != replacement {
				t.Error("stale response changed session ownership")
			}
			reloaded := testManagerAt(t, filepath.Dir(m.clusterDir), m.port)
			t.Cleanup(func() { _ = reloaded.codec.Close() })
			cid, _ := reloaded.currentAdmission()
			if _, ok := reloaded.memberByNodeID(old.peerPairing.NodeUUID); ok || cid != clusterID || len(reloaded.trust.List()) != 0 {
				t.Error("stale response changed durable admission, membership or trust")
			}
		})
	}
}

func TestJoinerResponseExpiresBeforeRejectionPublication(t *testing.T) {
	m, capture, f, unblock, done := heldJoinerResponse(t, false, false)
	// Move only the local deadline into the past after the handler's initial
	// deadline check. No sleeps or shortened inviter TTL are needed.
	inv, _ := m.getInvite(f.inviteID)
	inv.CreatedAt = time.Now().Add(-m.effectiveInviteTTL() - time.Second).UnixMilli()
	m.putInvite(inv)
	m.expirePendingInvites(time.Now()) // the sweep skips a locked response
	checkRetryCount(t, m, f.inviteID, 0)
	unblock()
	awaitWithin(t, done, 4*time.Second, "expired response to finish")
	checkJoinerResponseError(t, decodedFrames(t, capture), "61")
	inv, _ = m.getInvite(f.inviteID)
	if inv.State != inviteStateExpired || inv.AttemptsRemaining != 0 {
		t.Error("delayed rejection should expire the invitation without a retry count")
	}
	if _, ok := m.getSession(f.inviteID); ok {
		t.Error("expired invitation retained its session")
	}
	if _, ok := m.memberByNodeID(inv.FromNodeUUID); ok {
		t.Error("expired invitation retained its tentative member")
	}
	if countTerminalNotifications(t, capture, "cluster:invite-expired", f.inviteID, inviteStateExpired, "") != 1 {
		t.Error("expected one expiry notification")
	}
}

func TestJoinerResponseRejectsOverlappingLocalSubmission(t *testing.T) {
	m, capture, f, unblock, done := heldJoinerResponse(t, false, false)
	second := startJoinerResponse(m, "62", f.inviteID, f.pin)
	awaitWithin(t, second, 4*time.Second, "overlapping local submission to return")
	checkJoinerResponseError(t, decodedFrames(t, capture), "62")
	checkRetryCount(t, m, f.inviteID, 0)
	unblock()
	awaitWithin(t, done, 4*time.Second, "first local response to finish")
	checkRetryCount(t, m, f.inviteID, 2)
	if state, ok := acceptVia(t, m, capture, "63", f.inviteID, f.pin); !ok || state != inviteStatePaired {
		t.Fatal("explicit correction after rejection did not pair")
	}
}

func checkReloadedCorrection(t *testing.T, m, peer *Manager) {
	t.Helper()
	reloaded := testManagerAt(t, filepath.Dir(m.clusterDir), m.port)
	t.Cleanup(func() { _ = reloaded.codec.Close() })
	cid, epoch := m.currentAdmission()
	loadedCID, loadedEpoch := reloaded.currentAdmission()
	member, memberFound := reloaded.memberByNodeID(peer.identity.NodeUUID)
	self, selfFound := reloaded.memberByNodeID(m.identity.NodeUUID)
	pin, pinFound := reloaded.trust.Get(peer.identity.NodeUUID)
	if cid == "" || epoch == 0 || loadedCID != cid || loadedEpoch != epoch ||
		!memberFound || member.State != stateMember || member.ClusterID != cid ||
		!selfFound || self.State != stateMember || self.ClusterID != cid || self.AdmissionEpoch != epoch ||
		!pinFound || pin.ClusterID != cid || pin.AdmissionEpoch == 0 || pin.AdmissionEpoch != member.AdmissionEpoch {
		t.Fatal("corrected pairing did not survive reloading admission, membership and trust")
	}
}
