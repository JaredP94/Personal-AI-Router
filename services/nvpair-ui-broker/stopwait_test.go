// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os/exec"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// closeRecorder is an io.Closer that records whether Close was called.
type closeRecorder struct {
	mu     sync.Mutex
	closed bool
}

func (c *closeRecorder) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *closeRecorder) wasClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// TestWaitForStdinCloseWaitsForOrderlyExit covers the ordinary path: signal
// shutdown by closing stdin, then let the worker finish on its own. Nothing may
// be signalled while the worker is still inside its grace.
func TestWaitForStdinCloseWaitsForOrderlyExit(t *testing.T) {
	resetTeardownClock()
	stdin := &closeRecorder{}
	done := make(chan struct{})
	returned := make(chan struct{})
	go func() {
		waitForStdinClose("scanner", nil, stdin, done)
		close(returned)
	}()

	select {
	case <-returned:
		t.Fatal("returned before the worker exited")
	case <-time.After(200 * time.Millisecond):
	}
	if !stdin.wasClosed() {
		t.Fatal("did not close stdin to signal shutdown")
	}

	close(done)
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("did not return after the worker exited")
	}
}

// TestWaitForStdinCloseGivesUpWithoutProcess is the anti-deadlock guarantee. A
// worker that never exits must not park teardown forever: before this was
// bounded, a worker blocked in write() on a full stderr pipe held the broker here
// until it was force-killed from outside, skipping its remaining shutdown work.
func TestWaitForStdinCloseGivesUpWithoutProcess(t *testing.T) {
	resetTeardownClock()
	stdin := &closeRecorder{}
	done := make(chan struct{})
	defer close(done)

	returned := make(chan struct{})
	go func() {
		waitForStdinClose("scanner", nil, stdin, done)
		close(returned)
	}()

	// No process handle to escalate to, so it must abandon the join after the
	// grace rather than waiting on an exit that is never coming.
	select {
	case <-returned:
	case <-time.After(workerStopGrace + 3*time.Second):
		t.Fatal("never returned for a worker that does not exit; teardown can still deadlock")
	}
}

// TestWaitForStdinCloseKillsWorkerThatIgnoresShutdown checks the escalation
// actually reaches a real process that will not leave on its own.
func TestWaitForStdinCloseKillsWorkerThatIgnoresShutdown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell to spawn a signal-ignoring sleeper")
	}
	resetTeardownClock()

	// Ignore SIGTERM so the terminate step cannot be what ends it, forcing the
	// kill step to be exercised.
	cmd := exec.Command("/bin/sh", "-c", "trap '' TERM; sleep 120")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	returned := make(chan struct{})
	go func() {
		waitForStdinClose("scanner", cmd, stdin, done)
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(workerStopGrace + 4*workerSignalGrace + 5*time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("escalation never completed for a worker that ignores shutdown")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("worker was left running after the join returned")
	}
}

// TestTeardownBudgetCapsAggregateWait is the guarantee that per-worker graces
// cannot add up past the shared budget even if called sequentially. Production
// joins fan out; this exercises the deadline's worst-case accounting directly.
func TestTeardownBudgetCapsAggregateWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetTeardownClock()
		defer resetTeardownClock()
		beginTeardown()

		// Never closed: every worker hangs, the worst case.
		done := make(chan struct{})
		defer close(done)

		const workers = 11
		started := time.Now()
		for i := 0; i < workers; i++ {
			waitForStdinClose("scanner", nil, &closeRecorder{}, done)
		}
		elapsed := time.Since(started)

		unbounded := workers * workerStopGrace
		if elapsed >= unbounded {
			t.Fatalf("aggregate wait %v did not improve on the unbounded %v", elapsed, unbounded)
		}
		// No per-worker floor extends the deadline once the budget is spent.
		ceiling := teardownBudget + time.Second
		if elapsed > ceiling {
			t.Fatalf("aggregate wait %v exceeded the budgeted ceiling %v", elapsed, ceiling)
		}
		if elapsed != teardownBudget {
			t.Fatalf("aggregate wait %v, want the full budget %v", elapsed, teardownBudget)
		}
	})
}

// TestGraceForClipsToRemainingBudget checks a worker still gets its own grace when
// the budget is untouched, and is clipped rather than starved once it is spent.
// TestGraceForIgnoresBudgetOutsideTeardown is the regression guard for a
// process-global clock armed by the wrong join. supervisor.Restart stops a worker
// at ordinary runtime — LM Studio port reconciliation does it on every rebind — and
// arming the budget there left it permanently spent, so the real shutdown gave
// every worker the floor and signalled engine-manager almost immediately.
func TestGraceForIgnoresBudgetOutsideTeardown(t *testing.T) {
	resetTeardownClock()

	// A restart-shaped stop, long before any shutdown. It must not be clipped, and
	// it must not arm anything.
	if got := graceFor("lmstudio-proxy"); got != workerStopGrace {
		t.Fatalf("restart-path grace = %v, want its full %v", got, workerStopGrace)
	}
	stdin := &closeRecorder{}
	done := make(chan struct{})
	close(done)
	waitForStdinClose("lmstudio-proxy", nil, stdin, done)

	// The later real teardown must still start with a full budget.
	beginTeardown()
	if got := graceFor(engineManagerWorkerName); got != engineManagerStopGrace {
		t.Fatalf("engine-manager grace after an earlier restart = %v, want its full %v",
			got, engineManagerStopGrace)
	}
}

// Concurrent joins read the same budget, with no engine-manager reservation
// starving ordinary workers while several seconds remain.
func TestGraceForSharesRemainingBudget(t *testing.T) {
	setTeardownStart(time.Now().Add(-teardownBudget / 2))
	t.Cleanup(resetTeardownClock)
	if got := graceFor("scanner"); got != workerStopGrace {
		t.Fatalf("ordinary worker grace = %v, want %v", got, workerStopGrace)
	}
	if got := graceFor(engineManagerWorkerName); got < teardownBudget/2-100*time.Millisecond || got > teardownBudget/2 {
		t.Fatalf("engine-manager grace = %v, want about half the budget", got)
	}
}

// TestEngineShutdownDeadlineDrawsOnTheBudget checks the one step that used to have
// no deadline at all cannot spend the whole window before a worker is joined.
func TestEngineShutdownDeadlineDrawsOnTheBudget(t *testing.T) {
	resetTeardownClock()
	if got := engineShutdownDeadline(); got != engineStopAllBudget {
		t.Fatalf("deadline outside teardown = %v, want %v", got, engineStopAllBudget)
	}

	setTeardownStart(time.Now().Add(-(teardownBudget - workerCleanupReserve - time.Second)))
	got := engineShutdownDeadline()
	if got > time.Second || got < 250*time.Millisecond {
		t.Fatalf("deadline with 1s before the cleanup reserve = %v, want about 1s", got)
	}

	setTeardownStart(time.Now().Add(-(teardownBudget - workerCleanupReserve)))
	if got := engineShutdownDeadline(); got != 0 {
		t.Fatalf("engine preparation consumed the final worker reserve: %v", got)
	}

	setTeardownStart(time.Now().Add(-2 * teardownBudget))
	if got := engineShutdownDeadline(); got != 0 {
		t.Fatalf("deadline with a spent budget = %v, want zero", got)
	}
}

func TestGraceForClipsToRemainingBudget(t *testing.T) {
	setTeardownStart(time.Now())

	if got := graceFor("scanner"); got != workerStopGrace {
		t.Fatalf("first worker grace = %v, want its full %v", got, workerStopGrace)
	}
	if got := graceFor(engineManagerWorkerName); got != engineManagerStopGrace {
		t.Fatalf("engine-manager grace = %v, want its full %v", got, engineManagerStopGrace)
	}

	// Pretend teardown began long enough ago that the budget is gone.
	setTeardownStart(time.Now().Add(-2 * teardownBudget))
	if got := graceFor("scanner"); got != 0 {
		t.Fatalf("grace with a spent budget = %v, want zero", got)
	}

	// Halfway through the budget a long grace is clipped, not refused.
	setTeardownStart(time.Now().Add(-(teardownBudget - 2*time.Second)))
	got := graceFor(engineManagerWorkerName)
	if got > 2*time.Second || got < time.Second {
		t.Fatalf("clipped engine-manager grace = %v, want about 2s", got)
	}
}

func setTeardownStart(at time.Time) {
	teardownClock.mu.Lock()
	defer teardownClock.mu.Unlock()
	teardownClock.start = at
}

// TestStopGraceForGivesEngineManagerRoom guards the one worker whose shutdown does
// real work: it stops the engine processes it launched, and cutting that short is
// what orphans them.
func TestStopGraceForGivesEngineManagerRoom(t *testing.T) {
	if got := stopGraceFor(engineManagerWorkerName); got != engineManagerStopGrace {
		t.Fatalf("engine-manager grace = %v, want %v", got, engineManagerStopGrace)
	}
	if got := stopGraceFor("scanner"); got != workerStopGrace {
		t.Fatalf("scanner grace = %v, want %v", got, workerStopGrace)
	}
	if engineManagerStopGrace <= workerStopGrace {
		t.Fatal("engine-manager must get more room than an ordinary worker")
	}
	// Otherwise the longest grace is clipped the instant teardown starts and can
	// never actually be granted.
	if engineManagerStopGrace >= teardownBudget {
		t.Fatalf("longest worker grace %v must stay under the teardown budget %v",
			engineManagerStopGrace, teardownBudget)
	}
}
