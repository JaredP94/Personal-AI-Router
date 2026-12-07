// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nvpair-shared/prefixhash"
)

const doneCloseBody = `{"model":"model","stream":true,"messages":[{"role":"user","content":"hello"}]}`

// lingeringSSEEngine streams the given SSE frames, flushes them, and then keeps
// its side of the response open until the proxy drops the upstream request. An
// engine does this for real: it sends its terminal marker and only afterwards
// finishes its own bookkeeping and ends the response body.
func lingeringSSEEngine(t *testing.T, frames string) *httptest.Server {
	t.Helper()
	return lingeringEngine(t, "text/event-stream", frames)
}

func lingeringEngine(t *testing.T, contentType, frames string) *httptest.Server {
	t.Helper()
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, frames)
		http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(engine.Close)
	return engine
}

// hangUpAfter sends a streaming chat completion through the proxy and hangs up
// once it has read the SSE event whose data line is `last`.
func hangUpAfter(t *testing.T, proxyURL, last string) {
	t.Helper()
	hangUpOnPathAfterEvent(t, proxyURL+"/v1/chat/completions", doneCloseBody, last)
}

// hangUpOnPathAfterEvent is hangUpOnPathAfter for an SSE stream: it also reads
// the blank line that ends the event `last` belongs to, as an SSE parser does
// before it hands the event to the application.
func hangUpOnPathAfterEvent(t *testing.T, url, body, last string) {
	t.Helper()
	hangUp(t, url, body, last, true)
}

// hangUpOnPathAfter posts body to url, reads the response up to and including
// the line `last`, then closes the connection without waiting for the end of
// the response body.
func hangUpOnPathAfter(t *testing.T, url, body, last string) {
	t.Helper()
	hangUp(t, url, body, last, false)
}

func hangUp(t *testing.T, url, body, last string, readEventEnd bool) {
	t.Helper()
	response, err := http.Post(url, "application/json", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(response.Body)
	seen := false
	for lines.Scan() {
		if lines.Text() == last {
			seen = true
			if readEventEnd && (!lines.Scan() || lines.Text() != "") {
				t.Fatalf("event %q was not followed by a blank line", last)
			}
			break
		}
	}
	_ = response.Body.Close()
	if !seen {
		t.Fatalf("client never received %q", last)
	}
}

// hangUpProxy serves a proxy in front of engine and returns the recorder that
// captures what the proxy reports about each request.
func hangUpProxy(t *testing.T, engine *httptest.Server) (*prRec, *Proxy, *httptest.Server) {
	t.Helper()
	rec := &prRec{}
	discovery := NewDiscovery()
	discovery.AddManual(nodeForModel(t, "node-a", engine.URL, "model"))
	p := NewProxy(NewCodec(rec), discovery, 1235)
	t.Cleanup(p.closeIdleTransports)
	server := httptest.NewServer(http.HandlerFunc(p.handleHTTP))
	t.Cleanup(server.Close)
	return rec, p, server
}

func waitTerminalWorkload(t *testing.T, rec *prRec) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rec.has(`"method":"proxy/request"`) && (rec.has("workload:completed") || rec.has("workload:errored")) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("proxy never finalized the request")
}

// A streaming client is entitled to hang up once it has the terminal SSE
// marker: the OpenAI SDK does exactly that. The engine had delivered the whole
// answer, so the workload completed.
func TestClientHangUpAfterDoneMarkerCompletesWorkload(t *testing.T) {
	engine := lingeringSSEEngine(t, "data: {\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\n"+
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
		"data: [DONE]\n\n")

	rec := &prRec{}
	discovery := NewDiscovery()
	discovery.AddManual(nodeForModel(t, "node-a", engine.URL, "model"))
	p := NewProxy(NewCodec(rec), discovery, 1235)
	defer p.closeIdleTransports()
	server := httptest.NewServer(http.HandlerFunc(p.handleHTTP))
	defer server.Close()

	hangUpAfter(t, server.URL, "data: [DONE]")
	waitTerminalWorkload(t, rec)

	if rec.has("workload:errored") {
		t.Fatal("workload reported failed although the client received the complete stream")
	}
	if got := rec.count("workload:completed"); got != 1 {
		t.Fatalf("workload:completed emitted %d times, want exactly 1", got)
	}
	if rec.has(`"error":"`) {
		t.Fatal("a fully delivered stream was reported with an error")
	}
}

// The engine served the whole response, so its prompt cache is warm and the
// next turn of the conversation should be routed back to it.
func TestClientHangUpAfterDoneMarkerKeepsCacheAffinity(t *testing.T) {
	engine := lingeringSSEEngine(t, "data: {\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\n"+
		"data: [DONE]\n\n")

	rec := &prRec{}
	discovery := NewDiscovery()
	discovery.AddManual(nodeForModel(t, "node-a", engine.URL, "model"))
	p := NewProxy(NewCodec(rec), discovery, 1235)
	defer p.closeIdleTransports()
	server := httptest.NewServer(http.HandlerFunc(p.handleHTTP))
	defer server.Close()

	hangUpAfter(t, server.URL, "data: [DONE]")
	waitTerminalWorkload(t, rec)

	context := prefixhash.Extract(http.MethodPost, "/v1/chat/completions", []byte(doneCloseBody))
	record, ok := p.prt.Lookup("model", context.Full)
	if !ok || record.NodeID != "node-a" {
		t.Fatalf("cache-affinity record = %+v, found = %v; want node-a", record, ok)
	}
}

// The guard for the other direction: a client that leaves before the terminal
// marker did not get its answer, however much of the stream it had read.
func TestClientHangUpBeforeDoneMarkerFailsWorkload(t *testing.T) {
	engine := lingeringSSEEngine(t, "data: {\"choices\":[{\"delta\":{\"content\":\"po\"}}]}\n\n")

	rec := &prRec{}
	discovery := NewDiscovery()
	discovery.AddManual(nodeForModel(t, "node-a", engine.URL, "model"))
	p := NewProxy(NewCodec(rec), discovery, 1235)
	defer p.closeIdleTransports()
	server := httptest.NewServer(http.HandlerFunc(p.handleHTTP))
	defer server.Close()

	hangUpAfter(t, server.URL, `data: {"choices":[{"delta":{"content":"po"}}]}`)
	waitTerminalWorkload(t, rec)

	if got := rec.count("workload:errored"); got != 1 {
		t.Fatalf("workload:errored emitted %d times, want exactly 1", got)
	}
	if rec.has("workload:completed") {
		t.Fatal("workload reported completed although the client left mid-stream")
	}
	context := prefixhash.Extract(http.MethodPost, "/v1/chat/completions", []byte(doneCloseBody))
	if _, ok := p.prt.Lookup("model", context.Full); ok {
		t.Fatal("a truncated stream registered a cache-affinity hint")
	}
}

const (
	responsesCloseBody = `{"model":"model","stream":true,"input":"hello"}`
	messagesCloseBody  = `{"model":"model","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`

	responsesDelta = "event: response.output_text.delta\n" +
		"data: {\"type\": \"response.output_text.delta\", \"delta\": \"pong\"}\n\n"
	messagesDelta = "event: content_block_delta\n" +
		"data: {\"type\": \"content_block_delta\", \"index\": 0, \"delta\": {\"type\": \"text_delta\", \"text\": \"pong\"}}\n\n"
)

// Responses and Messages streams carry no data: [DONE]. Their last event is
// the protocol's terminal marker, and a client may hang up on it the same way.
func TestClientHangUpAfterTerminalEventCompletesWorkload(t *testing.T) {
	cases := []struct {
		name, path, body, frames, last string
	}{
		{
			name: "responses completed", path: "/v1/responses", body: responsesCloseBody,
			frames: responsesDelta + "event: response.completed\n" +
				"data: {\"type\": \"response.completed\", \"response\": {\"status\": \"completed\"}}\n\n",
			last: `data: {"type": "response.completed", "response": {"status": "completed"}}`,
		},
		{
			name: "responses incomplete", path: "/v1/responses", body: responsesCloseBody,
			frames: responsesDelta + "event: response.incomplete\n" +
				"data: {\"type\": \"response.incomplete\", \"response\": {\"status\": \"incomplete\"}}\n\n",
			last: `data: {"type": "response.incomplete", "response": {"status": "incomplete"}}`,
		},
		{
			name: "responses failed", path: "/v1/responses", body: responsesCloseBody,
			frames: responsesDelta + "event: response.failed\n" +
				"data: {\"type\": \"response.failed\", \"response\": {\"status\": \"failed\"}}\n\n",
			last: `data: {"type": "response.failed", "response": {"status": "failed"}}`,
		},
		{
			name: "messages stop", path: "/v1/messages", body: messagesCloseBody,
			frames: messagesDelta + "event: message_stop\ndata: {\"type\": \"message_stop\"}\n\n",
			last:   `data: {"type": "message_stop"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, _, server := hangUpProxy(t, lingeringSSEEngine(t, tc.frames))

			hangUpOnPathAfterEvent(t, server.URL+tc.path, tc.body, tc.last)
			waitTerminalWorkload(t, rec)

			if rec.has("workload:errored") {
				t.Fatal("workload reported failed although the client received the complete stream")
			}
			if got := rec.count("workload:completed"); got != 1 {
				t.Fatalf("workload:completed emitted %d times, want exactly 1", got)
			}
			if rec.has(`"error":"`) {
				t.Fatal("a fully delivered stream was reported with an error")
			}
		})
	}
}

// A client that leaves a Responses or Messages stream part-way did not get its
// answer.
func TestClientHangUpBeforeTerminalEventFailsWorkload(t *testing.T) {
	cases := []struct {
		name, path, body, frames, last string
	}{
		{
			name: "responses", path: "/v1/responses", body: responsesCloseBody, frames: responsesDelta,
			last: `data: {"type": "response.output_text.delta", "delta": "pong"}`,
		},
		{
			name: "messages", path: "/v1/messages", body: messagesCloseBody, frames: messagesDelta,
			last: `data: {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "pong"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, _, server := hangUpProxy(t, lingeringSSEEngine(t, tc.frames))

			hangUpOnPathAfterEvent(t, server.URL+tc.path, tc.body, tc.last)
			waitTerminalWorkload(t, rec)

			if got := rec.count("workload:errored"); got != 1 {
				t.Fatalf("workload:errored emitted %d times, want exactly 1", got)
			}
			if rec.has("workload:completed") {
				t.Fatal("workload reported completed although the client left mid-stream")
			}
		})
	}
}
