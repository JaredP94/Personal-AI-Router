// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	inspectionMethod      = "engine:inspect-updates"
	inspectionChanged     = "engine:updates-changed"
	inspectionTimeout     = 5 * time.Second
	inspectionMaxRevision = 1<<53 - 1
)

var errInspectionUnavailable = errors.New("inspection unavailable")

type inspectionSnapshot struct {
	InstanceID string            `json:"instanceId"`
	Revision   uint64            `json:"revision"`
	Entries    inspectionEntries `json:"entries"`
}

type inspectionChange uint8

const (
	inspectionObserved inspectionChange = iota
	inspectionOperationStarted
	inspectionOperationEnded
)

type inspectionFlight struct {
	generation uint64
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	snapshot   inspectionSnapshot
	waiters    int
	automatic  bool
}

type inspectionSource struct {
	bundled    *Registry
	instanceID string
	wake       chan struct{}
	sample     func(context.Context, inspectionMask) inspectionEntries

	// Engine state commits may take mu while holding engineState.mu. Never
	// take an engine mutex, touch the filesystem or call the codec under mu.
	mu           sync.Mutex
	generation   uint64
	interested   bool
	busy         inspectionMask
	dirty        inspectionMask
	refresh      inspectionMask
	flight       *inspectionFlight
	last         inspectionSnapshot
	published    inspectionSnapshot // most recent snapshot selected by the notification lane
	invalidation inspectionSnapshot
	changed      inspectionSnapshot
}

func newInspectionSource() *inspectionSource {
	return &inspectionSource{bundled: buildRegistry(""), instanceID: uuid.NewString(), wake: make(chan struct{}, 1)}
}

func validInspectionParams(params []byte) bool {
	const whitespace = " \t\r\n"
	p := bytes.Trim(params, whitespace)
	return len(p) >= 2 && p[0] == '{' && p[len(p)-1] == '}' && len(bytes.Trim(p[1:len(p)-1], whitespace)) == 0
}

// commit advances the generation at the state change, not at notification
// time. The caller kicks the publisher after releasing the state mutex.
func (s *inspectionSource) commit(bit inspectionMask, change inspectionChange) bool {
	if s == nil || bit == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch change {
	case inspectionOperationStarted:
		s.busy |= bit
		s.refresh &^= bit
	case inspectionOperationEnded:
		s.busy &^= bit
	}
	s.generation++
	if !s.interested {
		return false
	}
	s.dirty |= bit
	s.changed = inspectionSnapshot{} // staged only; not yet on the publication lane
	if s.busy&bit == 0 {
		s.refresh |= bit
	}
	return true
}

func (s *inspectionSource) kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (e *Executor) inspectUpdates(ctx context.Context) (inspectionSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, inspectionTimeout)
	defer cancel()
	s := e.inspection
	if err := ctx.Err(); err != nil {
		return inspectionSnapshot{}, err
	}
	if s == nil {
		return inspectionSnapshot{}, errInspectionUnavailable
	}
	f := s.acquire()
	if f == nil {
		return inspectionSnapshot{}, errInspectionUnavailable
	}
	return s.await(ctx, f)
}

func (s *inspectionSource) acquire() *inspectionFlight {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interested = true
	f := s.flight
	if f != nil && (f.generation != s.generation || f.ctx.Err() != nil) {
		// Do not grow a queue of filesystem samplers behind a stalled syscall.
		return nil
	}
	if f == nil {
		f = s.startLocked(context.Background(), false)
	}
	f.waiters++
	return f
}

func (s *inspectionSource) await(ctx context.Context, f *inspectionFlight) (inspectionSnapshot, error) {
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		f.waiters--
		if f.waiters == 0 && !f.automatic {
			f.cancel()
		}
	}()
	select {
	case <-ctx.Done():
		return inspectionSnapshot{}, ctx.Err()
	case <-f.ctx.Done():
		// A successful result may already be ready when the sampler releases
		// its timer. Read it if so; do not wait beyond the deadline otherwise.
		select {
		case <-f.done:
		default:
			return inspectionSnapshot{}, errInspectionUnavailable
		}
	case <-f.done:
	}
	if err := ctx.Err(); err != nil {
		return inspectionSnapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.generation != s.generation || f.snapshot.Revision == 0 {
		return inspectionSnapshot{}, errInspectionUnavailable
	}
	return f.snapshot, nil
}

func (s *inspectionSource) startLocked(parent context.Context, automatic bool) *inspectionFlight {
	ctx, cancel := context.WithTimeout(parent, inspectionTimeout)
	f := &inspectionFlight{generation: s.generation, ctx: ctx, cancel: cancel, done: make(chan struct{}), automatic: automatic}
	s.flight = f
	s.refresh = 0 // this sample satisfies all currently pending refreshes
	busy := s.busy
	go func() {
		defer f.cancel()
		entries := s.sample(ctx, busy)
		s.mu.Lock()
		if ctx.Err() == nil && f.generation == s.generation {
			s.invalidateLocked()
			previous := s.last
			f.snapshot = s.advanceLocked(entries)
			if f.snapshot.Revision != 0 && (previous.Entries != entries) && (previous.Revision != 0 || automatic) {
				s.changed = f.snapshot
			}
		}
		s.flight = nil
		close(f.done)
		s.mu.Unlock()
		s.kick()
	}()
	return f
}

func (s *inspectionSource) advanceLocked(entries inspectionEntries) inspectionSnapshot {
	if s.last.Revision == inspectionMaxRevision {
		return inspectionSnapshot{}
	}
	s.last = inspectionSnapshot{s.instanceID, s.last.Revision + 1, entries}
	return s.last
}

func (s *inspectionSource) invalidateLocked() {
	dirty := s.dirty
	s.dirty = 0
	if dirty == 0 || s.last.Revision == 0 {
		return
	}
	entries := s.last.Entries
	for i, row := range entries {
		if dirty&(1<<i) != 0 {
			row.InstalledVersion = ""
			entries[i] = row.decision("blocked", "unstable")
		}
	}
	// The latest sample may be an unstable reply that only one caller saw.
	// Even if this commit leaves the entries unchanged, notify subscribers
	// when the lane has not published that state. Also fence callers that
	// could have seen a newer, unbroadcast reply since that publication.
	if entries != s.last.Entries || entries != s.published.Entries || s.last.Revision > s.published.Revision {
		s.invalidation = s.advanceLocked(entries)
	}
}

// Run one ordered notification lane. Selecting a snapshot under mu is its
// enqueue point; the codec may backpressure the lane but not state commits.
// Coalesce pending invalidation and changed snapshots, in revision order.
// Neither receipt of an event nor an unchanged sample schedules a new read.
func (s *inspectionSource) publish(ctx context.Context, notify func(inspectionSnapshot)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
		for ctx.Err() == nil {
			s.mu.Lock()
			s.invalidateLocked()
			next := s.invalidation
			s.invalidation = inspectionSnapshot{}
			if next.Revision == 0 {
				next = s.changed
				s.changed = inspectionSnapshot{}
			}
			if next.Revision != 0 {
				s.published = next
			} else if s.refresh != 0 && s.flight == nil {
				s.startLocked(ctx, true)
			}
			s.mu.Unlock()
			if next.Revision == 0 {
				break
			}
			notify(next)
		}
	}
}
