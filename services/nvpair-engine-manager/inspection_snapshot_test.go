// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestInspectionSnapshot(t *testing.T) {
	t.Run("dispatch", testInspectionSnapshotDispatch)
	t.Run("coalescing and cancellation", testInspectionSnapshotFlight)
	t.Run("stale result discarded", testInspectionSnapshotStale)
	t.Run("pending instability reaches subscriber", testInspectionSnapshotPendingInstability)
	t.Run("lifecycle and silent observation", testInspectionSnapshotEvents)
}

func TestInspectionLMSOperationFencesBothBoundaries(t *testing.T) {
	e := inspectionSnapshotFixture(t)
	st, err := e.state("lmstudio")
	if err != nil {
		t.Skip("LM Studio unsupported on this host")
	}
	s := e.inspection
	if err := lockLMSOperation(context.Background(), st); err != nil {
		t.Fatal("could not take isolated LM Studio operation lock")
	}
	s.mu.Lock()
	during, busy := s.generation, s.busy
	s.mu.Unlock()
	st.unlockOperation()
	s.mu.Lock()
	after, idle := s.generation, s.busy == 0
	s.mu.Unlock()
	if during != 1 || busy != inspectionBit("lmstudio") || after != 2 || !idle {
		t.Fatal("inspection did not fence the start and end of the LM Studio operation")
	}
}

func testInspectionSnapshotDispatch(t *testing.T) {
	e := inspectionSnapshotFixture(t)
	for _, params := range []string{"", `null`, `[]`, `{"engine":"ollama"}`, `{"engine":null}`, `{`, `{} {}`, "{\v}"} {
		msg := inspectionRPC(t, e, params)
		if msg.Error == nil || msg.Error.Code != -32602 {
			t.Error("malformed or nonempty params did not yield -32602")
		}
	}
	var previous inspectionResultFixture
	for _, params := range []string{`{}`, "{ \t\r\n }"} {
		msg := inspectionRPC(t, e, params)
		if msg.Error != nil {
			t.Fatalf("valid RPC code %d", msg.Error.Code)
		}
		var next inspectionResultFixture
		if json.Unmarshal(msg.Result, &next) != nil || next.InstanceID == "" || next.Revision <= previous.Revision || next.Revision > 1<<53-1 || len(next.Entries) != 4 {
			t.Fatal("invalid ordered snapshot")
		}
		if previous.InstanceID != "" && previous.InstanceID != next.InstanceID {
			t.Fatal("instance changed within worker")
		}
		previous = next
	}
	restarted := inspectionSnapshotFixture(t)
	var first inspectionResultFixture
	msg := inspectionRPC(t, restarted, `{}`)
	if json.Unmarshal(msg.Result, &first) != nil || first.InstanceID == "" || first.InstanceID == previous.InstanceID {
		t.Fatal("worker restart did not change identity")
	}
	e.inspection.mu.Lock()
	e.inspection.last.Revision = inspectionMaxRevision
	e.inspection.mu.Unlock()
	if msg := inspectionRPC(t, e, `{}`); msg.Error == nil {
		t.Fatal("revision overflow succeeded")
	}
}

func inspectionReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case item := <-ch:
		return item
	case <-time.After(6 * time.Second):
		t.Fatal("inspection barrier timed out")
	}
	var zero T
	return zero
}

func testInspectionSnapshotFlight(t *testing.T) {
	e := inspectionSnapshotFixture(t)
	s := e.inspection
	entered := make(chan context.Context, 1)
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	s.sample = func(ctx context.Context, _ inspectionMask) inspectionEntries {
		calls.Add(1)
		entered <- ctx
		<-release
		return inspectionEntries{}
	}
	first, second := s.acquire(), s.acquire()
	if first == nil || first != second {
		t.Fatal("requests did not join one flight")
	}
	probe := inspectionReceive(t, entered)
	deadline, ok := probe.Deadline()
	if !ok || time.Until(deadline) > 5*time.Second {
		t.Fatal("unbounded sampler")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.await(ctx, first); !errors.Is(err, context.Canceled) {
		t.Fatal("caller cancellation not honored")
	}
	if probe.Err() != nil || calls.Load() != 1 {
		t.Fatal("cancellation affected other caller")
	}
	st, err := e.state("ollama")
	if err != nil {
		t.Fatal("fixture state")
	}
	// The sampler is still blocked. Invalidation must commit without waiting
	// for I/O, and a fresh request must not start a second blocked sampler.
	committed := make(chan struct{})
	go func() { st.lockOperation(); st.unlockOperation(); close(committed) }()
	inspectionReceive(t, committed)
	if _, err := e.inspectUpdates(context.Background()); !errors.Is(err, errInspectionUnavailable) {
		t.Fatal("stale flight joined or duplicated")
	}
	lastCtx, lastCancel := context.WithCancel(context.Background())
	lastCancel()
	if _, err := s.await(lastCtx, second); !errors.Is(err, context.Canceled) {
		t.Fatal("last waiter blocked")
	}
	inspectionReceive(t, probe.Done())
	if calls.Load() != 1 {
		t.Fatal("samplers accumulated")
	}
}

func testInspectionSnapshotStale(t *testing.T) {
	e := inspectionSnapshotFixture(t)
	s := e.inspection
	orig := s.sample
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	s.sample = func(ctx context.Context, busy inspectionMask) inspectionEntries {
		entries := orig(ctx, busy) // a complete synthetic sample to be superseded
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return entries
	}
	first, second := s.acquire(), s.acquire()
	inspectionReceive(t, entered)
	st, err := e.state("ollama")
	if err != nil {
		close(release)
		t.Fatal("fixture state")
	}
	committed := make(chan struct{})
	go func() { st.lockOperation(); st.unlockOperation(); close(committed) }()
	select {
	case <-committed:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("lifecycle commit waited on sampling")
	}
	close(release)
	for _, f := range []*inspectionFlight{first, second} {
		if _, err := s.await(context.Background(), f); !errors.Is(err, errInspectionUnavailable) {
			t.Fatal("old sample survived generation commit")
		}
	}
	newSample, err := e.inspectUpdates(context.Background())
	if err != nil || newSample.Revision != 1 || calls.Load() != 2 {
		t.Fatal("discarded sample consumed revision or blocked replacement")
	}
}

// Dispatch, ordering and fencing tests use a pure sampler. In particular,
// Darwin's bundled candidates include Applications paths outside t.TempDir.
func inspectionSnapshotFixture(t *testing.T) *Executor {
	t.Helper()
	e := NewExecutor(buildRegistry(""), nil, nil, t.TempDir())
	e.inspection.sample = func(context.Context, inspectionMask) inspectionEntries {
		var entries inspectionEntries
		for i, engine := range inspectionEngines {
			entries[i] = inspectionEntry{Engine: engine, State: "unknown", Reason: "no-proof"}
		}
		return entries
	}
	return e
}

func testInspectionSnapshotPendingInstability(t *testing.T) {
	e := inspectionSnapshotFixture(t)
	s := e.inspection
	sample := s.sample
	var phase atomic.Int32
	s.sample = func(ctx context.Context, busy inspectionMask) inspectionEntries {
		entries := sample(ctx, busy)
		switch phase.Load() {
		case 1:
			entries[0] = entries[0].decision("not-installed", "absent")
		case 2:
			entries[0] = entries[0].decision("blocked", "unstable")
		}
		return entries
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	published := make(chan inspectionSnapshot, 2)
	release := make(chan struct{})
	go s.publish(ctx, func(snapshot inspectionSnapshot) {
		published <- snapshot
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	if _, err := e.inspectUpdates(ctx); err != nil {
		t.Fatal("initial sample")
	}
	phase.Store(1)
	if _, err := e.inspectUpdates(ctx); err != nil {
		t.Fatal("changed sample")
	}
	before := inspectionReceive(t, published) // keep the publisher parked at this stable event
	if before.Entries[0].Reason != "absent" {
		t.Fatal("expected stable publication")
	}
	phase.Store(2)
	manual, err := e.inspectUpdates(ctx)
	if err != nil || manual.Entries[0].Reason != "unstable" {
		t.Fatal("manual unstable sample")
	}
	st, err := e.state("ollama")
	if err != nil {
		t.Fatal("fixture state")
	}
	st.lockOperation()
	defer st.unlockOperation()
	close(release)
	select {
	case event := <-published:
		if event.Entries[0].Reason != "unstable" || event.Revision < manual.Revision || event.Revision <= before.Revision {
			t.Fatal("subscriber did not receive latest invalidation")
		}
	case <-time.After(time.Second):
		t.Fatal("commit dropped pending unstable change before subscriber saw it")
	}
}

func testInspectionSnapshotEvents(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux managed path fixture")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "ollama", "bin", "ollama")
	inspectionWrite(t, bin, "synthetic", 0700)
	var ordinaryEvents atomic.Int32
	e := NewExecutor(buildRegistry(""), nil, func(string, any) { ordinaryEvents.Add(1) }, root)
	st, err := e.state("ollama")
	if err != nil {
		t.Fatal("fixture state")
	}
	st.port = 0         // exercise actual passive commit without listener probes
	st.installed = true // Detect/Status will change only the path
	s := e.inspection
	original := s.sample
	calls := atomic.Int32{}
	start := make(chan inspectionMask, 8)
	s.sample = func(ctx context.Context, busy inspectionMask) inspectionEntries {
		calls.Add(1)
		start <- busy
		return original(ctx, busy)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan inspectionSnapshot, 8)
	go s.publish(ctx, func(snapshot inspectionSnapshot) { events <- snapshot })
	st.lockOperation()
	st.unlockOperation()
	if calls.Load() != 0 {
		t.Fatal("sampled before interest")
	}
	initial, err := e.inspectUpdates(ctx)
	if err != nil || initial.Entries[0].Reason != "no-proof" {
		t.Fatal("initial read")
	}
	inspectionReceive(t, start)
	if status, err := e.Status("ollama"); err != nil || !status.Installed {
		t.Fatal("passive status fixture")
	}
	if ordinaryEvents.Load() != 0 {
		t.Fatal("path-only change emitted ordinary state")
	}
	unstable := inspectionReceive(t, events)
	repaired := inspectionReceive(t, events)
	inspectionReceive(t, start)
	if unstable.Entries[0].Reason != "unstable" || repaired.Entries[0].Reason != "no-proof" || !(initial.Revision < unstable.Revision && unstable.Revision < repaired.Revision) {
		t.Fatal("silent path change did not invalidate and replace")
	}

	st.lockOperation()
	busyInvalidation := inspectionReceive(t, events)
	if busyInvalidation.Entries[0].Reason != "unstable" || busyInvalidation.Revision <= repaired.Revision {
		t.Fatal("lifecycle start did not invalidate")
	}
	busy, err := e.inspectUpdates(ctx)
	if err != nil || busy.Entries[0].Reason != "busy" {
		t.Fatal("lifecycle read waited or used idle evidence")
	}
	if inspectionReceive(t, start)&inspectionBit("ollama") == 0 || inspectionReceive(t, events).Revision != busy.Revision {
		t.Fatal("busy snapshot was not published")
	}
	st.unlockOperation()
	ended := inspectionReceive(t, events)
	checked := inspectionReceive(t, events)
	inspectionReceive(t, start)
	if ended.Entries[0].Reason != "unstable" || checked.Entries[0].Reason != "no-proof" || !(busy.Revision < ended.Revision && ended.Revision < checked.Revision) {
		t.Fatal("terminal operation did not recompute")
	}

	unchanged, err := e.inspectUpdates(ctx)
	if err != nil || unchanged.Revision <= checked.Revision {
		t.Fatal("explicit check did not refresh revision")
	}
	inspectionReceive(t, start)
	s.mu.Lock()
	pending := s.refresh != 0 || s.dirty != 0 || s.changed.Revision != 0 || s.invalidation.Revision != 0 || s.flight != nil
	s.mu.Unlock()
	if pending || len(events) != 0 || calls.Load() != 5 {
		t.Fatal("unchanged reads published or queued a feedback loop")
	}
}
