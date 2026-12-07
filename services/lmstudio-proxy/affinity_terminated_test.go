// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"strings"
	"testing"
)

// readThrough reads wire through an affinity body reader in 32 KiB reads, the
// reverse proxy's copy size, stopping before EOF: the question is what the
// reader has concluded while the engine still holds the response open.
func readThrough(t *testing.T, wire, contentType, path string) *affinityBodyReader {
	t.Helper()
	reader := newAffinityBodyReader(io.NopCloser(strings.NewReader(wire)), contentType, path)
	buffer := make([]byte, 32<<10)
	for seen := 0; seen < len(wire); {
		n, err := reader.Read(buffer)
		if err != nil {
			t.Fatal(err)
		}
		seen += n
	}
	return reader
}

// Before EOF, a chat stream has ended only when its done event was dispatched:
// the marker line and the blank line after it. Anything less is a stream the
// client's parser has not finished either.
func TestTerminatedFollowsEventFraming(t *testing.T) {
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\n"
	for _, tc := range []struct {
		name, wire string
		want       bool
	}{
		{"dispatched done event", delta + "data: [DONE]\n\n", true},
		{"done line without its blank line", delta + "data: [DONE]\n", false},
		{"no space after the field name", delta + "data:[DONE]\n\n", true},
		{"marker at the end of an oversized comment", ":" + strings.Repeat("x", 3*(32<<10)-1) + "data: [DONE]\n\n", false},
		{"still streaming", delta, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := readThrough(t, tc.wire, "text/event-stream", "/v1/chat/completions")
			if got := reader.terminated(); got != tc.want {
				t.Errorf("terminated() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A response that is not an event stream has no marker to stop at.
func TestTerminatedIsFalseForABufferedResponse(t *testing.T) {
	reader := readThrough(t, `{"choices":[{"message":{"content":"data: [DONE]"}}]}`+"\n", "application/json", "/v1/chat/completions")
	if reader.terminated() {
		t.Error("terminated() = true for a response that is not an event stream")
	}
}
