// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package eapnoob

import "testing"

// expectStateMismatch asserts that a message was refused as out of order: a
// terminal ErrStateMismatch, no success, and no transport error.
func expectStateMismatch(t *testing.T, out Outcome, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("Receive returned err %v; an out-of-order message must surface in out.Err", err)
	}
	if out.Err == nil || out.Err.Code != ErrStateMismatch {
		t.Fatalf("out.Err = %v, want code %d (state mismatch)", out.Err, ErrStateMismatch)
	}
	if !out.Done || out.Success {
		t.Fatalf("out Done=%v Success=%v, want a terminal failure", out.Done, out.Success)
	}
}

// A completion message can arrive while the server is waiting for the PIN,
// before its authentication keys exist. Before PIN verification the transcript
// is public, so an empty-key MAC is computable without the PIN and must not
// grant trust.
func TestServerRejectsCompletionBeforeKeysAreDerived(t *testing.T) {
	for _, suite := range []int{1, 2} {
		srv := NewServer(ServerConfig{Cryptosuites: []int{suite}, Dirs: 2}, nil)
		peer := NewPeer(PeerConfig{PreferDir: 2}, nil)
		driveConversation(t, srv, peer)
		if srv.State() != StateWaiting || len(srv.keyM.Kmp) != 0 {
			t.Fatalf("suite %d: server state=%s Kmp=%d, want Waiting with no keys", suite, srv.State(), len(srv.keyM.Kmp))
		}

		macp := srv.suite.computeMAC(nil, 1, srv.in)
		msg, _, err := encode(&wireMessage{
			Type:   intp(typeCompletion),
			PeerId: rawString(srv.peerId),
			MACp:   rawString(b64Encode(macp)),
		})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}

		out, err := srv.Receive(msg)
		expectStateMismatch(t, out, err)
		if srv.State() == StateRegistered {
			t.Fatalf("suite %d: server registered on an empty-key MAC", suite)
		}
	}
}

// A sender can answer discovery with a key-exchange response before
// negotiation selects an algorithm and creates the server's private key.
func TestServerRejectsKeyExchangeBeforeNegotiation(t *testing.T) {
	srv := NewServer(ServerConfig{}, nil)
	if _, err := srv.Start(); err != nil {
		t.Fatalf("server Start: %v", err)
	}
	out, err := srv.Receive([]byte(`{"Type":3,"PKp":{},"Np":""}`))
	expectStateMismatch(t, out, err)
	if srv.State() != StateUnregistered {
		t.Fatalf("server state %s, want Unregistered", srv.State())
	}
}

// A sender can skip negotiation after discovery. The peer must reject its
// key-exchange message before touching the algorithm negotiation selects.
func TestPeerRejectsKeyExchangeBeforeNegotiation(t *testing.T) {
	peer := NewPeer(PeerConfig{}, nil)
	discovery, err := peer.Receive([]byte(`{"Type":1}`))
	if err != nil || discovery.Err != nil {
		t.Fatalf("discovery: err=%v out.Err=%v", err, discovery.Err)
	}
	out, err := peer.Receive([]byte(`{"Type":3,"PKs":{},"Ns":""}`))
	expectStateMismatch(t, out, err)
	if peer.State() != StateUnregistered {
		t.Fatalf("peer state %s, want Unregistered", peer.State())
	}
}

// EAP-Success only means something once the peer has verified the server's
// Completion MAC. Earlier, it must not register the association.
func TestPeerRejectsSuccessBeforeVerifiedCompletion(t *testing.T) {
	srv := NewServer(ServerConfig{Dirs: 2}, nil)
	peer := NewPeer(PeerConfig{PreferDir: 2}, nil)
	driveConversation(t, srv, peer)

	out, err := peer.Receive(resultBytes(eapSuccess))
	expectStateMismatch(t, out, err)
	if peer.State() == StateRegistered {
		t.Fatal("peer registered on an unverified EAP-Success")
	}
	if _, ok, _ := peer.store.Load(peer.peerId); ok {
		t.Fatal("peer stored an association on an unverified EAP-Success")
	}
}

// Any message between the verified Completion and EAP-Success clears the
// verification, a malformed one included.
func TestPeerSuccessNeedsTheCompletionDirectlyBeforeIt(t *testing.T) {
	srv := NewServer(ServerConfig{Dirs: 2}, nil)
	peer := NewPeer(PeerConfig{PreferDir: 2}, nil)
	driveConversation(t, srv, peer)
	peer.completionVerified = true // as after a verified Completion request
	if _, err := peer.Receive([]byte("not json")); err != nil {
		t.Fatalf("malformed input: %v", err)
	}
	out, err := peer.Receive(resultBytes(eapSuccess))
	expectStateMismatch(t, out, err)
}

// negotiatedKeyExchange runs a real server through discovery and negotiation
// and returns its key-exchange request, which the peer has not yet seen.
func negotiatedKeyExchange(t *testing.T, srv *Server, peer *Peer) []byte {
	t.Helper()
	msg, err := srv.Start()
	if err != nil {
		t.Fatalf("server Start: %v", err)
	}
	for range 2 {
		out, err := peer.Receive(msg)
		if err != nil || out.Err != nil || len(out.Send) == 0 {
			t.Fatalf("peer step: err=%v out.Err=%v", err, out.Err)
		}
		if out, err = srv.Receive(out.Send); err != nil || out.Err != nil || len(out.Send) == 0 {
			t.Fatalf("server step: err=%v out.Err=%v", err, out.Err)
		}
		msg = out.Send
	}
	return msg
}

// Key exchange completes the negotiation directly before it. Any message in
// between, valid or not, invalidates that expectation; a failed negotiation
// does not restore it.
func TestPeerRequiresImmediatelyPrecedingNegotiation(t *testing.T) {
	t.Run("valid exchange", func(t *testing.T) {
		srv := NewServer(ServerConfig{Dirs: 2}, nil)
		peer := NewPeer(PeerConfig{PreferDir: 2}, nil)
		out, err := peer.Receive(negotiatedKeyExchange(t, srv, peer))
		if err != nil || out.Err != nil || len(out.Send) == 0 || peer.State() != StateWaiting {
			t.Fatalf("P2-ASSERT: valid key exchange refused (state %s)", peer.State())
		}
	})
	for _, tc := range []struct {
		name        string
		intervening []byte
	}{
		{"discovery", []byte(`{"Type":1}`)},
		{"waiting", []byte(`{"Type":4}`)},
		{"malformed", []byte("not json")},
		{"result", resultBytes(eapFailure)},
		{"failed negotiation", []byte(`{"Type":2,"PeerId":1}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{Dirs: 2}, nil)
			peer := NewPeer(PeerConfig{PreferDir: 2}, nil)
			keyExchange := negotiatedKeyExchange(t, srv, peer)
			if _, err := peer.Receive(tc.intervening); err != nil {
				t.Fatalf("intervening message: %v", err)
			}
			out, err := peer.Receive(keyExchange)
			if err == nil && out.Err == nil {
				t.Fatalf("P2-ASSERT: key exchange accepted after an intervening %s message (state %s)", tc.name, peer.State())
			}
			expectStateMismatch(t, out, err)
			if peer.State() != StateUnregistered {
				t.Fatalf("peer state %s, want Unregistered", peer.State())
			}
		})
	}
}

// completeConversation runs a Completion Exchange and returns the first
// protocol error code either side reports, or 0.
func completeConversation(srv *Server, peer *Peer) int {
	msg, err := srv.Start()
	if err != nil {
		return -1
	}
	for peerTurn := true; ; peerTurn = !peerTurn {
		var out Outcome
		if peerTurn {
			out, err = peer.Receive(msg)
		} else {
			out, err = srv.Receive(msg)
		}
		if err != nil {
			return -1
		}
		if out.Err != nil {
			return out.Err.Code
		}
		if len(out.Send) == 0 {
			return 0
		}
		msg = out.Send
	}
}

// A Negotiation request the peer rejects must leave the identity and
// transcript it already accepted intact, so the association it belongs to can
// still complete. The rejected message also does not satisfy the
// immediate-predecessor rule for a following key exchange.
func TestPeerRejectedNegotiationKeepsAcceptedState(t *testing.T) {
	rejected := []struct {
		name string
		msg  []byte
	}{
		{"missing versions", []byte(`{"Type":2,"PeerId":"replacement-identity"}`)},
		{"no common version", []byte(`{"Type":2,"PeerId":"replacement-identity","Vers":[99],"Cryptosuites":[1],"Dirs":2}`)},
		{"no common cryptosuite", []byte(`{"Type":2,"PeerId":"replacement-identity","Vers":[1],"Cryptosuites":[99],"Dirs":2}`)},
		{"no common direction", []byte(`{"Type":2,"PeerId":"replacement-identity","Vers":[1],"Cryptosuites":[1],"Dirs":9}`)},
	}
	for _, tc := range rejected {
		t.Run("waiting/"+tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{Dirs: 2}, nil)
			peer := NewPeer(PeerConfig{PreferDir: 2}, nil)
			driveConversation(t, srv, peer)
			out, err := peer.Receive(tc.msg)
			if err != nil || out.Err == nil || !out.Done {
				t.Fatalf("P2-ASSERT: %s negotiation was not rejected", tc.name)
			}
			oob, err := srv.OOBOutput()
			if err != nil {
				t.Fatalf("server OOBOutput: %v", err)
			}
			if err := peer.OOBInput(oob); err != nil {
				t.Fatalf("P2-ASSERT: legitimate OOB input was refused after a rejected %s negotiation", tc.name)
			}
			if code := completeConversation(srv, peer); code != 0 {
				t.Fatalf("P2-ASSERT: completion after a rejected %s negotiation failed with protocol error %d", tc.name, code)
			}
			if srv.State() != StateRegistered || peer.State() != StateRegistered {
				t.Fatalf("P2-ASSERT: completion after a rejected %s negotiation ended server %s, peer %s", tc.name, srv.State(), peer.State())
			}
			if srv.Association().PeerId != peer.Association().PeerId {
				t.Fatal("P2-ASSERT: rejected negotiation changed the registered identity")
			}
		})
		t.Run("negotiated/"+tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{Dirs: 2}, nil)
			peer := NewPeer(PeerConfig{PreferDir: 2}, nil)
			keyExchange := negotiatedKeyExchange(t, srv, peer)
			if out, err := peer.Receive(tc.msg); err != nil || out.Err == nil {
				t.Fatalf("P2-ASSERT: %s negotiation was not rejected", tc.name)
			}
			out, err := peer.Receive(keyExchange)
			expectStateMismatch(t, out, err)
		})
	}
}
