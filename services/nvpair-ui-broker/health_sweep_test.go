// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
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
		expectWorkerHealth(t, receiveStatus(t, states, "running", 0), false)
		expectWorkerHealth(t, receiveStatus(t, states, "restarting", 0), false)
		expectWorkerHealth(t, receiveStatus(t, states, "running", 0), false)
	})
}

type blockingHealthStopHandle struct {
	pidHandle
	stopping chan struct{}
	release  chan struct{}
}

func (h *blockingHealthStopHandle) Stop() {
	close(h.stopping)
	<-h.release
}

func TestWorkerHealthSnapshotClearsBeforeBlockingStop(t *testing.T) {
	for _, how := range []string{"restart", "hang"} {
		t.Run(how, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const interval = 30 * time.Second
				h := &blockingHealthStopHandle{
					pidHandle: pidHandle{newFakeHandle()},
					stopping:  make(chan struct{}),
					release:   make(chan struct{}),
				}
				var spawned bool
				s := newSupervisor("test", noRestartPolicy(), func() (supervisedHandle, error) {
					if spawned {
						return newFakeHandle(), nil
					}
					spawned = true
					return h, nil
				})
				var calls atomic.Int32
				s.hang = hangPolicy{
					sweep: &healthSweep{interval: interval},
					// Exercise teardown while still healthy. The default hang
					// policy already degrades before deciding to restart.
					restart: how == "hang", restartAfter: 1, degradeAfter: 2,
					probe: func(context.Context) error {
						if calls.Add(1) == 1 {
							return nil
						}
						return errors.New("miss")
					},
				}
				b := &Broker{codec: NewCodec(&bytes.Buffer{}), workerEntries: []*workerEntry{{status: WorkerStatus{Name: s.name}}}}
				s.onState = b.updateWorker
				if err := s.Start(); err != nil {
					t.Fatal(err)
				}
				defer s.Stop()
				defer close(h.release)
				synctest.Wait()
				time.Sleep(interval)
				synctest.Wait()
				before := b.workerSnapshot().Workers[0]
				expectWorkerHealth(t, before, true)
				if how == "restart" {
					s.Retry()
				} else {
					time.Sleep(interval)
				}
				select {
				case <-h.stopping:
				case <-time.After(time.Second):
					t.Fatal("worker did not enter Stop")
				}
				latest := b.workerSnapshot().Workers[0]
				before.Healthy = false
				if latest != before {
					t.Fatalf("snapshot during blocked Stop = %+v, want %+v", latest, before)
				}
			})
		})
	}
}

// Pause the select after starting the first probe so the test can queue both
// events. Returning nil for that select only forces it to choose the probe,
// rather than letting Go randomly choose between two ready cases. Subsequent
// Done calls observe the actual (closed) channel, just like the exit recheck.
type simultaneousProbeExitHandle struct {
	*fakeHandle
	selecting, release chan struct{}
	doneCalls          int
	forceProbe         bool
}

func (h *simultaneousProbeExitHandle) Done() <-chan struct{} {
	h.doneCalls++
	if h.doneCalls == 2 {
		close(h.selecting)
		<-h.release
		if h.forceProbe {
			return nil
		}
	}
	return h.fakeHandle.Done()
}

func TestWorkerHealthSnapshotPrefersReadyExit(t *testing.T) {
	for _, branch := range []string{"both select cases", "probe selected"} {
		t.Run(branch, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const interval = 30 * time.Second
				h := &simultaneousProbeExitHandle{
					fakeHandle: newFakeHandle(),
					selecting:  make(chan struct{}),
					release:    make(chan struct{}),
					forceProbe: branch == "probe selected",
				}
				s := newSupervisor("test", noRestartPolicy(), func() (supervisedHandle, error) { return h, nil })
				s.hang = hangPolicy{sweep: &healthSweep{interval: interval}, probe: func(context.Context) error { return nil }}
				states := captureStates(s)
				if err := s.Start(); err != nil {
					t.Fatal(err)
				}
				defer s.Stop()
				synctest.Wait()
				time.Sleep(interval)
				<-h.selecting
				synctest.Wait() // The successful probe result is buffered before either case can run.
				h.crash()
				close(h.release)
				synctest.Wait()
				var updates []WorkerStatus
				for len(states) > 0 {
					updates = append(updates, <-states)
				}
				if len(updates) != 2 || updates[0].Healthy || updates[1].State != WorkerExhausted || updates[1].Healthy {
					t.Fatalf("want only unproved running and exhausted snapshots, got %+v", updates)
				}
			})
		})
	}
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
