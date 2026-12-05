// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin && arm64

package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Direct readings and supervisor samples are immutable once published.
type sensorCollector struct {
	latest     atomic.Pointer[directSensors]
	supervisor *macmonSupervisor
	policy     *SamplingPolicy
	cancel     context.CancelFunc
	done       sync.WaitGroup
	stopOnce   sync.Once
}

func startSensorCollector(policy *SamplingPolicy) *sensorCollector {
	ctx, cancel := context.WithCancel(context.Background())
	c := &sensorCollector{policy: policy, cancel: cancel}
	c.supervisor = newMacmonSupervisor(macmonConfig{
		Paths:      []string{"/opt/homebrew/bin/macmon", "/usr/local/bin/macmon"},
		Interval:   func() time.Duration { return c.interval(time.Now()) },
		BackoffMin: time.Second,
		BackoffMax: 30 * time.Second,
		CheckEvery: time.Second,
	})
	c.done.Add(2)
	go c.runDirect(ctx)
	go func() {
		defer c.done.Done()
		c.supervisor.Run(ctx)
	}()
	return c
}

func (c *sensorCollector) interval(now time.Time) time.Duration {
	if c.policy != nil {
		return c.policy.Interval(now)
	}
	return statsTickInterval
}

func (c *sensorCollector) runDirect(ctx context.Context) {
	defer c.done.Done()
	ticker := time.NewTicker(statsTickInterval)
	defer ticker.Stop()
	var lastThermal time.Time
	var thermal string
	for {
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		direct := directSensors{MemoryPressure: readMemoryPressure()}
		direct.SwapTotalBytes, direct.SwapUsedBytes = readSwap()
		if lastThermal.IsZero() || now.Sub(lastThermal) >= c.interval(now) {
			thermal = readThermalPressure(ctx)
			lastThermal = now
		}
		direct.ThermalPressure = thermal
		c.latest.Store(&direct)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *sensorCollector) state() *sensorState {
	if c == nil {
		return nil
	}
	status, sample, interval := c.supervisor.Latest()
	state := &sensorState{Macmon: status, Sample: sample, Interval: interval}
	if direct := c.latest.Load(); direct != nil {
		state.Direct = *direct
	}
	return state
}

func (c *sensorCollector) stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		c.cancel()
		// Run does not return until the macmon child is killed and reaped.
		c.done.Wait()
	})
}

func readMemoryPressure() string {
	level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return ""
	}
	name, _ := memoryPressureName(level)
	return name
}

func readSwap() (*uint64, *uint64) {
	raw, err := unix.SysctlRaw("vm.swapusage")
	if err != nil {
		return nil, nil
	}
	total, used, ok := parseSwapUsage(raw)
	if !ok {
		return nil, nil
	}
	return &total, &used
}

const thermalPressureNotifyKey = "com.apple.system.thermalpressurelevel"

type thermalPressureReader struct {
	mu         sync.Mutex
	token      int32
	registered bool
}

var darwinThermalPressure thermalPressureReader

func (r *thermalPressureReader) read(ctx context.Context) string {
	if ctx != nil && ctx.Err() != nil {
		return ""
	}
	libs, err := getDarwinLibs()
	if err != nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.registered {
		if libs.notifyRegisterCheck(thermalPressureNotifyKey, &r.token) != notifyStatusOK {
			return ""
		}
		r.registered = true
	}

	var state uint64
	if libs.notifyGetState(r.token, &state) != notifyStatusOK {
		_ = libs.notifyCancel(r.token)
		r.registered = false
		if libs.notifyRegisterCheck(thermalPressureNotifyKey, &r.token) != notifyStatusOK {
			return ""
		}
		r.registered = true
		if libs.notifyGetState(r.token, &state) != notifyStatusOK {
			return ""
		}
	}

	pressure, _ := thermalPressureName(state)
	return pressure
}

func readThermalPressure(ctx context.Context) string {
	return darwinThermalPressure.read(ctx)
}
