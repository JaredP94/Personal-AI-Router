// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nvpair-shared/noderec"
)

func TestOllamaPullTerminalRecord(t *testing.T) {
	const progress = `{"status":"verifying"}` + "\n"
	const success = `{"status":"success","digest":"fixture"}`
	for _, tc := range []struct {
		name, body, stage, result, errContains string
		keepOpen, cancelOp, cancelCaller       bool
	}{
		{name: "success with open stream", body: progress + success + "\n", keepOpen: true, stage: "done", result: success},
		{name: "empty", stage: "error", errContains: "success"},
		{name: "progress then EOF", body: progress, stage: "error", errContains: "success"},
		{name: "partial success record", body: progress + `{"status":"success"`, stage: "error", errContains: "success"},
		{name: "wrong field name", body: `{"STATUS":"success"}`, stage: "error", errContains: "success"},
		{name: "caller cancelled", body: progress + success + "\n", cancelCaller: true, stage: "error", errContains: "canceled"},
		{name: "done is not a success record", body: `{"status":"done"}`, stage: "error", errContains: "success"},
		{name: "embedded error wins", body: `{"status":"success","error":"no such model"}`, stage: "error", errContains: "no such model"},
		{name: "cancel before buffered success", body: progress + success + "\n", cancelOp: true, stage: "cancelled", result: `{"status":"cancelled"}`},
	} {
		for _, path := range []string{"local", "remote"} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/x-ndjson")
					_, _ = io.WriteString(w, tc.body)
					if tc.keepOpen {
						w.(http.Flusher).Flush()
						<-r.Context().Done()
					}
				}))
				defer engine.Close()
				var out bytes.Buffer
				codec := NewCodec(&out)
				ex := NewExecutor(NewRegistry(), NewReporter(nil), nil, t.TempDir())
				ex.actionTimeout = 2 * time.Second // bounds a regression that waits for EOF
				ex.engines["ollama"] = &engineState{running: true, port: portOf(t, engine.URL), manifest: &Manifest{
					Engine: "ollama", Actions: map[string]Action{pullModelAction: {HTTP: &ActionHTTP{Method: "POST", Path: "/api/pull"}}},
				}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ex.emit = func(method string, params any) {
					if path == "local" {
						_ = codec.Notify(method, params)
					}
					if method == "engine:pull-progress" && params.(map[string]any)["stage"] == "verifying" {
						if tc.cancelCaller {
							cancel()
						}
						if tc.cancelOp && !ex.CancelModelPull("ollama", "fixture", "op") {
							t.Error("active cancel refused")
						}
					}
				}
				id := json.RawMessage("1")
				if path == "local" {
					NewManager(codec, ex, nil).runAction(ctx, &Message{ID: &id, Method: "engine:action", Params: json.RawMessage(`{"engine":"ollama","action":"pull_model","params":{"name":"fixture"},"opId":"op"}`)})
				} else {
					srv, mesh := newToolControlPeer(t, ex, true)
					mgr := NewManager(codec, ex, mesh)
					defer mgr.remoteHTTP.CloseIdle()
					mgr.peers.set([]noderec.DirectoryNode{{HostUUID: "host-server", ClusterUUID: "uuid-server", IP: "127.0.0.1", IdentityVerification: "verified", Trusted: true, PeerRecordID: "record", Services: map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceEngineControl: {Port: listenerPort(t, srv)}}}})
					mgr.runRemote(ctx, &Message{ID: &id, Method: "engine:remote-pull-model", Params: json.RawMessage(`{"engine":"ollama","node":"host-server","model":"fixture","opId":"op"}`)})
				}
				wantStage := tc.stage
				if path == "remote" && tc.cancelCaller {
					wantStage = "interrupted" // the initiator lost its peer stream
				}
				terminals, replies := 0, 0
				dec := json.NewDecoder(&out)
				for dec.More() {
					var msg Message
					if err := dec.Decode(&msg); err != nil {
						t.Fatal(err)
					}
					if msg.ID == nil {
						var ev ProgressEvent
						if err := json.Unmarshal(msg.Params, &ev); err != nil {
							t.Fatal(err)
						}
						switch ev.Stage {
						case "done", "error", "interrupted", "cancelled":
							terminals++
							if ev.Stage != wantStage || ev.OpID != "op" || ev.Model != "fixture" {
								t.Errorf("unexpected terminal progress: %+v", ev)
							}
						}
						continue
					}
					replies++
					if tc.errContains != "" {
						if msg.Error == nil || !strings.Contains(msg.Error.Message, tc.errContains) || len(msg.Result) != 0 {
							t.Errorf("want RPC error containing %q, got error=%+v result=%s", tc.errContains, msg.Error, msg.Result)
						}
						continue
					}
					result := msg.Result
					if path == "remote" && msg.Error == nil {
						var wrapper struct {
							OpID   string          `json:"opId"`
							Result json.RawMessage `json:"result"`
						}
						if err := json.Unmarshal(result, &wrapper); err != nil || wrapper.OpID != "op" {
							t.Fatalf("unexpected remote response: %s (%v)", result, err)
						}
						result = wrapper.Result
					}
					if msg.Error != nil || string(result) != tc.result {
						t.Errorf("want result %s, got %s (error=%+v)", tc.result, result, msg.Error)
					}
				}
				if terminals != 1 || replies != 1 {
					t.Errorf("got %d terminal updates and %d RPC replies, want one each", terminals, replies)
				}
			})
		}
	}
}
