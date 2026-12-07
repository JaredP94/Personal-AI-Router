// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"strconv"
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

// readNativeIn reads wire through a native-stream reader in reads of the given
// size and reports what it concluded before EOF and at a clean EOF.
func readNativeIn(t *testing.T, wire string, readSize int) (terminated, complete bool) {
	t.Helper()
	reader := newAffinityBodyReader(io.NopCloser(strings.NewReader(wire)), "application/x-ndjson", "/api/generate")
	buffer := make([]byte, readSize)
	for seen := 0; seen < len(wire); {
		n, err := reader.Read(buffer)
		if err != nil {
			t.Fatal(err)
		}
		seen += n
	}
	terminated = reader.terminated()
	if _, err := reader.Read(buffer); err != io.EOF {
		t.Fatalf("expected the end of the body, got %v", err)
	}
	return terminated, reader.complete
}

// A native record longer than the 64 KiB line bound is discarded whole, up to
// the newline that ends it, and never read as the end of the stream: only a
// whole record can be trusted, and one that long is not held. An /api/generate
// final object can be that long, because it carries the whole context array;
// such a request falls back to what the proxy did before it recognized markers.
//
// No part of a discarded record may be read as a record of its own, and the
// bound must not depend on how the bytes happened to arrive.
func TestNativeRecordBeyondTheLineBoundIsDiscardedWhole(t *testing.T) {
	const bound = 64 << 10
	longContext := `{"context":[` + strings.Repeat("1,", 35000) + `0],"done":true}`
	// A long response cut off inside the outer object, right after a nested
	// object that reads like a final record on its own.
	open, middle := `{"response":"`, `","metadata":`
	cutOffParent := open + strings.Repeat("x", 3*(32<<10)-len(open)-len(middle)) + middle + `{"done":true}`
	atBound := `{"done":true,"pad":"` + strings.Repeat("x", bound-len(`{"done":true,"pad":""}`)) + `"}`
	if len(atBound) != bound {
		t.Fatalf("fixture is %d bytes, want exactly the bound", len(atBound))
	}

	for _, tc := range []struct {
		name, wire           string
		terminated, complete bool
	}{
		{"intact final record over the bound", longContext + "\n", false, false},
		{"final record over the bound, cut off at the end of the body", longContext[:len(longContext)-20], false, false},
		{"cut-off record ending in a nested done object, then a newline", cutOffParent + "\n", false, false},
		{"cut-off record ending in a nested done object, at the end of the body", cutOffParent, false, false},
		{"record over the bound with a later done member that is false", `{"done":true,"context":[` + strings.Repeat("1,", 60000) + `0],"done":false}` + "\n", false, false},
		{"record over the bound, then a real final record", strings.Replace(longContext, `"done":true`, `"done":false`, 1) + "\n" + `{"done":true}` + "\n", true, true},
		{"final record, then a record over the bound", `{"done":true}` + "\n" + longContext + "\n", false, false},
		{"final record of exactly the bound", atBound + "\n", true, true},
		{"final record one byte over the bound", strings.Replace(atBound, `"pad":"`, `"pad":"x`, 1) + "\n", false, false},
		{"small final record", `{"done":true}` + "\n", true, true},
		{"small final record without a newline", `{"done":true}`, false, true},
	} {
		for _, readSize := range []int{32 << 10, 1 << 10, 7} {
			t.Run(tc.name+"/"+strconv.Itoa(readSize)+"-byte reads", func(t *testing.T) {
				terminated, complete := readNativeIn(t, tc.wire, readSize)
				if terminated != tc.terminated || complete != tc.complete {
					t.Errorf("before EOF terminated() = %v, at EOF complete = %v; want %v and %v",
						terminated, complete, tc.terminated, tc.complete)
				}
			})
		}
	}
}
