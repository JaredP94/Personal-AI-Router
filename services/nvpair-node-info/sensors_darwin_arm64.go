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
	wakeDirect chan struct{}
	cancel     context.CancelFunc
	done       sync.WaitGroup
	stopOnce   sync.Once
}

func startSensorCollector(policy *SamplingPolicy) *sensorCollector {
	ctx, cancel := context.WithCancel(context.Background())
	c := &sensorCollector{
		policy:     policy,
		wakeDirect: make(chan struct{}, 1),
		cancel:     cancel,
	}
	if policy != nil {
		policy.SubscribeRaise(func() {
			select {
			case c.wakeDirect <- struct{}{}:
			default:
			}
		})
	}
	cfg := macmonPolicyConfig(policy, func() time.Duration { return c.interval(time.Now()) },
		[]string{"/opt/homebrew/bin/macmon", "/usr/local/bin/macmon"})
	c.supervisor = newMacmonSupervisor(cfg)
	c.done.Add(2)
	go c.runDirect(ctx)
	go func() {
		defer c.done.Done()
		c.supervisor.Run(ctx)
	}()
	return c
}

func macmonPolicyConfig(policy *SamplingPolicy, interval func() time.Duration, paths []string) macmonConfig {
	cfg := macmonConfig{
		Paths:      paths,
		Interval:   interval,
		BackoffMin: time.Second,
		BackoffMax: 30 * time.Second,
		CheckEvery: time.Second,
	}
	if policy != nil {
		wakeMacmon := make(chan struct{}, 1)
		policy.SubscribeChange(func() {
			select {
			case wakeMacmon <- struct{}{}:
			default:
			}
		})
		cfg.Paused = func() bool { return policy.Mode(time.Now()) != ModeInteractive }
		cfg.NextTransition = func() (time.Duration, bool) { return policy.NextTransition(time.Now()) }
		cfg.Wake = wakeMacmon
		cfg.CheckEvery = 0
	}
	return cfg
}

func (c *sensorCollector) interval(now time.Time) time.Duration {
	if c.policy != nil {
		return c.policy.Interval(now)
	}
	return statsTickInterval
}

func (c *sensorCollector) runDirect(ctx context.Context) {
	defer c.done.Done()
	for {
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		direct := directSensors{
			MemoryPressure:  readMemoryPressure(),
			ThermalPressure: readThermalPressure(ctx),
		}
		direct.SwapTotalBytes, direct.SwapUsedBytes = readSwap()
		c.latest.Store(&direct)

		timer := time.NewTimer(c.interval(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-c.wakeDirect:
			timer.Stop()
		}
	}
}

func (c *sensorCollector) state() *sensorState {
	if c == nil {
		return nil
	}
	status, sample, interval, paused := c.supervisor.LatestState()
	state := &sensorState{Macmon: status, Paused: paused, Sample: sample, Interval: interval}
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
