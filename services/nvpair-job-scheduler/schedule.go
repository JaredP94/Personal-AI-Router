// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"nvpair-shared/schedulerwire"
)

// schedulerEngines is the fixed set of engine-specific output contracts. All
// receive the same node-wide ranking because their work shares node resources.
var schedulerEngines = []string{"ollama", "lmstudio", "omlx", "llamacpp"}

// NodeRank is retained as the scheduler's public status type while the wire
// definition is shared with the broker and proxies.
type NodeRank = schedulerwire.NodeRank

// schedulePriorityParams preserves the local name used by existing scheduler
// tests while the payload itself is now shared across processes.
type schedulePriorityParams = schedulerwire.EnginePriority

// EngineSchedule is the per-engine view surfaced by scheduler:get-status.
type EngineSchedule struct {
	Engine        string     `json:"engine"`
	Emitted       []NodeRank `json:"emitted"`
	LastEmittedAt int64      `json:"lastEmittedAt"`
}

// engineState is the last rank snapshot emitted for an engine, kept so the
// scheduler emits only when its order, pending counts, or GPU pressure changes.
type engineState struct {
	ranks         []NodeRank
	lastEmittedAt int64
}

func (m *Manager) wakeScheduleLoop() {
	select {
	case m.scheduleChanged <- struct{}{}:
	default:
	}
}

// Events reconcile synchronously. This loop covers only forced ticks, the job
// reconciliation cadence, and the exact instant a valid GPU observation ages
// out. With no deadlines the nil timer channel leaves the goroutine parked.
func (m *Manager) scheduleLoop(ctx context.Context) {
	var jobTick time.Time
	var lastInterval time.Duration
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		now := time.Now()
		m.mu.Lock()
		if len(m.catalog) == 0 {
			jobTick = time.Time{}
		} else if jobTick.IsZero() || m.interval != lastInterval {
			jobTick = now.Add(m.interval)
		}
		lastInterval = m.interval
		due := jobTick
		expired := false
		for id, state := range m.telemetry {
			if !state.valid {
				continue
			}
			// The freshness window includes its upper bound.
			end := state.receivedAt.Add(gpuTelemetryFreshness - state.ageAtReceipt + time.Nanosecond)
			if !now.Before(end) {
				state.valid = false
				m.telemetry[id] = state
				expired = true
			} else if due.IsZero() || end.Before(due) {
				due = end
			}
		}
		m.mu.Unlock()
		if expired || (!jobTick.IsZero() && !now.Before(jobTick)) {
			if !jobTick.After(now) {
				jobTick = time.Time{}
			}
			m.recomputeAll(false)
			continue
		}

		var timeout <-chan time.Time
		if !due.IsZero() {
			if timer == nil {
				timer = time.NewTimer(time.Until(due))
			} else {
				timer.Reset(time.Until(due))
			}
			timeout = timer.C
		} else if timer != nil {
			timer.Stop()
		}
		select {
		case <-ctx.Done():
			return
		case <-m.tickCh:
			m.recomputeAll(true)
		case <-m.scheduleChanged:
		case <-timeout:
		}
	}
}

func (m *Manager) recomputeAll(force bool) {
	m.recomputeMu.Lock()
	defer m.recomputeMu.Unlock()

	order, ranks := m.rank()
	for _, e := range schedulerEngines {
		m.emitIfChanged(e, order, ranks, force)
	}
}

// rank computes the workload and GPU-pressure node-wide order (spec §7.2).
func (m *Manager) rank() ([]string, []NodeRank) {
	return m.rankAt(time.Now())
}

// rankAt exists so freshness behavior can be tested without wall-clock sleeps.
// Pending includes queued+running workloads from every engine scheduledOn a
// discovered node. Nodes sort by pending+pressure, then pressure, then stable id.
func (m *Manager) rankAt(now time.Time) ([]string, []NodeRank) {
	m.mu.Lock()
	pending := make(map[string]int, len(m.nodes))
	for id := range m.nodes {
		pending[id] = 0
	}
	for _, w := range m.catalog {
		if !isPending(w) {
			continue
		}
		if w.ScheduledOn == "" {
			continue // unplaced work counts toward no node
		}
		if _, ok := m.nodes[w.ScheduledOn]; ok {
			pending[w.ScheduledOn]++
		}
	}
	ranks := make([]NodeRank, 0, len(m.nodes))
	for id := range m.nodes {
		state, ok := m.telemetry[id]
		ranks = append(ranks, NodeRank{
			ID:          id,
			Pending:     pending[id],
			GPUPressure: effectiveGPUPressure(state, ok, now),
		})
	}
	m.mu.Unlock()

	sort.Slice(ranks, func(i, j int) bool {
		leftLoad := ranks[i].Pending + ranks[i].GPUPressure
		rightLoad := ranks[j].Pending + ranks[j].GPUPressure
		if leftLoad != rightLoad {
			return leftLoad < rightLoad
		}
		if ranks[i].GPUPressure != ranks[j].GPUPressure {
			return ranks[i].GPUPressure < ranks[j].GPUPressure
		}
		return ranks[i].ID < ranks[j].ID
	})
	order := make([]string, len(ranks))
	for i := range ranks {
		ranks[i].Rank = i
		order[i] = ranks[i].ID
	}
	return order, ranks
}

// emitIfChanged publishes a shared ranking through one engine output only when
// its order, pending counts, or pressure differ from the last emission (or when
// forced).
// The notify happens outside the state lock so a slow write never stalls
// ingestion.
func (m *Manager) emitIfChanged(engine string, order []string, ranks []NodeRank, force bool) {
	m.mu.Lock()
	prev := m.emitted[engine]
	changed := force || !equalRanks(prev.ranks, ranks)
	if changed {
		m.emitted[engine] = engineState{ranks: ranks, lastEmittedAt: time.Now().UnixMilli()}
	}
	m.mu.Unlock()

	if !changed {
		return
	}
	payload := schedulerwire.EnginePriority{Engine: engine, Nodes: order, Ranks: ranks}
	if err := m.codec.Notify("schedule:priority", payload); err != nil {
		slog.Warn("emit schedule:priority failed", "engine", engine, "err", err)
		return
	}
	slog.Info("emitted priority", "engine", engine, "nodes", order)
}

// status snapshots the scheduler state for scheduler:get-status.
func (m *Manager) status() statusResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	engines := make(map[string]EngineSchedule, len(schedulerEngines))
	for _, e := range schedulerEngines {
		st := m.emitted[e]
		emitted := st.ranks
		if emitted == nil {
			emitted = []NodeRank{}
		}
		engines[e] = EngineSchedule{Engine: e, Emitted: emitted, LastEmittedAt: st.lastEmittedAt}
	}
	return statusResult{IntervalMs: m.interval.Milliseconds(), Engines: engines}
}

// statusResult is the scheduler:get-status response shape.
type statusResult struct {
	IntervalMs int64                     `json:"interval_ms"`
	Engines    map[string]EngineSchedule `json:"engines"`
}

func equalRanks(a, b []NodeRank) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
