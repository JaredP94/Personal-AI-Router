// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"nvpair-shared/proxyguard"
)

func TestBufferedRequestRejectedBeforeDispatch(t *testing.T) {
	var hits atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); _, _ = io.Copy(w, r.Body) }))
	defer engine.Close()
	for _, tc := range []struct {
		name   string
		length int64
		body   io.Reader
		status int
	}{
		{"declared", 33554433, strings.NewReader("x"), 413},
		{"interrupted", -1, io.MultiReader(strings.NewReader("x"), iotest.ErrReader(errors.New("private reader detail"))), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disc := NewDiscovery()
			disc.AddManual(nodeFor(t, "fixture", engine.URL))
			var wire bytes.Buffer
			p := NewProxy(NewCodec(&wire), disc, 11434)
			req := httptest.NewRequest("POST", "/v1/chat/completions", tc.body)
			req.ContentLength = tc.length
			w := httptest.NewRecorder()
			p.handleHTTP(w, req)
			if w.Code != tc.status || hits.Load() != 0 {
				t.Fatalf("status %d, engine calls %d", w.Code, hits.Load())
			}
			var body struct{ Error string }
			if json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error == "" || strings.Contains(body.Error, "private") || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Fatal("invalid rejection", w.Result().Header, body)
			}
			var frame Message
			if err := json.Unmarshal(wire.Bytes(), &frame); err != nil || frame.Method != "proxy/request" {
				t.Fatalf("expected exactly one rejection, got %s", wire.Bytes())
			}
			var ev RequestEvent
			if json.Unmarshal(frame.Params, &ev) != nil || ev.ID == "" || ev.Status != tc.status || ev.Target != "rejected" {
				t.Fatal("invalid rejection event", ev)
			}
		})
	}
}

func TestBufferBodyCountsUnknownLength(t *testing.T) {
	for _, length := range []int64{-1, 1} {
		req := httptest.NewRequest("POST", "/control", strings.NewReader("123456789"))
		req.ContentLength = length
		if got, _, err := bufferBodyAndModel(req, 8); !errors.Is(err, proxyguard.ErrBodyTooLarge) || got != nil {
			t.Fatalf("length %d: want nil bytes and overflow, got %d bytes, %v", length, len(got), err)
		}
	}
}

func TestSetLocalBackendValidatesBeforeReplacing(t *testing.T) {
	var wire bytes.Buffer
	p := NewProxy(NewCodec(&wire), NewDiscovery(), 11434)
	id := json.RawMessage("1")
	for _, tc := range []struct {
		host         string
		port         int
		healthy, bad bool
		want         string
	}{
		{"127.0.0.2", 1234, true, false, "127.0.0.2:1234"},
		{"localhost", 4321, true, false, "127.0.0.1:4321"},
		{"example.invalid", 9876, true, true, "127.0.0.1:4321"},
		{"example.invalid", 0, false, true, "127.0.0.1:4321"},
		{"", 4321, false, false, ""},
		{"::1", 4321, true, false, "[::1]:4321"},
		{"", 0, true, false, ""},
	} {
		wire.Reset()
		params, err := json.Marshal(localBackend{Host: tc.host, Port: tc.port, Healthy: tc.healthy})
		if err != nil {
			t.Fatal(err)
		}
		p.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: "node/set-local-backend", Params: params})
		var resp Message
		if err := json.Unmarshal(wire.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if tc.bad {
			if resp.Error == nil || resp.Error.Code != -32602 {
				t.Fatalf("unexpected rejection: %s", wire.Bytes())
			}
		} else if resp.Error != nil || string(resp.Result) != `{"ok":true}` {
			t.Fatalf("unexpected success response: %s", wire.Bytes())
		}
		u, active := p.localBackendTarget()
		if active != (tc.want != "") || (active && u.Host != tc.want) {
			t.Fatalf("after %q got %v, want %q", tc.host, u, tc.want)
		}
	}
}

func TestBufferedControlBodyPreserved(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) }))
	defer engine.Close()
	disc := NewDiscovery()
	disc.AddManual(nodeFor(t, "fixture", engine.URL))
	w := httptest.NewRecorder()
	testProxy(disc, 11434).handleHTTP(w, httptest.NewRequest("POST", "/control", strings.NewReader("plain bytes")))
	if w.Code != 200 || w.Body.String() != "plain bytes" {
		t.Fatalf("got %d %q", w.Code, w.Body.String())
	}
}
