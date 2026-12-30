// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"nvpair-shared/noderec"
	"nvpair-ui-broker/relay"
	"nvpair-ui-broker/workloadstore"
)

func TestSetAppInfoPublishesToNodeInfo(t *testing.T) {
	var replies, notifications syncBuffer
	b := &Broker{nodeID: "self", codec: NewCodec(writeOnlyReadWriter{&replies}), regCache: relay.NewRegistrationCache()}
	b.regCache.Register(noderec.RegisterParams{Service: noderec.ServiceOllama, Port: 11434})
	childCodec := NewCodec(writeOnlyReadWriter{&notifications})
	b.setNodeInfo(&nodeInfoProcess{codec: childCodec})

	app := noderec.AppInfo{Version: "1.4.0", LatestVersion: "1.5.0", UpdateStep: "installing"}
	params, err := json.Marshal(app)
	if err != nil {
		t.Fatal(err)
	}
	assertSetAppInfoReply(t, b, &replies, string(params), 0)
	flushAppInfoTestCodec(t, childCodec)
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	assertAppMetadata(t, notifications.Frames(), app, name, map[noderec.ServiceKey]int{noderec.ServiceOllama: 11434})

	notifications.Reset()
	assertSetAppInfoReply(t, b, &replies, string(params), 0)
	for _, invalid := range []struct{ name, params string }{
		{"invalid-step", `{"version":"1.4.0","updateStep":"bad"}`},
		{"wrong-type-latest", `{"version":"1.6.0","latestVersion":123}`},
		{"wrong-type-step", `{"version":"1.6.0","updateStep":[]}`},
		{"wrong-type-version", `{"version":123}`},
		{"null", `null`},
		{"missing", ``},
		{"array", `[]`},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			assertSetAppInfoReply(t, b, &replies, invalid.params, -32602)
		})
	}
	flushAppInfoTestCodec(t, childCodec)
	if n := len(notifications.Frames()); n != 0 {
		t.Fatalf("duplicate or invalid input emitted %d notifications", n)
	}

	b.pushPeerMetadataToNodeInfo()
	flushAppInfoTestCodec(t, childCodec)
	assertAppMetadata(t, notifications.Frames(), app, name, map[noderec.ServiceKey]int{noderec.ServiceOllama: 11434})
}

func TestAppInfoSurvivesNodeInfoRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix stdin capture fixture")
	}
	fixture := filepath.Join(t.TempDir(), "fake-node-info")
	// Keep a copy of the stdout pipe open until EOF on stdin. Otherwise the
	// broker sees stdout close as soon as the fixture redirects it to disk.
	if err := os.WriteFile(fixture, []byte("#!/bin/sh\nexec /bin/cat 3>&1 > \"$0.frames\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var replies syncBuffer
	b := &Broker{
		nodeID: "self", nodeInfoPath: fixture, codec: NewCodec(writeOnlyReadWriter{&replies}),
		regCache: relay.NewRegistrationCache(), workloads: workloadstore.New(),
	}
	// The optional worker is initially absent. The broker's cache must seed
	// both the first child and a replacement without another app:set-info.
	assertSetAppInfoReply(t, b, &replies, `{"version":"1.4.0"}`, 0)
	b.regCache.Register(noderec.RegisterParams{Service: noderec.ServiceNodeInfo, Port: nodeInfoHTTPPort})
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"first", "replacement"} {
		t.Run(label, func(t *testing.T) {
			h, err := b.spawnNodeInfo()
			if err != nil {
				t.Fatal(err)
			}
			p := b.getNodeInfo()
			t.Cleanup(func() { _ = p.stdin.Close() })
			// Notify accepts a queued write. Drain before closing the pipe.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			flushErr := p.codec.Flush(ctx)
			_ = p.stdin.Close()
			select {
			case <-h.Done():
			case <-time.After(5 * time.Second):
				_ = p.cmd.Process.Kill()
				t.Fatal("node-info capture fixture did not exit on EOF")
			}
			if flushErr != nil || !p.cmd.ProcessState.Success() {
				t.Fatalf("fixture flush: %v, child exit: %s", flushErr, p.cmd.ProcessState)
			}
			data, err := os.ReadFile(fixture + ".frames")
			if err != nil {
				t.Fatal(err)
			}
			assertAppMetadata(t, strings.Split(strings.TrimSpace(string(data)), "\n"), noderec.AppInfo{Version: "1.4.0"}, name,
				map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: nodeInfoHTTPPort})
		})
	}
}

func TestAppInfoReachesDesktopNode(t *testing.T) {
	const peer = "peer"
	first := &noderec.AppInfo{Version: "1.4.0", LatestVersion: "1.5.0", UpdateStep: "downloading",
		RemoteUpdates: true, RequestID: strings.Repeat("a", 32)}
	changed := &noderec.AppInfo{Version: "1.4.0", LatestVersion: "1.5.0", UpdateStep: "failed",
		RemoteUpdates: true, RequestID: strings.Repeat("b", 32), StepReason: "busy"}
	for _, source := range []string{"scanner", "manual"} {
		t.Run(source, func(t *testing.T) {
			b := newManualTestBroker(t, peer)
			var client syncBuffer
			b.codec = NewCodec(writeOnlyReadWriter{&client})
			b.subscribed = true
			b.store.SetOnChange(b.emitNodesChanged)
			scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode}
			status := manualStatus(t, b, "peer-manual", "127.0.0.1", peer)
			status.PeerMetadata.Services[noderec.ServiceOllama] = 11434
			apply := func(app *noderec.AppInfo) {
				if source == "scanner" {
					feedScannerApp(t, scanner, scannerAppFixture(b, peer), app)
				} else {
					meta := *status.PeerMetadata
					meta.App = app
					status.PeerMetadata = &meta
					// Exercise validation even on the typed path that does not
					// go through PeerMetadataParams.UnmarshalJSON.
					b.upsertManualNode(status)
				}
			}
			apply(first)
			assertAppDiscovery(t, b, &client, first, true, true)
			apply(changed)
			assertAppDiscovery(t, b, &client, changed, true, true)
			same := *changed
			apply(&same)
			assertAppDiscovery(t, b, &client, changed, true, false)
			switchedOff := *changed
			switchedOff.RemoteUpdates = false
			apply(&switchedOff)
			assertAppDiscovery(t, b, &client, &switchedOff, true, true)
			apply(&noderec.AppInfo{Version: "1.4.0", UpdateStep: "invalid"})
			assertAppDiscovery(t, b, &client, nil, true, true)
			routable := b.relayDir.Snapshot("")
			if len(routable) != 1 || !routable[0].ServicePeer() || routable[0].Services[noderec.ServiceOllama].Port != 11434 || wireApp(t, routable[0]) != nil {
				t.Fatalf("invalid display data changed trusted relay inventory: %+v", routable)
			}
			apply(first)
			assertAppDiscovery(t, b, &client, first, true, true)
			if source == "scanner" {
				feedScannerApp(t, scanner, scannerAppFixture(b, peer), json.RawMessage(`{"version":["1.4.0"]}`))
				assertAppDiscovery(t, b, &client, nil, true, true)
				apply(first)
				assertAppDiscovery(t, b, &client, first, true, true)
			}

			// Withdraw the old source, then deliver a stale worker update.
			// The pinned certificate still exists but the proof no longer holds.
			b.mesh = nil
			b.withdrawUnauthorizedInventory()
			flushAppInfoTestCodec(t, b.codec)
			client.Reset()
			apply(first)
			assertAppDiscovery(t, b, &client, nil, false, true)
		})
	}
	t.Run("scanner source does not borrow from manual", func(t *testing.T) {
		b := newManualTestBroker(t, peer)
		scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode}
		manual := manualStatus(t, b, "peer-manual", "127.0.0.1", peer)
		manual.PeerMetadata.App = first
		b.upsertManualNode(manual)
		feedScannerApp(t, scanner, scannerAppFixture(b, peer), nil)
		nodes := b.store.Snapshot()
		if len(nodes) != 1 || nodes[0].ID != "scanner-peer" || wireApp(t, nodes[0]) != nil {
			t.Fatalf("scanner projection borrowed the manual record: %+v", nodes)
		}
	})
	t.Run("local does not publish app", func(t *testing.T) {
		b := newManualTestBroker(t)
		scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode}
		feedScannerApp(t, scanner, noderec.DirectoryNode{HostUUID: b.nodeID, Name: "local", IdentityVerification: "local", Trusted: true}, first)
		nodes := b.store.Snapshot()
		if len(nodes) != 1 || nodes[0].IdentityVerification != "local" || wireApp(t, nodes[0]) != nil {
			t.Fatalf("local projection contains peer app data: %+v", nodes)
		}
	})
}

func TestAppInfoDoesNotAffectRouting(t *testing.T) {
	const peer = "peer"
	for _, source := range []string{"scanner", "manual"} {
		t.Run(source, func(t *testing.T) {
			b := newManualTestBroker(t, peer)
			var scheduler syncBuffer
			codec := NewCodec(writeOnlyReadWriter{&scheduler})
			b.setScheduler(&rpcWorker{peer: NewPeer(codec)})
			b.store.SetOnChange(b.emitNodesChanged)
			var relayUpdates, peerChanges, telemetryResets int
			b.relayDir.Subscribe(&relay.Subscriber{Send: func([]noderec.DirectoryNode) { relayUpdates++ }})
			proxyCalls := make(chan string, 8)
			b.setProxy(newTelemetryProxyPeer(t, func(c *Codec, msg *Message) {
				proxyCalls <- msg.Method
				_ = c.Respond(msg.ID, struct{}{})
			}))
			scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode,
				onTelemetryRemoved: func(string) { telemetryResets++ }, onNodeProven: func(string) { peerChanges++ }}
			status := manualStatus(t, b, "peer-manual", "127.0.0.1", peer)
			status.PeerMetadata.Services[noderec.ServiceOllama] = 11434
			apply := func(app *noderec.AppInfo) {
				if source == "scanner" {
					feedScannerApp(t, scanner, scannerAppFixture(b, peer), app)
				} else {
					meta := *status.PeerMetadata
					meta.App = app
					status.PeerMetadata = &meta
					b.upsertManualNode(status)
				}
			}
			app := noderec.AppInfo{Version: "1.4.0", LatestVersion: "1.5.0", UpdateStep: "downloading"}
			apply(&app)
			flushAppInfoTestCodec(t, codec)
			if relayUpdates != 1 || len(scheduler.Frames()) != 1 {
				t.Fatalf("initial inventory must wake relay and scheduler; got %d and %d updates", relayUpdates, len(scheduler.Frames()))
			}
			var baseline Message
			if err := json.Unmarshal([]byte(scheduler.Frames()[0]), &baseline); err != nil {
				t.Fatal(err)
			}
			var eligible []AvailableNode
			if err := json.Unmarshal(baseline.Params, &eligible); err != nil || len(eligible) != 1 || eligible[0].HostUUID != peer || baseline.Method != "discovery:nodes-changed" {
				t.Fatalf("invalid scheduler baseline: %s (%v)", baseline.Params, err)
			}
			if eligible[0].App != nil {
				t.Errorf("scheduler payload contains app: %+v", eligible[0].App)
			}
			if source == "manual" {
				select {
				case <-proxyCalls:
				default:
					t.Fatal("initial manual inventory did not reach the proxy")
				}
			}
			telemetrySource := sourceScanner
			if source == "manual" {
				telemetrySource = sourceManual
			}
			now := time.Now()
			b.telemetry.Upsert(telemetrySource, noderec.NodeTelemetry{HostUUID: peer, TelemetryValid: true, SampleSeq: 1}, now)
			peerChanges = 0
			scheduler.Reset()
			relayUpdates = 0
			updated := app
			updated.UpdateStep = "installing"
			apply(&updated)
			flushAppInfoTestCodec(t, codec)
			if relayUpdates != 0 || len(scheduler.Frames()) != 0 || len(proxyCalls) != 0 || telemetryResets != 0 {
				t.Fatalf("app-only update signalled relay=%d scheduler=%d proxy=%d telemetry=%d", relayUpdates, len(scheduler.Frames()), len(proxyCalls), telemetryResets)
			}
			if source == "scanner" && peerChanges != 1 {
				t.Errorf("app-only scanner update called onNodeProven %d times, want 1", peerChanges)
			}
			if samples := b.telemetry.Snapshot(now); len(samples) != 1 || samples[0].HostUUID != peer || samples[0].SampleSeq != 1 {
				t.Fatalf("app-only update disturbed scheduling telemetry: %+v", samples)
			}
			nodes := b.store.Snapshot()
			if len(nodes) != 1 || !reflect.DeepEqual(wireApp(t, nodes[0]), &updated) {
				t.Fatalf("app-only update did not reach desktop projection: %+v", nodes)
			}
		})
	}
}

func scannerAppFixture(b *Broker, peer string) noderec.DirectoryNode {
	proof := "stale-proof"
	if b.mesh != nil {
		proof = b.mesh.PeerRecordID(peer)
	}
	return noderec.DirectoryNode{HostUUID: peer, ClusterUUID: peer, IdentityVerification: "verified", PeerRecordID: proof,
		Trusted: true, Name: "scanner-peer", IP: "127.0.0.1", IPs: []string{"127.0.0.1"},
		Services: map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceNodeInfo: {Port: 14318}, noderec.ServiceOllama: {Port: 11434}}}
}

func feedScannerApp(t *testing.T, scanner *scannerProcess, node noderec.DirectoryNode, app any) {
	t.Helper()
	wire, err := json.Marshal(map[string]any{"node": struct {
		noderec.DirectoryNode
		App any `json:"app,omitempty"`
	}{node, app}})
	if err != nil {
		t.Fatal(err)
	}
	scanner.handleNotify(noderec.NotifyNodeUpdated, wire)
}

func wireApp(t *testing.T, node any) *noderec.AppInfo {
	t.Helper()
	data, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		App *noderec.AppInfo `json:"app"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	return wire.App
}

func assertAppDiscovery(t *testing.T, b *Broker, client *syncBuffer, app *noderec.AppInfo, verified, event bool) {
	t.Helper()
	id := json.RawMessage(`1`)
	b.handleMessage(&Message{Method: "discovery:get-nodes", ID: &id})
	flushAppInfoTestCodec(t, b.codec)
	frames := client.Frames()
	client.Reset()
	want := 1
	if event {
		want++
	}
	if len(frames) != want {
		t.Fatalf("got %d desktop frames, want %d", len(frames), want)
	}
	for i, frame := range frames {
		var msg Message
		if err := json.Unmarshal([]byte(frame), &msg); err != nil {
			t.Fatal(err)
		}
		var nodes []json.RawMessage
		if event && i == 0 {
			if msg.Method != "discovery:nodes-changed" {
				t.Fatalf("method = %q, want discovery:nodes-changed", msg.Method)
			}
			if err := json.Unmarshal(msg.Params, &nodes); err != nil {
				t.Fatal(err)
			}
		} else {
			var result struct {
				Nodes []json.RawMessage `json:"nodes"`
			}
			if msg.ID == nil || string(*msg.ID) != "1" || msg.Error != nil {
				t.Fatalf("expected response to discovery:get-nodes, got %+v", msg)
			}
			if err := json.Unmarshal(msg.Result, &result); err != nil {
				t.Fatal(err)
			}
			nodes = result.Nodes
		}
		if len(nodes) != 1 {
			t.Fatalf("got %d desktop nodes, want 1", len(nodes))
		}
		var node struct {
			Trusted              bool             `json:"trusted"`
			IdentityVerification string           `json:"identityVerification"`
			App                  *noderec.AppInfo `json:"app"`
		}
		if err := json.Unmarshal(nodes[0], &node); err != nil {
			t.Fatal(err)
		}
		if node.Trusted != verified || (node.IdentityVerification == "verified") != verified || !reflect.DeepEqual(node.App, app) {
			t.Fatalf("desktop node verification=%q, trusted=%v, app=%+v; want verified=%v, app=%+v", node.IdentityVerification, node.Trusted, node.App, verified, app)
		}
	}
}

func assertSetAppInfoReply(t *testing.T, b *Broker, replies *syncBuffer, params string, code int) {
	t.Helper()
	replies.Reset()
	id := json.RawMessage(`1`)
	b.handleMessage(&Message{JSONRPC: "2.0", Method: "app:set-info", ID: &id, Params: json.RawMessage(params)})
	flushAppInfoTestCodec(t, b.codec)
	frames := replies.Frames()
	if len(frames) != 1 {
		t.Fatalf("got %d replies, want 1", len(frames))
	}
	var msg Message
	if err := json.Unmarshal([]byte(frames[0]), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.ID == nil || string(*msg.ID) != "1" {
		t.Fatal("response does not match request ID")
	}
	if code == 0 {
		if msg.Error != nil || string(msg.Result) != `{"ok":true}` {
			t.Fatalf("result=%s error=%+v; want ok", msg.Result, msg.Error)
		}
	} else if msg.Error == nil || msg.Error.Code != code {
		t.Fatalf("error=%+v; want code %d", msg.Error, code)
	}
}

func flushAppInfoTestCodec(t *testing.T, codec *Codec) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := codec.Flush(ctx); err != nil {
		t.Fatalf("flush JSON-RPC frames: %v", err)
	}
}

func assertAppMetadata(t *testing.T, frames []string, app noderec.AppInfo, name string, services map[noderec.ServiceKey]int) {
	t.Helper()
	count := 0
	for _, frame := range frames {
		var msg Message
		if err := json.Unmarshal([]byte(frame), &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Method != noderec.MethodSetPeerMetadata {
			continue
		}
		count++
		var got noderec.PeerMetadataParams
		if err := json.Unmarshal(msg.Params, &got); err != nil {
			t.Fatal(err)
		}
		if !msg.IsNotification() || got.HostUUID != "self" || got.Name != name || !maps.Equal(got.Services, services) || got.App == nil || *got.App != app {
			t.Fatalf("unexpected node-info metadata: %+v, app=%+v", got, got.App)
		}
	}
	if count != 1 {
		t.Fatalf("got %d peer metadata notifications, want 1", count)
	}
}
