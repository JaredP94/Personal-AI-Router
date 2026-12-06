// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin && arm64

package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Missing direct collection must not silently produce an empty sensor object.
func TestSensorCollectorLiveDirectReadings(t *testing.T) {
	p := NewSamplingPolicy(func() {})
	c := startSensorCollector(p)
	defer c.stop()
	waitFor(t, func() bool {
		s := c.state()
		return s != nil && s.Direct.MemoryPressure != "" && s.Direct.SwapTotalBytes != nil
	})
	s := c.state()
	switch s.Direct.MemoryPressure {
	case "normal", "warning", "critical":
	default:
		t.Fatalf("invalid memory pressure: %q", s.Direct.MemoryPressure)
	}
	switch s.Direct.ThermalPressure {
	case "", "nominal", "moderate", "heavy", "trapping", "sleeping":
	default:
		t.Fatalf("invalid thermal pressure: %q", s.Direct.ThermalPressure)
	}
	switch s.Macmon {
	case MacmonAvailable, MacmonMissing, MacmonFailed:
	default:
		t.Fatalf("invalid macmon status: %q", s.Macmon)
	}
	if s.Direct.SwapUsedBytes == nil || *s.Direct.SwapUsedBytes > *s.Direct.SwapTotalBytes {
		t.Fatalf("invalid swap readings: %+v", s.Direct)
	}
	if s.Interval != 10*time.Second {
		t.Fatalf("idle sensor interval = %v, want 10s", s.Interval)
	}
}

// A nil collector is used by fake-reader stats tests; repeated/concurrent stops
// must still join both collector goroutines without panicking or hanging.
func TestSensorCollectorStopIsIdempotentAndNilSafe(t *testing.T) {
	var nilC *sensorCollector
	nilC.stop()
	if nilC.state() != nil {
		t.Fatal("nil collector returned sensors")
	}
	c := startSensorCollector(NewSamplingPolicy(func() {}))
	defer c.stop()
	done := make(chan struct{})
	go func() {
		var callers sync.WaitGroup
		for range 4 {
			callers.Add(1)
			go func() {
				defer callers.Done()
				c.stop()
				c.state()
			}()
		}
		callers.Wait()
		c.stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("sensor collector did not stop within 3s")
	}
}

func TestSensorCollectorMacmonPausedInSchedulingMode(t *testing.T) {
	path := fakeMacmon(t, `echo "$$" > "$DIR/pid"; echo "$LINE"; exec sleep 30`)
	policy := NewSamplingPolicy(nil)
	policy.leaseTTL = 500 * time.Millisecond
	cfg := macmonPolicyConfig(policy, func() time.Duration { return time.Hour }, []string{path})
	s := newMacmonSupervisor(cfg)
	runMacmonSupervisor(t, s)

	availableAndPaused := func() bool {
		status, _, _, paused := s.LatestState()
		return status == MacmonAvailable && paused
	}
	waitFor(t, availableAndPaused)
	if args := macmonArgs(path); len(args) != 0 {
		t.Fatalf("idle mode spawned macmon: %v", args)
	}
	policy.RenewScheduling(time.Now())
	if !cfg.Paused() || !availableAndPaused() || len(macmonArgs(path)) != 0 {
		t.Fatal("scheduling demand alone must leave macmon available and paused without spawning a child")
	}

	waitForChild := func() int {
		t.Helper()
		waitFor(t, func() bool {
			status, sample, _, paused := s.LatestState()
			return status == MacmonAvailable && !paused && sample != nil && sample.CPUTempC != nil && *sample.CPUTempC == 40.5
		})
		data, err := os.ReadFile(filepath.Join(filepath.Dir(path), "pid"))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 0 {
			t.Fatalf("invalid fake macmon PID %q: %v", data, err)
		}
		return pid
	}
	policy.RenewInteractive(time.Now())
	pid := waitForChild()

	// Renewing scheduling while interactive does not signal Wake: only the
	// interactive lease timer (not the hour-long sample cadence) can stop the child.
	waitFor(t, func() bool {
		policy.RenewScheduling(time.Now())
		return availableAndPaused() && syscall.Kill(pid, 0) == syscall.ESRCH
	})
	if policy.Mode(time.Now()) != ModeScheduling {
		t.Fatal("interactive lease expiry did not return to scheduling mode")
	}

	policy.SetLocalExecution(true, time.Now())
	pid = waitForChild()
	policy.RenewScheduling(time.Now())
	policy.SetLocalExecution(false, time.Now())
	waitFor(t, func() bool { return availableAndPaused() && syscall.Kill(pid, 0) == syscall.ESRCH })
}

// Without a policy, both macmon and direct collection still have a valid cadence.
func TestSensorCollectorNilPolicy(t *testing.T) {
	c := startSensorCollector(nil)
	defer c.stop()
	if s := c.state(); s == nil || s.Interval != 2*time.Second {
		t.Fatalf("nil-policy state = %+v, want interval 2s", s)
	}
	waitFor(t, func() bool { return c.state().Direct.SwapTotalBytes != nil })
}

// In particular, state must carry Latest's interval: otherwise wire drops even
// a fresh macmon sample as stale. Each caller gets a separate state wrapper.
func TestSensorCollectorStatePreservesFreshMacmonSample(t *testing.T) {
	now := time.Now()
	temp := 42.0
	sample := &macmonSample{CPUTempC: &temp, SampledAt: now.Add(-time.Second)}
	supervisor := newMacmonSupervisor(macmonTestConfig())
	supervisor.status = MacmonAvailable
	supervisor.sample = sample
	supervisor.interval = 2 * time.Second
	supervisor.sampleInterval = 2 * time.Second
	supervisor.started = true
	c := &sensorCollector{supervisor: supervisor}
	c.latest.Store(&directSensors{MemoryPressure: "warning"})
	first, second := c.state(), c.state()
	if first == second {
		t.Fatal("state reused a mutable wrapper")
	}
	wire := first.wire(now)
	if wire.CPUTempC == nil || *wire.CPUTempC != 42 || wire.MemoryPressure != "warning" {
		t.Fatalf("fresh sensor sample lost: %+v", wire)
	}
	first.Direct.MemoryPressure = "critical"
	if c.state().Direct.MemoryPressure != "warning" {
		t.Fatal("mutating returned state changed collector state")
	}
}

// A failed thermal read must be unknown rather than a nominal fallback.
func TestSensorCollectorCancelledThermalReadIsUnknown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := readThermalPressure(ctx); got != "" {
		t.Fatalf("cancelled thermal read = %q, want unknown", got)
	}
}

func TestReadThermalPressureLive(t *testing.T) {
	got := readThermalPressure(context.Background())
	switch got {
	case "nominal", "moderate", "heavy", "trapping", "sleeping":
	default:
		t.Fatalf("live thermal pressure = %q, want valid pressure level", got)
	}
}

// Only the production entry point starts sensors; a fake stats collector keeps
// its sensor state nil and can be stopped without launching sensor processes.
func TestSensorCollectorFakeStatsStaySensorFree(t *testing.T) {
	c := newDarwinStatsCollector(
		func() darwinCPUTimes { return darwinCPUTimes{} },
		func() (uint64, bool) { return 0, false },
		func(context.Context) (darwinGPUReading, error) { return darwinGPUReading{}, nil },
		time.Hour,
	)
	defer c.Stop()
	if c.sensors != nil || c.PeekSnapshot().Sensors != nil {
		t.Fatal("fake-reader stats collector started sensors")
	}
}
