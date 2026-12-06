// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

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
