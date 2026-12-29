// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"runtime"
	"strings"
	"time"
)

// waitReady sleeps 300 ms between probes, and a fixture engine is a process that
// is not listening yet at the first one. quickReady retries a refused readiness
// probe inside waitReady for that long, so a start ends when the engine is up.
// Every other probe, and every answer, passes through unchanged.
func quickReady(e *Executor) *Executor {
	e.client.Transport = readyTransport{e.client.Transport}
	return e
}

type readyTransport struct{ next http.RoundTripper }

func (rt readyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := rt.next.RoundTrip(r)
	if err == nil || !isConnectionRefused(err) || !calledFromWaitReady() {
		return resp, err
	}
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); {
		select {
		case <-r.Context().Done():
			return resp, err
		case <-time.After(5 * time.Millisecond):
		}
		if resp, err = rt.next.RoundTrip(r); err == nil || !isConnectionRefused(err) {
			break
		}
	}
	return resp, err
}

func calledFromWaitReady() bool {
	pc := make([]uintptr, 32)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".(*Executor).waitReady") {
			return true
		}
		if !more {
			return false
		}
	}
}
