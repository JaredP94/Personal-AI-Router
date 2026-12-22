// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net"
	"testing"
	"time"
)

// The broker must preserve both a reported count and its absence. The manager,
// not the relay, decides when a pending invitation has exhausted its attempts.
func TestClusterInviteRetryRelay(t *testing.T) {
	client, front := net.Pipe()
	worker, back := net.Pipe()
	for _, conn := range []net.Conn{client, front, worker, back} {
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	b := &Broker{codec: NewCodec(front)}
	cm := &clusterManagerProcess{peer: NewPeer(NewCodec(back)), onNotify: b.forwardClusterManagerNotification}
	b.setClusterMgr(cm)
	go cm.peer.Serve(nil, cm.handleNotify)
	defer cm.peer.Close()
	caller, service := NewCodec(client), NewCodec(worker)
	defer service.Close()
	defer b.codec.Close()
	id := json.RawMessage(`"client-request"`)
	for _, tc := range []struct{ method, result string }{
		{"cluster:invite-status", `{"inviteId":"fixture","state":"pending"}`},
		{"cluster:respond-to-invite", `{"inviteId":"fixture","state":"pending","attemptsRemaining":2}`},
		{"cluster:invite-status", `{"inviteId":"fixture","state":"pending","attemptsRemaining":1}`},
		{"cluster:respond-to-invite", `{"inviteId":"fixture","state":"failed","reason":"pin-attempts-exhausted"}`},
		{"cluster:invite-status", `{"inviteId":"fixture","state":"failed","reason":"incorrect-pin"}`},
	} {
		params := json.RawMessage(`{"inviteId":"fixture"}`)
		go b.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: tc.method, Params: params})
		req, err := service.Read()
		if err != nil || req.Method != tc.method || !bytes.Equal(req.Params, params) {
			t.Fatalf("%s was not forwarded unchanged", tc.method)
		}
		if err := service.Respond(req.ID, json.RawMessage(tc.result)); err != nil {
			t.Fatal("could not return synthetic invitation")
		}
		response, err := caller.Read()
		if err != nil || response.Error != nil || response.ID == nil || !bytes.Equal(*response.ID, id) || string(response.Result) != tc.result {
			t.Fatalf("%s lost the client ID or altered the manager result", tc.method)
		}
	}
	const terminal = `{"inviteId":"fixture","state":"failed","reason":"pin-attempts-exhausted"}`
	if err := service.Notify("cluster:invite-failed", json.RawMessage(terminal)); err != nil {
		t.Fatal("could not publish synthetic failure")
	}
	push, err := caller.Read()
	if err != nil || push.Method != "cluster:invite-failed" || string(push.Params) != terminal {
		t.Fatal("cluster failure push lost its terminal disposition")
	}
}
