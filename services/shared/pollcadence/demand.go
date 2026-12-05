// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package pollcadence schedules node-info reads according to broker demand.
package pollcadence

import (
	"context"
	"sync"
	"time"
)

const IdleInterval = 15 * time.Second

// Demand broadcasts transitions to all polling loops. Its zero value is idle.
type Demand struct {
	mu      sync.Mutex
	active  bool
	changed chan struct{}
}

func (d *Demand) Load() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.active }
func (d *Demand) Store(active bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if active != d.active {
		d.active = active
		if d.changed != nil {
			close(d.changed)
			d.changed = nil
		}
	}
}
func (d *Demand) observe() (bool, <-chan struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.changed == nil {
		d.changed = make(chan struct{})
	}
	return d.active, d.changed
}

// Run dispatches promptly on a raise (including startup with demand), then at
// the selected cadence. Callers own per-node concurrency and request lifetimes.
func (d *Demand) Run(ctx context.Context, fast, idle time.Duration, poll func()) {
	timer := time.NewTimer(idle)
	defer timer.Stop()
	wasActive := false
	for ctx.Err() == nil {
		active, changed := d.observe()
		interval := idle
		if active {
			interval = fast
			if !wasActive {
				poll()
			}
		}
		wasActive = active
		timer.Reset(interval)
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-timer.C:
			poll()
		}
	}
}
