// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOllamaModelComparisonKey(t *testing.T) {
	for raw, want := range map[string]string{"": "", "Example": "example:latest", " registry.ollama.ai/library/Example:Latest ": "example:latest", "LIBRARY/Example": "example:latest", "registry.ollama.ai/org/Demo:V2": "org/demo:v2", "Org/Demo": "org/demo:latest", "other.example/library/Demo": "other.example/library/demo:latest", "reg:5000/org/X": "reg:5000/org/x:latest", " Name@sha256:ABC ": "Name@sha256:ABC", "Name@sha256:abc": "Name@sha256:abc"} {
		if got := ollamaModelKey(raw); got != want {
			t.Errorf("%q: got %q want %q", raw, got, want)
		}
	}
}

func TestShowRoutesLookupWithoutWorkload(t *testing.T) {
	for _, tc := range []struct {
		name, body                 string
		status, wrong, stale, good int
	}{
		{"model takes precedence", `{"name":"other","model":"Example"}`, 200, 0, 1, 1},
		{"legacy name", `{"name":"Example"}`, 200, 0, 1, 1},
		{"empty model", `{"name":"Example","model":""}`, 200, 0, 1, 1},
		{"missing owner", `{"model":"absent"}`, 404, 0, 0, 0},
		{"unnamed", `{}`, 422, 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var counters [3]atomic.Int32
			serve := func(i, status int) *httptest.Server {
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					counters[i].Add(1)
					raw, err := io.ReadAll(r.Body)
					if err != nil || string(raw) != tc.body || r.URL.Path != "/api/show" {
						t.Errorf("lookup changed before forwarding")
					}
					w.WriteHeader(status)
					io.WriteString(w, "engine result")
				}))
				t.Cleanup(s.Close)
				return s
			}
			wrong, stale, good := serve(0, 422), serve(1, 404), serve(2, 200)
			d := NewDiscovery()
			d.AddManual(nodeForModel(t, "wrong", wrong.URL, "other"))
			d.AddManual(nodeForModel(t, "stale", stale.URL, "example:latest"))
			d.AddManual(nodeForModel(t, "good", good.URL, "registry.ollama.ai/library/Example:Latest"))
			var wire bytes.Buffer
			p := NewProxy(NewCodec(&wire), d, 0)
			defer p.closeIdleTransports()
			p.SetSelected("wrong")
			p.SetPriority([]string{"stale", "good"})
			w := httptest.NewRecorder()
			p.handleHTTP(w, httptest.NewRequest("POST", "/api/show", strings.NewReader(tc.body)))
			for i, want := range []int{tc.wrong, tc.stale, tc.good} {
				if got := int(counters[i].Load()); got != want {
					t.Errorf("candidate %d got %d hits want %d", i, got, want)
				}
			}
			if w.Code != tc.status || strings.Contains(wire.String(), `"method":"workload:`) {
				t.Fatalf("status %d, expected %d, frames %s", w.Code, tc.status, wire.String())
			}
			if tc.status == 404 {
				if w.Header().Get("Content-Type") != "application/json" || !json.Valid(w.Body.Bytes()) || w.Header().Get("X-Content-Type-Options") != "nosniff" {
					t.Fatal("expected local JSON 404")
				}
			} else if w.Body.String() != "engine result" {
				t.Fatal("engine response changed")
			}
		})
	}
}

func TestOllamaModelListsDeduplicateAliases(t *testing.T) {
	for _, path := range []string{"/api/tags", "/v1/models"} {
		t.Run(path, func(t *testing.T) {
			fixture := func(id, digest string) *httptest.Server {
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if path == "/v1/models" {
						_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": id}}})
					} else {
						_ = json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": id, "digest": digest}}})
					}
				}))
				t.Cleanup(s.Close)
				return s
			}
			a, b := fixture("Example", "first"), fixture("registry.ollama.ai/library/example:latest", "second")
			d := NewDiscovery()
			d.AddManual(nodeFor(t, "a", a.URL))
			d.AddManual(nodeFor(t, "b", b.URL))
			p := testProxy(d, 0)
			defer p.closeIdleTransports()
			p.SetSelected("a")
			w := httptest.NewRecorder()
			p.handleHTTP(w, httptest.NewRequest("GET", path, nil))
			var rows struct {
				Models []struct{ Name, Digest string }
				Data   []struct{ ID string }
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil {
				t.Fatal("invalid list")
			}
			if path == "/v1/models" {
				if len(rows.Data) != 1 || rows.Data[0].ID != "Example" {
					t.Fatalf("data=%+v", rows.Data)
				}
			} else if len(rows.Models) != 1 || rows.Models[0].Name != "Example" || rows.Models[0].Digest != "first" {
				t.Fatalf("models=%+v", rows.Models)
			}
		})
	}
}
