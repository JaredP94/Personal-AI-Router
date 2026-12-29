// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func expectWorkerHealth(t *testing.T, status WorkerStatus, want bool) {
	t.Helper()
	wire, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Healthy *bool `json:"healthy"`
	}
	if err := json.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	if got.Healthy == nil || *got.Healthy != want {
		t.Errorf("want healthy:%t in %s", want, wire)
	}
}

func TestWorkerHealthSnapshotLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 30 * time.Second
		fail := errors.New("not responding")
		h := newFakeHandle()
		s := newSupervisor("proxy", fastPolicy(0, 0), func() (supervisedHandle, error) { return h, nil })
		probes := []error{nil, fail, fail, nil}
		var calls atomic.Int32
		s.hang = hangPolicy{sweep: &healthSweep{interval: interval}, probe: func(context.Context) error {
			return probes[calls.Add(1)-1]
		}}
		states := captureStates(s)
		var updates []WorkerStatus
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		defer s.Stop()
		assertUpdate := func(count int, state WorkerState, healthy bool) {
			t.Helper()
			synctest.Wait()
			for len(states) > 0 {
				updates = append(updates, <-states)
			}
			if len(updates) != count || updates[len(updates)-1].State != state {
				t.Fatalf("want %d updates, latest %s: %+v", count, state, updates)
			}
			expectWorkerHealth(t, updates[len(updates)-1], healthy)
		}
		assertUpdate(1, WorkerRunning, false)
		time.Sleep(interval)
		assertUpdate(2, WorkerRunning, true)
		if !updates[0].Since.Equal(updates[1].Since) {
			t.Error("health proof changed the running state's timestamp")
		}
		time.Sleep(interval)
		assertUpdate(2, WorkerRunning, true)
		time.Sleep(interval)
		assertUpdate(3, WorkerDegraded, false)
		time.Sleep(interval)
		assertUpdate(4, WorkerRunning, true)
		s.Stop()
		assertUpdate(5, WorkerRunning, false)
	})
}

func TestWorkerHealthSnapshotClearsOnRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 30 * time.Second
		s := newSupervisor("test", fastPolicy(0, 0), func() (supervisedHandle, error) {
			return newFakeHandle(), nil
		})
		s.hang = hangPolicy{sweep: &healthSweep{interval: interval}, probe: func(context.Context) error { return nil }}
		states := captureStates(s)
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		defer s.Stop()
		expectWorkerHealth(t, receiveStatus(t, states, "running", 0), false)
		synctest.Wait()
		time.Sleep(interval)
		expectWorkerHealth(t, receiveStatus(t, states, "running", 0), true)
		s.Retry()
		expectWorkerHealth(t, receiveStatus(t, states, "restarting", 0), false)
		expectWorkerHealth(t, receiveStatus(t, states, "running", 0), false)
	})
}

func TestWorkerHealthSnapshotFencesLateProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 30 * time.Second
		old, next := newFakeHandle(), newFakeHandle()
		h := old
		s := newSupervisor("proxy", fastPolicy(1, 0), func() (supervisedHandle, error) {
			result := h
			h = next
			return result, nil
		})
		late := make(chan struct{})
		var calls atomic.Int32
		s.hang = hangPolicy{sweep: &healthSweep{interval: interval}, probe: func(ctx context.Context) error {
			if calls.Add(1) == 1 {
				<-late
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		}}
		states := captureStates(s)
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		defer s.Stop()
		synctest.Wait()
		time.Sleep(interval)
		synctest.Wait()
		old.crash()
		time.Sleep(s.policy.backoff(1) + time.Millisecond)
		synctest.Wait()
		close(late)
		time.Sleep(3 * interval)
		synctest.Wait()
		var updates []WorkerStatus
		for len(states) > 0 {
			updates = append(updates, <-states)
		}
		if calls.Load() < 3 || len(updates) != 4 || updates[2].State != WorkerRunning || updates[3].State != WorkerDegraded {
			t.Fatalf("want unresponsive replacement to degrade, got %d calls and statuses %+v", calls.Load(), updates)
		}
		for _, status := range updates {
			expectWorkerHealth(t, status, false)
		}
	})
}

// An expired RPC may take time to unwind. It must not multiply calls to the
// same generation, nor keep the watchdog from charging later missed probes.
func TestHealthSweepBoundsExpiredProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 30 * time.Second
		b := &Broker{workerHealthInterval: interval}
		b.initWorkerRegistry()
		s := b.scannerSup
		release := make(chan struct{})
		defer close(release)
		var calls atomic.Int32
		s.hang.probe = func(context.Context) error {
			calls.Add(1)
			<-release
			return nil
		}
		result := make(chan watchResult, 1)
		go func() { result <- s.watch(newFakeHandle(), nil, func(error) {}) }()
		time.Sleep(3*interval + s.hang.deadline)
		synctest.Wait()
		select {
		case got := <-result:
			if got != watchUnresponsive {
				t.Errorf("watch = %v, want hang restart", got)
			}
		default:
			close(s.stopCh)
			t.Error("watchdog did not restart after three missed deadlines")
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("%d simultaneous probes to one hung generation, want 1", got)
		}
	})
}

func TestHealthSweepAlignsStaggeredWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 30 * time.Second
		b := &Broker{workerHealthInterval: interval}
		b.initWorkerRegistry()
		start := time.Now()
		// Run the actual registry policies. Keep a scanner probe in flight
		// over the third sweep: it must neither overlap nor delay settings.
		watch := func(s *supervisor, blockSecond bool) *[]time.Duration {
			var times []time.Duration
			s.hang.deadline = 2 * interval
			s.hang.probe = func(ctx context.Context) error {
				times = append(times, time.Since(start))
				if blockSecond && len(times) == 2 {
					<-ctx.Done()
				}
				return ctx.Err()
			}
			go s.watch(newFakeHandle(), nil, nil)
			t.Cleanup(func() { close(s.stopCh) })
			synctest.Wait()
			return &times
		}
		scanner := watch(b.scannerSup, true)
		time.Sleep(10 * time.Second)
		settings := watch(b.settingsSup, false)
		time.Sleep(3*interval - 10*time.Second)
		synctest.Wait()
		check := func(name string, got, want []time.Duration) {
			t.Helper()
			if !slices.Equal(got, want) {
				t.Errorf("%s probes at %v, want %v", name, got, want)
			}
		}
		check("scanner", *scanner, []time.Duration{interval, 2 * interval})
		check("settings", *settings, []time.Duration{interval + 10*time.Second, 2 * interval, 3 * interval})
	})
}
