// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const inspectionFixture = `{"instanceId":"e6f09cec-7aff-405a-8089-cc24b5e31a33","revision":1,"entries":[{"engine":"ollama","state":"unknown","reason":"no-proof","bundleVersion":"v0.40.15"},{"engine":"llamacpp","state":"blocked","reason":"unsupported"},{"engine":"lmstudio","state":"blocked","reason":"guidance-only"},{"engine":"omlx","state":"blocked","reason":"unsupported"}]}`

type inspectionTestStream struct {
	in          chan []byte
	out         chan []byte
	closed      chan struct{}
	once        sync.Once
	beforeWrite func()
}

func newInspectionTestStream(t *testing.T) *inspectionTestStream {
	s := &inspectionTestStream{in: make(chan []byte, 16), out: make(chan []byte, 16), closed: make(chan struct{})}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func (s *inspectionTestStream) Read(p []byte) (int, error) {
	select {
	case frame := <-s.in:
		if len(frame) > len(p) {
			return 0, io.ErrShortBuffer
		}
		return copy(p, frame), nil
	case <-s.closed:
		return 0, io.EOF
	}
}

func (s *inspectionTestStream) Write(p []byte) (int, error) {
	if s.beforeWrite != nil {
		s.beforeWrite()
	}
	select {
	case s.out <- bytes.Clone(p):
		return len(p), nil
	case <-s.closed:
		return 0, io.ErrClosedPipe
	}
}

func (s *inspectionTestStream) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func inspectionRead[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-memory inspection frame or barrier")
		var zero T
		return zero
	}
}

func (s *inspectionTestStream) next(t *testing.T) Message {
	t.Helper()
	var m Message
	if json.Unmarshal(inspectionRead(t, s.out), &m) != nil {
		t.Fatal("invalid outbound frame")
	}
	return m
}

func inspectionTestCall(b *Broker, method, params string) {
	id := json.RawMessage(`42`)
	b.handleMessage(&Message{Method: method, Params: json.RawMessage(params), ID: &id})
}

func inspectionTestSetup(t *testing.T) (*Broker, *inspectionTestStream, *inspectionTestStream, *rpcWorker) {
	client, worker := newInspectionTestStream(t), newInspectionTestStream(t)
	b := &Broker{codec: NewCodec(client)}
	w := &rpcWorker{peer: NewPeer(NewCodec(worker))}
	pumpDone := make(chan struct{})
	go func() { defer close(pumpDone); w.peer.Serve(nil, nil) }()
	t.Cleanup(func() { w.peer.Close(); inspectionRead(t, pumpDone) })
	return b, client, worker, w
}

func inspectionWorkerReply(t *testing.T, worker *inspectionTestStream, result string) {
	t.Helper()
	m := worker.next(t)
	if m.Method != "engine:inspect-updates" || string(m.Params) != `{}` || m.ID == nil {
		t.Fatal("unexpected worker request")
	}
	worker.in <- []byte(`{"jsonrpc":"2.0","id":` + string(*m.ID) + `,` + result + "}\n")
}

func inspectionIdle(t *testing.T, b *Broker, client *inspectionTestStream) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if b.codec.Flush(ctx) != nil {
		t.Fatal("failed to flush inspection client queue")
	}
	select {
	case <-client.out:
		t.Fatal("unexpected inspection publication")
	default:
	}
}

func inspectionError(t *testing.T, msg Message, code int) {
	t.Helper()
	if msg.Error == nil || msg.Error.Code != code || msg.ID == nil || msg.Result != nil {
		t.Fatalf("expected inspection RPC error %d", code)
	}
}

func inspectionSourceEvent(t *testing.T, msg Message, generation int, ready bool) {
	t.Helper()
	var source struct {
		Generation int
		Ready      bool
	}
	if msg.Method != "broker:engine-updates-source" || msg.Epoch == nil || msg.Seq == nil || msg.ID != nil ||
		json.Unmarshal(msg.Params, &source) != nil || source.Generation != generation || source.Ready != ready {
		t.Fatalf("expected inspection source generation %d ready=%t", generation, ready)
	}
}

func inspectionSnapshotFrame(t *testing.T, msg Message, isEvent bool, generation int) {
	t.Helper()
	raw := msg.Result
	if isEvent {
		raw = msg.Params
		if msg.Method != "broker:engine-updates-changed" || msg.ID != nil || msg.Epoch == nil || msg.Seq == nil {
			t.Fatal("expected stamped broker inspection event")
		}
	} else if msg.ID == nil || msg.Epoch != nil || msg.Seq != nil {
		t.Fatal("expected unstamped broker inspection response")
	}
	var snapshot struct {
		Generation int
		InstanceID string
		Revision   int
		Entries    []json.RawMessage
	}
	if json.Unmarshal(raw, &snapshot) != nil || snapshot.Generation != generation || snapshot.Revision != 1 ||
		snapshot.InstanceID != "e6f09cec-7aff-405a-8089-cc24b5e31a33" || len(snapshot.Entries) != 4 ||
		!bytes.Contains(snapshot.Entries[0], []byte(`"bundleVersion":"v0.40.15"`)) {
		t.Fatalf("expected complete broker inspection snapshot at generation %d", generation)
	}
}

func TestInspectionRelay(t *testing.T) {
	b, client, worker, w := inspectionTestSetup(t)
	_, err := b.launchEngineManager(func(notify func(string, json.RawMessage)) (*rpcWorker, error) {
		notify("engine:ready", json.RawMessage(`{}`))
		return w, nil
	})
	if err != nil {
		t.Fatal("expected engine launch")
	}
	for _, params := range []string{"", `null`, `[]`, `{"engine":"ollama"}`, `{`, `{} null`} {
		inspectionTestCall(b, "broker:inspect-engine-updates", params)
		inspectionError(t, client.next(t), -32602)
	}
	for _, method := range []string{"engine:inspect-updates", "engine:updates-changed"} {
		inspectionTestCall(b, method, `{}`)
		inspectionError(t, client.next(t), -32601)
	}
	inspectionTestCall(b, "broker:inspect-engine-updates", " { \n} ")
	inspectionWorkerReply(t, worker, `"result":`+inspectionFixture)
	inspectionSnapshotFrame(t, client.next(t), false, 1)

	inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
	inspectionWorkerReply(t, worker, `"error":{"code":-32601,"message":"method not found"}`)
	inspectionError(t, client.next(t), -32000)
	for _, malformed := range []string{
		strings.Replace(inspectionFixture, `"revision":1`, `"revision":9007199254740992`, 1),
		strings.Replace(inspectionFixture, `"revision":1`, `"revision":0`, 1),
		strings.Replace(inspectionFixture, `"revision":1`, `"revision":1,"revision":2`, 1),
		strings.Replace(inspectionFixture, `"engine":"llamacpp"`, `"engine":"ollama"`, 1),
		strings.Replace(inspectionFixture, `"reason":"no-proof"`, `"reason":"absent"`, 1),
		strings.Replace(inspectionFixture, `"bundleVersion":"v0.40.15"`, `"bundleVersion":"/local/file"`, 1),
		strings.Replace(inspectionFixture, `"bundleVersion":"v0.40.15"`, `"bundleVersion":null`, 1),
		strings.Replace(inspectionFixture, `"bundleVersion":"v0.40.15"`, `"extra":"/local/file"`, 1),
	} {
		inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
		inspectionWorkerReply(t, worker, `"result":`+malformed)
		inspectionError(t, client.next(t), -32000)
	}
}

func TestInspectionGeneration(t *testing.T) {
	b, client, worker, w := inspectionTestSetup(t)
	inspectionTestCall(b, "engine:subscribe", `{}`)
	_ = client.next(t)
	var oldNotify func(string, json.RawMessage)
	_, err := b.launchEngineManager(func(notify func(string, json.RawMessage)) (*rpcWorker, error) {
		oldNotify = notify
		notify("engine:ready", json.RawMessage(`{}`))
		if msg := client.next(t); msg.Method != "engine:ready" {
			t.Fatal("existing ready subscription lost")
		}
		notify("engine:updates-changed", json.RawMessage(inspectionFixture))
		inspectionIdle(t, b, client)
		inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
		inspectionError(t, client.next(t), -32000)
		return w, nil
	})
	if err != nil {
		t.Fatal("expected engine launch")
	}
	inspectionSourceEvent(t, client.next(t), 1, true)
	oldNotify("engine:updates-changed", json.RawMessage(inspectionFixture))
	inspectionSnapshotFrame(t, client.next(t), true, 1)

	inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
	pending := worker.next(t)
	b.setEngineMgr(nil)
	inspectionSourceEvent(t, client.next(t), 2, false)
	worker.in <- []byte(`{"jsonrpc":"2.0","id":` + string(*pending.ID) + `,"result":` + inspectionFixture + "}\n")
	inspectionError(t, client.next(t), -32000)

	var failedNotify func(string, json.RawMessage)
	_, err = b.launchEngineManager(func(notify func(string, json.RawMessage)) (*rpcWorker, error) {
		failedNotify = notify
		notify("engine:ready", json.RawMessage(`{}`))
		return nil, errors.New("test spawn failure")
	})
	if err == nil {
		t.Fatal("expected spawn failure")
	}
	_ = client.next(t) // legacy ready is not inspection activation
	inspectionSourceEvent(t, client.next(t), 3, false)
	failedNotify("engine:updates-changed", json.RawMessage(inspectionFixture))
	oldNotify("engine:updates-changed", json.RawMessage(inspectionFixture))
	inspectionIdle(t, b, client)

	inspectionTestCall(b, "engine:unsubscribe", `{}`)
	_ = client.next(t)
	var nextNotify func(string, json.RawMessage)
	_, err = b.launchEngineManager(func(notify func(string, json.RawMessage)) (*rpcWorker, error) {
		nextNotify = notify
		return w, nil
	})
	if err != nil {
		t.Fatal("expected replacement launch")
	}
	oldNotify("engine:ready", json.RawMessage(`{}`))
	failedNotify("engine:ready", json.RawMessage(`{}`))
	inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
	inspectionError(t, client.next(t), -32000)
	nextNotify("engine:ready", json.RawMessage(`{}`))
	nextNotify("engine:updates-changed", json.RawMessage(inspectionFixture))
	inspectionIdle(t, b, client)
	inspectionTestCall(b, "engine:subscribe", `{}`)
	_ = client.next(t)
	inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
	inspectionWorkerReply(t, worker, `"result":`+inspectionFixture)
	inspectionSnapshotFrame(t, client.next(t), false, 4)
	oldNotify("engine:updates-changed", json.RawMessage(inspectionFixture))
	oldNotify("engine:updates-changed", json.RawMessage(`{"revision":1}`))
	inspectionIdle(t, b, client)
	w.peer.Close() // loss with no supervisor callback or successor
	inspectionSourceEvent(t, client.next(t), 5, false)
	inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
	inspectionError(t, client.next(t), -32000)
}

func TestInspectionBrokerEventNamesReserved(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		params json.RawMessage
	}{
		{"source", "broker:engine-updates-source", json.RawMessage(`{"generation":9,"ready":true}`)},
		{"snapshot", "broker:engine-updates-changed", json.RawMessage(`{"generation":9,` + inspectionFixture[1:])},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, client, _, w := inspectionTestSetup(t)
			inspectionTestCall(b, "engine:subscribe", `{}`)
			_ = client.next(t)
			var workerNotify func(string, json.RawMessage)
			_, err := b.launchEngineManager(func(notify func(string, json.RawMessage)) (*rpcWorker, error) {
				workerNotify = notify
				notify(tc.method, tc.params)
				inspectionIdle(t, b, client)
				return w, nil
			})
			if err != nil {
				t.Fatal("expected engine launch")
			}
			workerNotify("engine:ready", json.RawMessage(`{}`))
			inspectionSourceEvent(t, client.next(t), 1, true)
			_ = client.next(t) // legacy ready
			workerNotify(tc.method, tc.params)
			b.forwardEngineNotification(tc.method, tc.params)
			inspectionIdle(t, b, client)
		})
	}
}

func TestInspectionClusterCallbackReservesInspectionNames(t *testing.T) {
	for _, subscribed := range []bool{false, true} {
		name := "unsubscribed"
		if subscribed {
			name = "subscribed"
		}
		t.Run(name, func(t *testing.T) {
			b, client, _, _ := inspectionTestSetup(t)
			if subscribed {
				inspectionTestCall(b, "engine:subscribe", `{}`)
				_ = client.next(t)
			}
			cluster := clusterManagerProcess{onNotify: b.forwardClusterManagerNotification}
			for _, method := range []string{inspectionWorkerRequest, inspectionWorkerChanged, inspectionChanged, inspectionSourceChanged} {
				cluster.handleNotify(method, json.RawMessage(`{}`))
			}
			cluster.handleNotify("cluster:invite-received", json.RawMessage(`{}`))
			msg := client.next(t)
			if !msg.IsNotification() || msg.Method != "cluster:invite-received" {
				t.Fatal("cluster callback did not forward only the ordinary cluster event")
			}
			inspectionIdle(t, b, client)
		})
	}
}

func TestInspectionMalformedEventRequiresValidatedRetry(t *testing.T) {
	b, client, worker, w := inspectionTestSetup(t)
	inspectionTestCall(b, "engine:subscribe", `{}`)
	_ = client.next(t)
	var workerNotify func(string, json.RawMessage)
	_, err := b.launchEngineManager(func(notify func(string, json.RawMessage)) (*rpcWorker, error) {
		workerNotify = notify
		return w, nil
	})
	if err != nil {
		t.Fatal("expected engine launch")
	}
	workerNotify("engine:ready", json.RawMessage(`{}`))
	inspectionSourceEvent(t, client.next(t), 1, true)
	_ = client.next(t) // legacy ready
	workerNotify("engine:updates-changed", json.RawMessage(inspectionFixture))
	inspectionSnapshotFrame(t, client.next(t), true, 1)

	inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
	pending := worker.next(t)
	workerNotify("engine:updates-changed", json.RawMessage(`{"revision":1}`))
	inspectionSourceEvent(t, client.next(t), 2, false)
	worker.in <- []byte(`{"jsonrpc":"2.0","id":` + string(*pending.ID) + `,"result":` + inspectionFixture + "}\n")
	inspectionError(t, client.next(t), -32000)

	workerNotify("engine:updates-changed", json.RawMessage(`{"revision":1}`))
	workerNotify("engine:updates-changed", json.RawMessage(inspectionFixture))
	workerNotify("engine:ready", json.RawMessage(`{}`))
	if msg := client.next(t); msg.Method != "engine:ready" {
		t.Fatal("legacy ready must not reactivate inspection")
	}
	inspectionIdle(t, b, client)
	select {
	case <-worker.out:
		t.Fatal("malformed notification triggered an unsolicited inspection request")
	default:
	}

	inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
	inspectionWorkerReply(t, worker, `"result":{"revision":1}`)
	inspectionError(t, client.next(t), -32000)
	inspectionIdle(t, b, client)

	inspectionTestCall(b, "broker:inspect-engine-updates", `{}`)
	inspectionWorkerReply(t, worker, `"result":`+inspectionFixture)
	inspectionSourceEvent(t, client.next(t), 3, true)
	inspectionSnapshotFrame(t, client.next(t), false, 3)
	workerNotify("engine:updates-changed", json.RawMessage(inspectionFixture))
	inspectionSnapshotFrame(t, client.next(t), true, 3)
}

func TestInspectionWorkerWireRejectsBrokerGeneration(t *testing.T) {
	if decodeInspectionSnapshot(json.RawMessage(inspectionFixture)) == nil {
		t.Fatal("valid worker snapshot was rejected")
	}
	for _, tc := range []struct{ name, raw string }{
		{"broker-envelope", `{"generation":1,` + inspectionFixture[1:]},
		{"null-generation", `{"generation":null,` + inspectionFixture[1:]},
		{"duplicate-version", strings.Replace(inspectionFixture, `"bundleVersion":"v0.40.15"`, `"bundleVersion":"v0.40.15","bundleVersion":"v0.40.15"`, 1)},
		{"noncanonical-version", strings.Replace(inspectionFixture, "v0.40.15", "v0.040.15", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if decodeInspectionSnapshot(json.RawMessage(tc.raw)) != nil {
				t.Fatal("invalid worker snapshot was accepted")
			}
		})
	}
}

func TestInspectionGenerationBackpressure(t *testing.T) {
	b, client, _, w := inspectionTestSetup(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var block, unblock sync.Once
	var stall atomic.Bool
	t.Cleanup(func() { unblock.Do(func() { close(release) }) })
	client.beforeWrite = func() {
		if stall.Load() {
			block.Do(func() { close(entered); <-release })
		}
	}
	inspectionTestCall(b, "engine:subscribe", `{}`)
	_ = client.next(t)
	var workerNotify func(string, json.RawMessage)
	_, err := b.launchEngineManager(func(notify func(string, json.RawMessage)) (*rpcWorker, error) {
		workerNotify = notify
		return w, nil
	})
	if err != nil {
		t.Fatal("expected engine launch")
	}
	workerNotify("engine:ready", json.RawMessage(`{}`))
	inspectionSourceEvent(t, client.next(t), 1, true)
	_ = client.next(t) // legacy ready

	// Pause a completed, validated result before final admission. Keep the
	// actual client codec writer stalled while the retirement is queued.
	b.engineMu.Lock()
	fence, active := b.currentInspectionLocked()
	b.engineMu.Unlock()
	snapshot := decodeInspectionSnapshot(json.RawMessage(inspectionFixture))
	if !active || snapshot == nil {
		t.Fatal("expected a valid result awaiting publication")
	}
	stall.Store(true)
	workerNotify("engine:updates-changed", json.RawMessage(inspectionFixture))
	inspectionRead(t, entered)
	retired := make(chan struct{})
	go func() { b.setEngineMgr(nil); close(retired) }()
	inspectionRead(t, retired) // must enqueue without waiting for the writer
	id := json.RawMessage(`42`)
	b.publishInspectionResponse(&id, fence, snapshot)
	unblock.Do(func() { close(release) })
	inspectionSnapshotFrame(t, client.next(t), true, 1)
	inspectionSourceEvent(t, client.next(t), 2, false)
	inspectionError(t, client.next(t), -32000)
}
