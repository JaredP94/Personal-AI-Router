// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"strings"
	"testing"
)

// A native stream has ended when its done:true object has arrived whole.
func TestTerminatedFollowsNativeDoneObject(t *testing.T) {
	const partial = `{"model":"m","response":"po","done":false}` + "\n"
	for _, tc := range []struct {
		name, wire string
		want       bool
	}{
		{"final object", partial + `{"model":"m","done":true}` + "\n", true},
		{"still streaming", partial, false},
		{"final object still arriving", partial + `{"model":"m","done":true`, false},
		{"object after the final object", partial + `{"model":"m","done":true}` + "\n" + partial, false},
		{"a later done member wins", partial + `{"done":true,"done":false}` + "\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := readThrough(t, tc.wire, "application/x-ndjson", "/api/generate")
			if got := reader.terminated(); got != tc.want {
				t.Errorf("terminated() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A native object longer than the 64 KiB line bound is never read as the end
// of the stream, intact or not: only a whole object can be trusted, and one
// that long is not held. An /api/generate final object can be that long,
// because it carries the whole context array. Such a request falls back to
// what the proxy did before it recognized markers at all.
func TestNativeObjectBeyondTheLineBoundIsNotAMarker(t *testing.T) {
	prefix := `{"done":true,"context":[` + strings.Repeat("1,", 60000)
	for _, tc := range []struct{ name, wire string }{
		{"intact", prefix + "0]}\n"},
		{"cut off at the end of the body", prefix},
		{"cut off and then a newline", prefix + "\n"},
		{"a later done member is false", prefix + `0],"done":false}` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := readThrough(t, tc.wire, "application/x-ndjson", "/api/generate")
			terminated := reader.terminated()
			if _, err := reader.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("expected the end of the body, got %v", err)
			}
			if terminated || reader.complete {
				t.Errorf("before EOF terminated() = %v, at EOF complete = %v; want neither for an object beyond the line bound", terminated, reader.complete)
			}
		})
	}
}
