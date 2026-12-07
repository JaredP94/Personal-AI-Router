// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

const nativeDoneObject = `{"message":{"role":"assistant","content":""},"done":true}`

// Native Ollama streams end with a done:true object instead of an SSE marker.
// A client that hangs up on that object has its whole answer too.
func TestClientHangUpAfterNativeDoneObjectCompletesWorkload(t *testing.T) {
	engine := lingeringEngine(t, "application/x-ndjson",
		`{"message":{"role":"assistant","content":"pong"},"done":false}`+"\n"+nativeDoneObject+"\n")
	rec, _, server := hangUpProxy(t, engine)

	hangUpOnPathAfter(t, server.URL+"/api/chat", doneCloseBody, nativeDoneObject)
	waitTerminalWorkload(t, rec)

	if rec.has("workload:errored") {
		t.Fatal("workload reported failed although the client received the complete stream")
	}
	if got := rec.count("workload:completed"); got != 1 {
		t.Fatalf("workload:completed emitted %d times, want exactly 1", got)
	}
}

// A native stream that has not reached its done:true object is unfinished.
func TestClientHangUpBeforeNativeDoneObjectFailsWorkload(t *testing.T) {
	partial := `{"message":{"role":"assistant","content":"po"},"done":false}`
	engine := lingeringEngine(t, "application/x-ndjson", partial+"\n"+partial+"\n")
	rec, _, server := hangUpProxy(t, engine)

	hangUpOnPathAfter(t, server.URL+"/api/chat", doneCloseBody, partial)
	waitTerminalWorkload(t, rec)

	if got := rec.count("workload:errored"); got != 1 {
		t.Fatalf("workload:errored emitted %d times, want exactly 1", got)
	}
	if rec.has("workload:completed") {
		t.Fatal("workload reported completed although the client left mid-stream")
	}
}
