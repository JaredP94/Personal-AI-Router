// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log/slog"
	"sort"
	"sync"
	"time"

	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"
)

const maxTelemetryMilliseconds = int64(1<<63 - 1)

type telemetryObservation struct {
	value      noderec.NodeTelemetry
	receivedAt time.Time
}

type telemetrySources struct {
	scanner *telemetryObservation
	manual  *telemetryObservation
}

func (s *telemetrySources) setSource(source nodeSource, observation *telemetryObservation) {
	switch source {
	case sourceScanner:
		s.scanner = observation
	case sourceManual:
		s.manual = observation
	}
}

func (s telemetrySources) source(source nodeSource) *telemetryObservation {
	switch source {
	case sourceScanner:
		return s.scanner
	case sourceManual:
		return s.manual
	default:
		return nil
	}
}

func (s telemetrySources) projected() (*telemetryObservation, bool) {
	switch {
	case s.scanner == nil && s.manual == nil:
		return nil, false
	case s.scanner != nil:
		return s.scanner, true
	default:
		return s.manual, true
	}
}

type telemetryCache struct {
	mu    sync.RWMutex
	nodes map[string]telemetrySources
}

func newTelemetryCache() *telemetryCache {
	return &telemetryCache{nodes: make(map[string]telemetrySources)}
}

// Upsert records one source's latest observation and returns the source-aware
// projection to forward. Scanner is authoritative while present; manual
// telemetry is the fallback for nodes without a scanner claim.
func (c *telemetryCache) Upsert(source nodeSource, value noderec.NodeTelemetry, receivedAt time.Time) (noderec.NodeTelemetry, bool) {
	if value.HostUUID == "" {
		return noderec.NodeTelemetry{}, false
	}
	observation := telemetryObservation{
		value:      value,
		receivedAt: receivedAt,
	}

	c.mu.Lock()
	sources := c.nodes[value.HostUUID]
	sources.setSource(source, &observation)
	c.nodes[value.HostUUID] = sources
	projected, ok := sources.projected()
	c.mu.Unlock()
	if !ok {
		return noderec.NodeTelemetry{}, false
	}
	return observedTelemetryAt(*projected, receivedAt), true
}

// Remove drops one source. If another source survives, its current projection
// is returned; otherwise an invalid observation is returned so the scheduler can
// immediately clear the departed node instead of waiting for freshness expiry.
func (c *telemetryCache) Remove(hostUUID string, source nodeSource, now time.Time) (noderec.NodeTelemetry, bool) {
	if hostUUID == "" {
		return noderec.NodeTelemetry{}, false
	}
	c.mu.Lock()
	sources, ok := c.nodes[hostUUID]
	if !ok || sources.source(source) == nil {
		c.mu.Unlock()
		return noderec.NodeTelemetry{}, false
	}
	sources.setSource(source, nil)
	projected, survives := sources.projected()
	if survives {
		c.nodes[hostUUID] = sources
	} else {
		delete(c.nodes, hostUUID)
	}
	c.mu.Unlock()
	if !survives {
		return noderec.NodeTelemetry{HostUUID: hostUUID}, true
	}
	return observedTelemetryAt(*projected, now), true
}

func (c *telemetryCache) Snapshot(now time.Time) []noderec.NodeTelemetry {
	c.mu.RLock()
	out := make([]noderec.NodeTelemetry, 0, len(c.nodes))
	for _, sources := range c.nodes {
		if projected, ok := sources.projected(); ok {
			out = append(out, observedTelemetryAt(*projected, now))
		}
	}
	c.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].HostUUID < out[j].HostUUID })
	return out
}

func observedTelemetryAt(observation telemetryObservation, now time.Time) noderec.NodeTelemetry {
	value := observation.value
	if !value.TelemetryValid {
		value.MSSince = 0
		return value
	}
	if value.MSSince < 0 {
		value.MSSince = 0
	}
	elapsed := now.Sub(observation.receivedAt).Milliseconds()
	if elapsed <= 0 {
		return value
	}
	if elapsed > maxTelemetryMilliseconds-value.MSSince {
		value.MSSince = maxTelemetryMilliseconds
	} else {
		value.MSSince += elapsed
	}
	return value
}

// schedulerTelemetryLive is evaluated under schedulerFeedMu against the
// membership delivered to the scheduler. A proxy reserves before it reports a
// workload, so competing destinations need live priorities even while idle.
func (b *Broker) schedulerTelemetryLive() bool {
	return b.lastSchedulingDemand.Load() || len(b.schedulerNodeIDs) > 1
}

func (b *Broker) ingestTelemetry(source nodeSource, value noderec.NodeTelemetry) {
	b.ingestTelemetryAt(source, value, time.Now())
}

func (b *Broker) ingestTelemetryAt(source nodeSource, value noderec.NodeTelemetry, receivedAt time.Time) {
	if b.telemetry == nil {
		return
	}
	b.schedulerFeedMu.Lock()
	defer b.schedulerFeedMu.Unlock()
	if !b.authorizedTelemetry(source, value.HostUUID, value.PeerRecordID) {
		return
	}
	projected, ok := b.telemetry.Upsert(source, value, receivedAt)
	if ok && b.schedulerTelemetryLive() {
		b.fanTelemetryToScheduler(projected, receivedAt)
	}
}

func (b *Broker) removeTelemetry(source nodeSource, hostUUID string) {
	if b.telemetry == nil {
		return
	}
	b.schedulerFeedMu.Lock()
	defer b.schedulerFeedMu.Unlock()
	now := time.Now()
	projected, ok := b.telemetry.Remove(hostUUID, source, now)
	if ok {
		// Source/proof withdrawal isn't a periodic sample. Revoke a previous
		// ranking immediately, even during the last ten seconds after demand.
		b.fanTelemetryToScheduler(projected, now)
	}
}

// Caller holds schedulerFeedMu across both the cache mutation and this send.
func (b *Broker) fanTelemetryToScheduler(telemetry noderec.NodeTelemetry, projectedAt time.Time) {
	if !b.authorizedTelemetry(sourceScanner, telemetry.HostUUID, telemetry.PeerRecordID) && !b.authorizedTelemetry(sourceManual, telemetry.HostUUID, telemetry.PeerRecordID) {
		telemetry = noderec.NodeTelemetry{HostUUID: telemetry.HostUUID}
	}
	telemetry = observedTelemetryAt(telemetryObservation{value: telemetry, receivedAt: projectedAt}, time.Now())

	scheduler := b.getScheduler()
	if scheduler == nil {
		return
	}
	if err := scheduler.Notify(schedulerwire.MethodTelemetry, telemetry); err != nil {
		slog.Warn("fan telemetry to scheduler failed", "host_uuid", telemetry.HostUUID, "err", err)
	}
}

// replayTelemetryToScheduler seeds a new scheduler or a new period of demand. The
// caller holds schedulerFeedMu, so the replay is an ordered prefix of live
// scanner and manual observations.
func (b *Broker) replayTelemetryToScheduler(scheduler *rpcWorker) int {
	if b.telemetry == nil {
		return 0
	}
	replayed := 0
	snapshotAt := time.Now()
	for _, telemetry := range b.telemetry.Snapshot(snapshotAt) {
		if !b.authorizedTelemetry(sourceScanner, telemetry.HostUUID, telemetry.PeerRecordID) && !b.authorizedTelemetry(sourceManual, telemetry.HostUUID, telemetry.PeerRecordID) {
			continue
		}
		telemetry = observedTelemetryAt(telemetryObservation{value: telemetry, receivedAt: snapshotAt}, time.Now())
		if err := scheduler.Notify(schedulerwire.MethodTelemetry, telemetry); err != nil {
			slog.Warn("replay telemetry to scheduler failed", "host_uuid", telemetry.HostUUID, "err", err)
			break
		}
		replayed++
	}
	return replayed
}
