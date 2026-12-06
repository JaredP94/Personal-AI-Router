// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestPowerSourceMonitorCachesWithinTTLAndRefreshes(t *testing.T) {
	now := time.Unix(1000, 0)
	var current atomic.Bool
	current.Store(true)
	var calls atomic.Int32

	m := newPowerSourceMonitor(30*time.Second, func() bool {
		calls.Add(1)
		return current.Load()
	})
	m.now = func() time.Time { return now }

	if !m.OnBattery() || calls.Load() != 1 {
		t.Fatalf("first read got (%v, calls=%d), want (true, 1)", m.OnBattery(), calls.Load())
	}

	// Flip underlying state; reads inside TTL still return cached value without re-probing.
	current.Store(false)
	now = now.Add(29 * time.Second)
	if !m.OnBattery() || calls.Load() != 1 {
		t.Fatalf("cached read within TTL got (%v, calls=%d), want (true, 1)", m.OnBattery(), calls.Load())
	}

	// Once TTL elapses, next read probes and returns the updated state.
	now = now.Add(time.Second)
	if m.OnBattery() || calls.Load() != 2 {
		t.Fatalf("post-TTL read got (%v, calls=%d), want (false, 2)", m.OnBattery(), calls.Load())
	}

	var nilMon *powerSourceMonitor
	if nilMon.OnBattery() {
		t.Fatal("nil powerSourceMonitor must return false")
	}
}
