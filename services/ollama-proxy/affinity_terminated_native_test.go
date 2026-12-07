// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"strings"
	"testing"
)

// A native /api/generate stream ends with an object that carries the whole
// context array after its done member, which runs to hundreds of kilobytes on
// a long conversation. The object ends the stream whatever its size.
func TestTerminatedRecognizesALargeNativeFinalObject(t *testing.T) {
	context := strings.Repeat("12345,", 20000) + "0"
	partial := `{"model":"m","response":"po","done":false}` + "\n"
	for _, tc := range []struct {
		name, wire string
		want       bool
	}{
		{"large final object", partial + `{"model":"m","response":"","done":true,"done_reason":"stop","context":[` + context + `]}` + "\n", true},
		{"large final object still arriving", partial + `{"model":"m","response":"","done":true,"context":[` + context, false},
		{"large object that is not final", partial + `{"model":"m","done":false,"context":[` + context + `]}` + "\n", false},
		{"done only inside a large nested value", partial + `{"model":"m","message":{"done":true,"content":"` + strings.Repeat("x", 100<<10) + `"},"done":false}` + "\n", false},
		{"object after the large final object", partial + `{"done":true,"context":[` + context + `]}` + "\n" + partial, false},
		{"small final object", partial + `{"model":"m","done":true}` + "\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := readThrough(t, tc.wire, "application/x-ndjson", "/api/generate")
			if got := reader.terminated(); got != tc.want {
				t.Errorf("terminated() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The same object, read to a clean end of the body, is a complete response.
func TestCompleteRecognizesALargeNativeFinalObject(t *testing.T) {
	wire := `{"model":"m","response":"","done":true,"context":[` + strings.Repeat("12345,", 20000) + "0]}\n"
	reader := newAffinityBodyReader(io.NopCloser(strings.NewReader(wire)), "application/x-ndjson", "/api/generate")
	if _, err := io.Copy(io.Discard, struct{ io.Reader }{reader}); err != nil {
		t.Fatal(err)
	}
	if !reader.complete {
		t.Error("a native stream that ended with a large done object was not counted complete")
	}
}
