// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
)

const statsTickInterval = 2 * time.Second

type darwinCPUTimes struct {
	idle  float64
	total float64
	valid bool
}

type statsCollector struct {
	latest    atomic.Pointer[statsSnapshot]
	latestGPU atomic.Pointer[darwinGPUReading]

	prevCPU    darwinCPUTimes
	readCPU    func() darwinCPUTimes
	readMemory func() (uint64, bool)
	readGPU    func(context.Context) (darwinGPUReading, error)
	interval   time.Duration

	policy     *SamplingPolicy
	wakeGPU    chan struct{}
	wakeSystem chan struct{}
	sensors    *sensorCollector

	gpuWarning sync.Once
	cancel     context.CancelFunc
	done       sync.WaitGroup
	stopOnce   sync.Once
}

func startStatsCollector() *statsCollector {
	c := newDarwinStatsCollector(
		readDarwinCPUTimes,
		readDarwinMemoryUsed,
		readDarwinGPUStats,
		statsTickInterval,
	)
	c.sensors = startSensorCollector(c.policy)
	return c
}

func newDarwinStatsCollector(
	readCPU func() darwinCPUTimes,
	readMemory func() (uint64, bool),
	readGPU func(context.Context) (darwinGPUReading, error),
	interval time.Duration,
) *statsCollector {
	ctx, cancel := context.WithCancel(context.Background())
	c := &statsCollector{
		readCPU:    readCPU,
		readMemory: readMemory,
		readGPU:    readGPU,
		interval:   interval,
		wakeGPU:    make(chan struct{}, 1),
		wakeSystem: make(chan struct{}, 1),
		cancel:     cancel,
	}
	c.policy = NewSamplingPolicy(func() {
		select {
		case c.wakeGPU <- struct{}{}:
		default:
		}
	})
	c.policy.SubscribeRaise(func() {
		select {
		case c.wakeSystem <- struct{}{}:
		default:
		}
	})
	if interval > 0 && interval < statsTickInterval {
		c.policy.interactiveInterval = interval
		c.policy.schedulingInterval = 2 * interval
		c.policy.idleInterval = 5 * interval
		c.policy.leaseTTL = 3 * interval
	}
	c.policy.RenewInteractive(time.Now())
	c.latest.Store(initialDarwinMemorySnapshot(readMemory))
	c.prevCPU = readCPU()
	c.done.Add(2)
	go c.runSystem(ctx)
	go c.runGPU(ctx)
	return c
}

func initialDarwinMemorySnapshot(readMemory func() (uint64, bool)) *statsSnapshot {
	snap := &statsSnapshot{}
	if used, ok := readMemory(); ok {
		snap.MemUsedBytes = used
		snap.MemUsedValid = true
	}
	return snap
}

func (c *statsCollector) systemInterval() time.Duration {
	if c.interval > statsTickInterval {
		return c.interval
	}
	if c.policy != nil {
		return c.policy.Interval(time.Now())
	}
	if c.interval > 0 {
		return c.interval
	}
	return statsTickInterval
}

func (c *statsCollector) runSystem(ctx context.Context) {
	defer c.done.Done()
	timer := time.NewTimer(c.systemInterval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-c.wakeSystem:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		c.latest.Store(c.decodeSystemSnapshot())
		timer.Reset(c.systemInterval())
	}
}

func (c *statsCollector) gpuInterval() time.Duration {
	if c.policy != nil {
		return c.policy.Interval(time.Now())
	}
	return statsTickInterval
}

func (c *statsCollector) runGPU(ctx context.Context) {
	defer c.done.Done()
	for {
		c.collectGPU(ctx)
		if ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(c.gpuInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-c.wakeGPU:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
}

func (c *statsCollector) collectGPU(ctx context.Context) {
	collectCtx, cancel := context.WithTimeout(ctx, CollectionTimeout)
	defer cancel()
	reading, err := c.readGPU(collectCtx)
	if err != nil {
		if ctx.Err() == nil {
			c.gpuWarning.Do(func() {
				slog.Warn("IOKit GPU metrics unavailable; retrying", "err", err)
			})
		}
		return
	}
	if len(reading.stats) == 0 {
		return
	}
	if reading.utilizationSamples > 0 {
		reading.sampledAt = time.Now()
		var prevSeq uint64
		if prev := c.latestGPU.Load(); prev != nil {
			prevSeq = prev.sampleSeq
		}
		reading.sampleSeq = prevSeq + 1
		c.latestGPU.Store(&reading)
		return
	}
	previous := c.latestGPU.Load()
	if previous == nil || previous.sampledAt.IsZero() {
		c.latestGPU.Store(&reading)
	}
}

func (c *statsCollector) decodeSystemSnapshot() *statsSnapshot {
	snap := &statsSnapshot{}
	cur := c.readCPU()
	snap.CPUUtilPct = darwinCPUUtilization(c.prevCPU, cur)
	if cur.valid {
		c.prevCPU = cur
	}
	if used, ok := c.readMemory(); ok {
		snap.MemUsedBytes = used
		snap.MemUsedValid = true
	}
	return snap
}

func (c *statsCollector) PeekSnapshot() statsSnapshot {
	p := c.latest.Load()
	if p == nil {
		return statsSnapshot{}
	}
	snap := *p
	snap.Sensors = c.sensors.state()
	if gpu := c.latestGPU.Load(); gpu != nil {
		snap.GPU = gpu.stats
		snap.GPUInventory = gpu.inventory
		snap.GPUSampledAt = gpu.sampledAt
		snap.GPUSampleSeq = gpu.sampleSeq
	}
	return snap
}

func (c *statsCollector) Snapshot() statsSnapshot {
	if c.policy != nil {
		c.policy.RenewInteractive(time.Now())
	}
	return c.PeekSnapshot()
}

func (c *statsCollector) SnapshotScheduling() statsSnapshot {
	if c.policy != nil {
		c.policy.RenewScheduling(time.Now())
	}
	return c.PeekSnapshot()
}

func (c *statsCollector) SetLocalExecution(active bool) {
	if c.policy != nil {
		c.policy.SetLocalExecution(active, time.Now())
	}
}

func (c *statsCollector) Stop() {
	c.stopOnce.Do(func() {
		c.sensors.stop()
		c.cancel()
		c.done.Wait()
	})
}

func readDarwinCPUTimes() darwinCPUTimes {
	times, err := cpu.Times(false)
	if err != nil || len(times) != 1 {
		slog.Debug("read Darwin CPU times failed", "err", err)
		return darwinCPUTimes{}
	}
	t := times[0]
	total := t.User + t.System + t.Idle + t.Nice
	if total <= 0 {
		return darwinCPUTimes{}
	}
	return darwinCPUTimes{idle: t.Idle, total: total, valid: true}
}

func darwinCPUUtilization(prev, cur darwinCPUTimes) uint32 {
	if !prev.valid || !cur.valid || cur.total < prev.total || cur.idle < prev.idle {
		return 0
	}
	totalDelta := cur.total - prev.total
	idleDelta := cur.idle - prev.idle
	if totalDelta <= 0 || idleDelta > totalDelta {
		return 0
	}
	return uint32(math.Round((totalDelta - idleDelta) * 100 / totalDelta))
}

func readDarwinMemoryUsed() (uint64, bool) {
	memory, err := mem.VirtualMemory()
	if err != nil {
		slog.Debug("read Darwin memory failed", "err", err)
		return 0, false
	}
	return memory.Used, true
}

var darwinMemoryTotal atomic.Uint64

func cachedDarwinMemoryTotal() uint64 {
	if total := darwinMemoryTotal.Load(); total > 0 {
		return total
	}
	total := detectMemoryTotal()
	if total > 0 {
		darwinMemoryTotal.Store(total)
	}
	return total
}

func readDarwinGPUStats(ctx context.Context) (darwinGPUReading, error) {
	entries, err := readDarwinIOAcceleratorEntries(ctx)
	if err != nil {
		return darwinGPUReading{}, err
	}
	return dynamicGPUReadingFromEntries(entries, cachedDarwinMemoryTotal()), nil
}
