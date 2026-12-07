// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package proxyroutetest checks the same client-facing contract against each
// independently built proxy. It is imported only by tests.
package proxyroutetest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Owner provides a synthetic node's model advertisement and HTTP endpoint.
type Owner struct{ ID, URL, Model string }

// Router returns a handler with the first node selected and the supplied order
// as its scheduler priority. Notifications are written to the supplied buffer.
type Router func(*testing.T, *bytes.Buffer, ...Owner) http.HandlerFunc

// flushHook lets a test pause a successful flush after the downstream has
// the bytes but before the reverse proxy gets the return value.
type flushHook struct {
	*httptest.ResponseRecorder
	after func()
}

func (w flushHook) FlushError() error {
	w.ResponseRecorder.Flush()
	if w.Body.Len() > 0 {
		w.after()
	}
	return nil
}

func Responses(t *testing.T, router Router) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			body := fmt.Sprintf(`{ "model":"demo", "stream":%t, "input":"sample" }`, stream)
			output, kind := `{"object":"response","output":[]}`, "application/json"
			if stream {
				output, kind = "event: response.completed\ndata: {}\n\n", "text/event-stream"
			}
			var wrong, stale, good atomic.Int32
			serve := func(count *atomic.Int32, code int) *httptest.Server {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					count.Add(1)
					raw, err := io.ReadAll(r.Body)
					if err != nil || string(raw) != body || r.URL.Path != "/v1/responses" {
						t.Error("engine received changed request")
					}
					w.Header().Set("Content-Type", kind)
					w.WriteHeader(code)
					io.WriteString(w, output)
				}))
				t.Cleanup(server.Close)
				return server
			}
			a, b, c := serve(&wrong, 418), serve(&stale, 404), serve(&good, 200)
			var wire bytes.Buffer
			handle := router(t, &wire, Owner{"wrong", a.URL, "other"}, Owner{"stale", b.URL, "demo"}, Owner{"good", c.URL, "demo"})
			w := httptest.NewRecorder()
			handle(w, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body)))
			if w.Code != 200 || w.Body.String() != output || w.Header().Get("Content-Type") != kind || wrong.Load() != 0 || stale.Load() != 1 || good.Load() != 1 {
				t.Fatalf("status=%d hits=%d/%d/%d", w.Code, wrong.Load(), stale.Load(), good.Load())
			}
			dec := json.NewDecoder(&wire)
			id := ""
			started, completed := false, 0
			for dec.More() {
				var msg struct {
					Method string
					Params struct {
						WorkloadInfo struct{ ID, Model, ScheduledOn string }
					}
				}
				if err := dec.Decode(&msg); err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(msg.Method, "workload:") {
					continue
				}
				if msg.Method != "workload:started" && msg.Method != "workload:completed" && msg.Method != "workload:errored" {
					continue
				}
				job := msg.Params.WorkloadInfo
				if job.ID == "" || job.Model != "demo" || (id != "" && id != job.ID) {
					t.Fatal("missing or changed workload identity")
				}
				id = job.ID
				switch msg.Method {
				case "workload:started":
					started = true
				case "workload:completed":
					completed++
					if job.ScheduledOn != "good" {
						t.Fatal("wrong terminal owner")
					}
				default:
					t.Fatal("unexpected failed workload")
				}
			}
			if !started || completed != 1 {
				t.Fatalf("started=%t terminal count=%d", started, completed)
			}
		})
	}
	t.Run("model-less", func(t *testing.T) {
		engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(422)
			io.WriteString(w, "native validation")
		}))
		defer engine.Close()
		var wire bytes.Buffer
		w := httptest.NewRecorder()
		router(t, &wire, Owner{"engine", engine.URL, "demo"})(w, httptest.NewRequest("POST", "/v1/responses", strings.NewReader("{}")))
		if w.Code != 422 || w.Body.String() != "native validation" || strings.Contains(wire.String(), `"method":"workload:`) {
			t.Fatalf("status=%d wire=%s", w.Code, wire.String())
		}
	})
	t.Run("no owner", func(t *testing.T) {
		var wire bytes.Buffer
		w := httptest.NewRecorder()
		router(t, &wire)(w, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"missing"}`)))
		if w.Code != 502 || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Access-Control-Allow-Origin") != "*" || strings.TrimSpace(w.Body.String()) != `{"error":"no available node advertises the requested model"}` {
			t.Fatalf("status=%d headers=%v body=%q", w.Code, w.Header(), w.Body.String())
		}
	})
	t.Run("disconnect during terminal flush", func(t *testing.T) {
		cancelled := make(chan struct{})
		engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: response.completed\ndata: {}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(cancelled)
		}))
		defer engine.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := flushHook{httptest.NewRecorder(), func() {
			cancel()
			select {
			case <-cancelled:
			case <-time.After(3 * time.Second):
				t.Error("cancellation did not reach the upstream during the flush")
			}
		}}
		var wire bytes.Buffer
		handle := router(t, &wire, Owner{"engine", engine.URL, "demo"})
		handle(w, httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", strings.NewReader(`{"model":"demo","stream":true}`)))
		if strings.Count(wire.String(), `"method":"workload:completed"`) != 1 || strings.Contains(wire.String(), `"method":"workload:errored"`) {
			t.Fatal("delivered terminal event did not produce exactly one completed workload")
		}
	})
	t.Run("disconnect after first byte", func(t *testing.T) {
		cancelled := make(chan struct{})
		first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(cancelled)
		}))
		defer first.Close()
		var retries atomic.Int32
		second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { retries.Add(1) }))
		defer second.Close()
		var wire bytes.Buffer
		server := httptest.NewServer(router(t, &wire, Owner{"first", first.URL, "demo"}, Owner{"second", second.URL, "demo"}))
		defer server.Close()
		client := http.Client{Timeout: 3 * time.Second}
		defer client.CloseIdleConnections()
		resp, err := client.Post(server.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"demo","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		var firstByte [1]byte
		_, err = io.ReadFull(resp.Body, firstByte[:])
		resp.Body.Close()
		if err != nil || firstByte[0] != 'd' {
			t.Fatalf("did not receive first event: %v", err)
		}
		select {
		case <-cancelled:
		case <-time.After(3 * time.Second):
			t.Fatal("upstream still running")
		}
		server.Close()
		if retries.Load() != 0 {
			t.Fatal("retried after output")
		}
		var id string
		terminals := 0
		dec := json.NewDecoder(&wire)
		for dec.More() {
			var msg struct {
				Method string
				Params struct{ WorkloadInfo struct{ ID, State string } }
			}
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			switch msg.Method {
			case "workload:started":
				id = msg.Params.WorkloadInfo.ID
			case "workload:completed", "workload:errored":
				terminals++
				if id == "" || msg.Params.WorkloadInfo.ID != id || msg.Method != "workload:errored" || msg.Params.WorkloadInfo.State != "failed" {
					t.Fatal("wrong disconnect terminal", msg)
				}
			}
		}
		if terminals != 1 {
			t.Fatalf("got %d terminal events", terminals)
		}
	})
}
