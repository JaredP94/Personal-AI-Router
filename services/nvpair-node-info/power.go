// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"sync"
	"time"
)

const powerSourceCacheTTL = 30 * time.Second

// powerSourceMonitor caches whether the host is currently running on battery
// power so HTTP handlers avoid querying OS power APIs on every poll.
type powerSourceMonitor struct {
	mu          sync.Mutex
	ttl         time.Duration
	now         func() time.Time
	readBattery func() bool
	checkedAt   time.Time
	hasChecked  bool
	onBattery   bool
}

func startPowerSourceMonitor() *powerSourceMonitor {
	return newPowerSourceMonitor(powerSourceCacheTTL, isHostOnBattery)
}

func newPowerSourceMonitor(ttl time.Duration, readBattery func() bool) *powerSourceMonitor {
	return &powerSourceMonitor{
		ttl:         ttl,
		now:         time.Now,
		readBattery: readBattery,
	}
}

func (m *powerSourceMonitor) OnBattery() bool {
	if m == nil || m.readBattery == nil {
		return false
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hasChecked && m.ttl > 0 && now.Sub(m.checkedAt) < m.ttl {
		return m.onBattery
	}
	m.onBattery = m.readBattery()
	m.checkedAt = now
	m.hasChecked = true
	return m.onBattery
}
