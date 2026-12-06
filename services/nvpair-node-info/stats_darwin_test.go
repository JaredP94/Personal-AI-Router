// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDarwinCPUUtilization(t *testing.T) {
	valid := func(idle, total float64) darwinCPUTimes {
		return darwinCPUTimes{idle: idle, total: total, valid: true}
	}
	cases := []struct {
		name string
		prev darwinCPUTimes
		cur  darwinCPUTimes
		want uint32
	}{
		{"busy delta", valid(40, 100), valid(60, 200), 80},
		{"idle delta", valid(40, 100), valid(140, 200), 0},
		{"invalid baseline", darwinCPUTimes{}, valid(60, 200), 0},
		{"counter reset", valid(40, 100), valid(20, 50), 0},
		{"no elapsed ticks", valid(40, 100), valid(40, 100), 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := darwinCPUUtilization(c.prev, c.cur); got != c.want {
				t.Fatalf("darwinCPUUtilization() = %d, want %d", got, c.want)
			}
		})
	}
}

func TestInitialDarwinMemorySnapshot(t *testing.T) {
	snap := initialDarwinMemorySnapshot(func() (uint64, bool) {
		return 12 << 30, true
	})
	if snap.MemUsedBytes != 12<<30 {
		t.Fatalf("MemUsedBytes = %d, want %d", snap.MemUsedBytes, uint64(12<<30))
	}

	snap = initialDarwinMemorySnapshot(func() (uint64, bool) {
		return 0, false
	})
	if snap.MemUsedBytes != 0 {
		t.Fatalf("failed read published %d bytes", snap.MemUsedBytes)
	}
}

func TestDarwinCollectorPublishesAndStops(t *testing.T) {
	var cpuReads atomic.Uint64
	readCPU := func() darwinCPUTimes {
		n := float64(cpuReads.Add(1))
		return darwinCPUTimes{idle: n * 20, total: n * 100, valid: true}
	}
	var memoryReads atomic.Uint64
	readMemory := func() (uint64, bool) {
		return memoryReads.Add(1) << 30, true
	}
	readGPU := func(context.Context) (darwinGPUReading, error) {
		return darwinGPUReading{
			inventory: []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats: map[string]gpuStat{
				"ioreg:2a": {VRAMUsedValid: true, VRAMUsed: 8 << 30, UtilizationValid: true, UtilizationPct: 42},
			},
			utilizationSamples: 1,
		}, nil
	}

	c := newDarwinStatsCollector(readCPU, readMemory, readGPU, 2*time.Millisecond)
	deadline := time.Now().Add(250 * time.Millisecond)
	for (c.Snapshot().CPUUtilPct != 80 ||
		c.Snapshot().GPU["ioreg:2a"].UtilizationPct != 42) &&
		time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	snap := c.Snapshot()
	if snap.CPUUtilPct != 80 {
		t.Fatalf("CPUUtilPct = %d, want 80", snap.CPUUtilPct)
	}
	if snap.MemUsedBytes < 2<<30 {
		t.Fatalf("MemUsedBytes = %d, want a refreshed sample", snap.MemUsedBytes)
	}
	if snap.GPU["ioreg:2a"].UtilizationPct != 42 {
		t.Fatalf("GPU snapshot = %+v", snap.GPU)
	}
	if len(snap.GPUInventory) != 1 || snap.GPUInventory[0].Name != "Apple M3 Max" {
		t.Fatalf("GPU inventory = %+v", snap.GPUInventory)
	}

	c.Stop()
	c.Stop()
}

func TestDarwinCollectorKeepsMemoryOnCPUFailure(t *testing.T) {
	c := &statsCollector{
		prevCPU: darwinCPUTimes{idle: 20, total: 100, valid: true},
		readCPU: func() darwinCPUTimes {
			return darwinCPUTimes{}
		},
		readMemory: func() (uint64, bool) {
			return 8 << 30, true
		},
	}
	snap := c.decodeSystemSnapshot()
	if snap.CPUUtilPct != 0 || snap.MemUsedBytes != 8<<30 {
		t.Fatalf("unexpected partial snapshot: %+v", snap)
	}
}

func TestDarwinCollectorRetriesGPUAfterFailure(t *testing.T) {
	var calls atomic.Uint64
	c := &statsCollector{
		prevCPU: darwinCPUTimes{idle: 20, total: 100, valid: true},
		readCPU: func() darwinCPUTimes {
			return darwinCPUTimes{idle: 40, total: 200, valid: true}
		},
		readMemory: func() (uint64, bool) {
			return 8 << 30, true
		},
		readGPU: func(context.Context) (darwinGPUReading, error) {
			if calls.Add(1) == 1 {
				return darwinGPUReading{}, errors.New("temporary ioreg failure")
			}
			return darwinGPUReading{
				inventory:          []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
				stats:              map[string]gpuStat{"ioreg:2a": {UtilizationValid: true, UtilizationPct: 77}},
				utilizationSamples: 1,
			}, nil
		},
	}
	c.latest.Store(&statsSnapshot{})

	c.collectGPU(context.Background())
	if got := c.Snapshot().GPU; len(got) != 0 {
		t.Fatalf("failed GPU read published %+v", got)
	}
	c.collectGPU(context.Background())
	if got := c.Snapshot().GPU["ioreg:2a"].UtilizationPct; got != 77 {
		t.Fatalf("retry utilization = %d, want 77", got)
	}
}

func TestDarwinCollectorRequiresUtilizationSample(t *testing.T) {
	readings := []darwinGPUReading{
		{
			inventory: []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats:     map[string]gpuStat{"ioreg:2a": {VRAMUsedValid: true, VRAMUsed: 2 << 30}},
		},
		{
			inventory:          []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats:              map[string]gpuStat{"ioreg:2a": {VRAMUsedValid: true, VRAMUsed: 3 << 30, UtilizationValid: true, UtilizationPct: 0}},
			utilizationSamples: 1,
		},
		{
			inventory: []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats:     map[string]gpuStat{"ioreg:2a": {VRAMUsedValid: true, VRAMUsed: 4 << 30}},
		},
	}
	call := 0
	c := &statsCollector{
		readGPU: func(context.Context) (darwinGPUReading, error) {
			reading := readings[call]
			call++
			return reading, nil
		},
	}
	c.latest.Store(&statsSnapshot{})

	c.collectGPU(context.Background())
	partial := c.Snapshot()
	if partial.GPU["ioreg:2a"].VRAMUsed != 2<<30 || !partial.GPUSampledAt.IsZero() {
		t.Fatalf("pre-utilization reading = %+v, want display data without sample time", partial)
	}

	c.collectGPU(context.Background())
	idle := c.Snapshot()
	if idle.GPU["ioreg:2a"].VRAMUsed != 3<<30 || idle.GPU["ioreg:2a"].UtilizationPct != 0 ||
		idle.GPUSampledAt.IsZero() {
		t.Fatalf("valid idle reading = %+v, want fresh 0%% utilization", idle)
	}

	c.collectGPU(context.Background())
	retained := c.Snapshot()
	if retained.GPU["ioreg:2a"].VRAMUsed != 3<<30 ||
		!retained.GPUSampledAt.Equal(idle.GPUSampledAt) {
		t.Fatalf("missing utilization replaced last valid reading: got %+v want %+v", retained, idle)
	}
}

func TestDarwinCollectorPublishesSystemStatsWhileGPUBlocks(t *testing.T) {
	started := make(chan struct{})
	var startOnce sync.Once
	readGPU := func(ctx context.Context) (darwinGPUReading, error) {
		startOnce.Do(func() { close(started) })
		<-ctx.Done()
		return darwinGPUReading{}, ctx.Err()
	}
	var cpuReads atomic.Uint64
	c := newDarwinStatsCollector(
		func() darwinCPUTimes {
			n := float64(cpuReads.Add(1))
			return darwinCPUTimes{idle: n * 20, total: n * 100, valid: true}
		},
		func() (uint64, bool) { return 8 << 30, true },
		readGPU,
		2*time.Millisecond,
	)
	<-started

	deadline := time.Now().Add(250 * time.Millisecond)
	for c.Snapshot().CPUUtilPct != 80 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := c.Snapshot().CPUUtilPct; got != 80 {
		t.Fatalf("CPUUtilPct = %d while GPU reader blocked, want 80", got)
	}

	stopped := make(chan struct{})
	go func() {
		c.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("Stop did not cancel blocked GPU reader")
	}
}

func TestDynamicGPUReadingFromIORegistry(t *testing.T) {
	reading, err := dynamicGPUReadingFromIORegistry([]byte(ioRegistryGPUFixture), 36<<30)
	if err != nil {
		t.Fatalf("dynamicGPUReadingFromIORegistry() error = %v", err)
	}
	apple := reading.stats["ioreg:2a"]
	if !apple.VRAMUsedValid || apple.VRAMUsed != 4<<30 || apple.UtilizationPct != 100 {
		t.Fatalf("unexpected Apple stats: %+v", apple)
	}
	discrete := reading.stats["ioreg:63"]
	if discrete.VRAMUsed != 2<<30 || discrete.UtilizationPct != 25 {
		t.Fatalf("unexpected discrete stats: %+v", discrete)
	}
	if reading.inventory[0].VRAMBytes == nil || *reading.inventory[0].VRAMBytes != 36<<30 {
		t.Fatalf("unexpected Apple inventory: %+v", reading.inventory[0])
	}
	if reading.utilizationSamples != 2 {
		t.Fatalf("utilization samples = %d, want 2", reading.utilizationSamples)
	}
}

func TestDarwinCollectorAdaptiveGPUInterval(t *testing.T) {
	var gpuReads atomic.Uint64
	readGPU := func(ctx context.Context) (darwinGPUReading, error) {
		gpuReads.Add(1)
		return darwinGPUReading{
			inventory:          []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats:              map[string]gpuStat{"ioreg:2a": {UtilizationValid: true, UtilizationPct: 50}},
			utilizationSamples: 1,
		}, nil
	}

	interval := 10 * time.Millisecond
	c := newDarwinStatsCollector(
		func() darwinCPUTimes { return darwinCPUTimes{idle: 20, total: 100, valid: true} },
		func() (uint64, bool) { return 8 << 30, true },
		readGPU,
		interval,
	)
	defer c.Stop()

	// Initially active: initial read happens right away.
	time.Sleep(35 * time.Millisecond)
	initialReads := gpuReads.Load()
	if initialReads == 0 {
		t.Fatal("expected at least 1 GPU read during active phase")
	}

	// Wait long enough for idle threshold (3 * interval = 30ms) to trigger.
	// We wait 70ms without calling Snapshot().
	time.Sleep(70 * time.Millisecond)
	idleReads := gpuReads.Load()

	// Calling PeekSnapshot() (background poll) must NOT wake the collector from idle.
	c.PeekSnapshot()
	time.Sleep(5 * time.Millisecond)
	if peekReads := gpuReads.Load(); peekReads != idleReads {
		t.Fatalf("expected PeekSnapshot() not to wake collector from idle: idleReads=%d, peekReads=%d", idleReads, peekReads)
	}

	// Calling Snapshot() should immediately wake the collector from idle.
	c.Snapshot()
	time.Sleep(5 * time.Millisecond)
	wokenReads := gpuReads.Load()
	if wokenReads <= idleReads {
		t.Fatalf("expected Snapshot() to wake collector from idle: idleReads=%d, wokenReads=%d", idleReads, wokenReads)
	}
}

func TestDarwinCollectorSampleSeqIncrementsOnUsableSampleAndPreservesOnRead(t *testing.T) {
	reading := darwinGPUReading{
		inventory:          []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
		stats:              map[string]gpuStat{"ioreg:2a": {UtilizationValid: true, UtilizationPct: 50}},
		utilizationSamples: 1,
	}
	c := &statsCollector{
		readGPU: func(context.Context) (darwinGPUReading, error) {
			return reading, nil
		},
	}
	c.latest.Store(&statsSnapshot{})

	c.collectGPU(context.Background())
	snap1 := c.Snapshot()
	if snap1.GPUSampleSeq != 1 {
		t.Fatalf("first GPUSampleSeq = %d, want 1", snap1.GPUSampleSeq)
	}

	// Repeated reads without new collection return the exact same sampleSeq
	snap1Again := c.Snapshot()
	if snap1Again.GPUSampleSeq != 1 {
		t.Fatalf("repeated Snapshot() GPUSampleSeq = %d, want 1", snap1Again.GPUSampleSeq)
	}
	peek := c.PeekSnapshot()
	if peek.GPUSampleSeq != 1 {
		t.Fatalf("PeekSnapshot() GPUSampleSeq = %d, want 1", peek.GPUSampleSeq)
	}

	// Next collection increments
	c.collectGPU(context.Background())
	snap2 := c.Snapshot()
	if snap2.GPUSampleSeq != 2 {
		t.Fatalf("second GPUSampleSeq = %d, want 2", snap2.GPUSampleSeq)
	}
}

func TestDarwinCollectorAdaptiveSystemInterval(t *testing.T) {
	var sysReads atomic.Uint64
	readCPU := func() darwinCPUTimes {
		n := float64(sysReads.Add(1))
		return darwinCPUTimes{idle: n * 20, total: n * 100, valid: true}
	}

	interval := 10 * time.Millisecond
	c := newDarwinStatsCollector(
		readCPU,
		func() (uint64, bool) { return 8 << 30, true },
		func(context.Context) (darwinGPUReading, error) { return darwinGPUReading{}, nil },
		interval,
	)
	defer c.Stop()

	// Wait past initial lease TTL (3 * 10ms = 30ms) so policy falls back to idle (50ms).
	time.Sleep(65 * time.Millisecond)
	if c.policy.Mode(time.Now()) != ModeIdle {
		t.Fatalf("expected ModeIdle after lease expiry, got %v", c.policy.Mode(time.Now()))
	}
	idleReads := sysReads.Load()

	// PeekSnapshot must not wake runSystem from idle.
	c.PeekSnapshot()
	time.Sleep(5 * time.Millisecond)
	if peekReads := sysReads.Load(); peekReads != idleReads {
		t.Fatalf("PeekSnapshot() woke system collector: idleReads=%d, peekReads=%d", idleReads, peekReads)
	}

	// Snapshot raises mode to interactive and wakes runSystem immediately (before 50ms idle interval).
	c.Snapshot()
	deadline := time.Now().Add(25 * time.Millisecond)
	for sysReads.Load() <= idleReads && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if sysReads.Load() <= idleReads {
		t.Fatalf("expected Snapshot() to wake system collector from idle: idleReads=%d, got=%d", idleReads, sysReads.Load())
	}
}
