// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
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
