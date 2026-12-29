// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func (f *fakeUpdateSystem) swaps() int {
	n := 0
	for _, a := range f.trace {
		if a == "swap" {
			n++
		}
	}
	return n
}

func (f *fakeUpdateSystem) opened(action string) bool { return slices.Contains(f.trace, action) }

func (f *fakeUpdateSystem) confirmNow() {
	b, err := json.Marshal(map[string]string{"id": f.record.ID, "version": f.record.ToVersion})
	if err != nil {
		f.t.Fatal(err)
	}
	writeFixture(f.t, f.stateDir(), "confirmed.json", string(b), 0o600)
}

func (f *fakeUpdateSystem) confirmed() ([]byte, bool) {
	b, err := os.ReadFile(filepath.Join(f.stateDir(), "confirmed.json"))
	return b, err == nil
}

func (f *fakeUpdateSystem) saveStep(step string) {
	r := f.record
	r.Step = step
	switch step {
	case "swapping", "opening", "confirming", "undo-stopping", "undo-swapping", "undo-restoring":
		r.OldApp, r.NewApp = f.oldID, f.newID
	}
	if step == "undo-stopping" || step == "undo-swapping" || step == "undo-restoring" {
		r.Reason = "not-confirmed"
	}
	if err := saveRecord(f.stateDir(), r); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeUpdateSystem) completeBackup() {
	if err := backupSettings(f.data, f.backup()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeUpdateSystem) exchangeFixture() error {
	temp := f.app + ".temp"
	return errors.Join(os.Rename(f.app, temp), os.Rename(f.staged(), f.app), os.Rename(temp, f.staged()))
}

// stall makes a version command use its whole budget and fail.
func (f *fakeUpdateSystem) stall(deadline time.Time) error {
	f.time = deadline
	return context.DeadlineExceeded
}

func TestSlowBackupAfterSlowExitReopensOldApp(t *testing.T) {
	f, u := newUpdateFixture(t)
	start := f.time
	f.processes = func() []int {
		if f.time.Sub(start) < 89*time.Second {
			return []int{123}
		}
		return nil
	}
	u.checkpoint = func(p string) {
		if p == "before backup" {
			f.time = f.time.Add(2 * time.Second)
		}
	}
	f.run(u)
	f.expectEnding("aborted", "swap-failed")
	f.actions("open-old")
	f.requireOldAppAndOriginalSettings()
}

func TestUnreadableVersionBeforeExchange(t *testing.T) {
	type outcome struct {
		step, reason string // Saved record.
		fails        bool
		reopens      bool
		swaps        int
	}
	for _, c := range []struct {
		name string
		// inPhase reports whether a version check belongs to the phase under test.
		inPhase func(f *fakeUpdateSystem, bundle string) bool
		setup   func(f *fakeUpdateSystem)
		resume  bool
		once    outcome
		never   outcome
	}{
		{
			name:    "prepare",
			inPhase: func(f *fakeUpdateSystem, _ string) bool { return f.load().Step == "waiting-for-exit" },
			once:    outcome{step: "confirmed", swaps: 1},
			never:   outcome{step: "waiting-for-exit", fails: true},
		},
		{
			name: "prepare-phase-only",
			inPhase: func(f *fakeUpdateSystem, _ string) bool {
				return f.load().Step == "waiting-for-exit" && f.time.Before(time.Unix(90, 0))
			},
			once:  outcome{step: "confirmed", swaps: 1},
			never: outcome{step: "aborted", reason: "swap-failed", reopens: true},
		},
		{
			name: "exchange",
			inPhase: func(f *fakeUpdateSystem, _ string) bool {
				return f.load().Step == "swapping" && f.time.Before(time.Unix(90, 0))
			},
			once:  outcome{step: "confirmed", swaps: 1},
			never: outcome{step: "aborted", reason: "swap-failed", reopens: true},
		},
		{
			name:    "abort",
			setup:   func(f *fakeUpdateSystem) { writeFixture(f.t, f.stateDir(), f.record.ID, "obstruct", 0o600) },
			inPhase: func(f *fakeUpdateSystem, _ string) bool { return f.load().Step == "backing-up" },
			once:    outcome{step: "aborted", reason: "backup-failed", reopens: true},
			never:   outcome{step: "backing-up", fails: true},
		},
		{
			name:    "resume-swapping",
			resume:  true,
			setup:   func(f *fakeUpdateSystem) { f.saveStep("swapping"); f.completeBackup() },
			inPhase: func(f *fakeUpdateSystem, _ string) bool { return f.load().Step == "swapping" },
			once:    outcome{step: "confirmed", swaps: 1},
			never:   outcome{step: "swapping", fails: true},
		},
		{
			name:    "final-reopen",
			setup:   func(f *fakeUpdateSystem) { writeFixture(f.t, f.stateDir(), f.record.ID, "obstruct", 0o600) },
			inPhase: func(f *fakeUpdateSystem, bundle string) bool { return f.load().Ended() && bundle == f.app },
			once:    outcome{step: "aborted", reason: "backup-failed", reopens: true},
			never:   outcome{step: "aborted", reason: "backup-failed", fails: true},
		},
	} {
		for _, mode := range []string{"once", "never"} {
			t.Run(c.name+"/"+mode, func(t *testing.T) {
				f, u := newUpdateFixture(t)
				f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
				if c.setup != nil {
					c.setup(f)
				}
				failed := false
				startTime := f.time
				f.versionHook = func(bundle string, deadline time.Time) error {
					if !c.inPhase(f, bundle) || mode == "once" && failed {
						return nil
					}
					failed = true
					return f.stall(deadline)
				}
				start := u.run
				if c.resume {
					start = u.resume
				}
				err := start()
				want := c.once
				if mode == "never" {
					want = c.never
				}
				if !failed {
					t.Fatal("no version check was made to fail")
				}
				if (err != nil) != want.fails {
					t.Fatalf("error %v, want failure %t", err, want.fails)
				}
				if c.name == "final-reopen" && mode == "never" {
					if !strings.Contains(err.Error(), "could not verify") {
						t.Fatalf("error %v, want could not verify error", err)
					}
					if f.time.Sub(startTime) < exitTimeout {
						t.Fatalf("reopen waited %s, want at least %s", f.time.Sub(startTime), exitTimeout)
					}
					if f.opened("open-old") || f.opened("open-new") {
						t.Fatalf("launched app during unreadable reopen: %v", f.trace)
					}
				}
				f.expectEnding(want.step, want.reason)
				if f.opened("open-old") != want.reopens {
					t.Fatalf("reopened old app: %v", f.trace)
				}
				if f.swaps() != want.swaps {
					t.Fatalf("exchanged %d times, want %d", f.swaps(), want.swaps)
				}
			})
		}
	}
}

func TestUnreadableVersionAfterExchangeChangesNothing(t *testing.T) {
	for _, step := range []string{"opening", "confirming", "undo-stopping", "undo-swapping", "undo-restoring"} {
		t.Run(step, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			f.completeBackup()
			if step != "undo-restoring" {
				if err := f.exchangeFixture(); err != nil {
					t.Fatal(err)
				}
			}
			f.saveStep(step)
			if step == "confirming" {
				f.confirmNow()
			}
			f.newRunning = step == "undo-stopping"
			f.versionHook = func(_ string, deadline time.Time) error { return f.stall(deadline) }
			u.checkpoint = func(p string) {
				if p == "before restore" {
					t.Fatal("restored without reading the version")
				}
			}
			if err := u.resume(); err == nil {
				t.Fatal("unreadable version was not reported")
			}
			if f.load().Step != step {
				t.Fatalf("changed the record to %s", f.load().Step)
			}
			f.actions()
		})
	}
}

func TestConfirmationJustBeforeCutoffIsAccepted(t *testing.T) {
	f, u := newUpdateFixture(t)
	start := f.time
	written := false
	f.point = func(p string) {
		if p == "before Sleep" && !written && f.time.Sub(start) == 2*time.Minute-pollInterval {
			written = true
			f.confirmNow()
		}
	}
	f.run(u)
	if !written {
		t.Fatal("never reached the last poll")
	}
	f.expectEnding("confirmed", "")
}

func TestConfirmationDuringBlockedSecondOpen(t *testing.T) {
	f, u := newUpdateFixture(t)
	start := f.time
	f.openHook = func(n int) (bool, error) {
		if n == 2 {
			f.time = start.Add(2*time.Minute - 100*time.Millisecond)
			f.confirmNow()
		}
		return n == 2, nil
	}
	f.run(u)
	f.expectEnding("confirmed", "")
	f.actions("swap", "open-new", "open-new")
}

func TestSecondOpenCountsFromFirstOpensReturn(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.openHook = func(n int) (bool, error) {
		if n == 1 {
			f.time = f.time.Add(20 * time.Second)
			return false, nil
		}
		f.confirmNow()
		return true, nil
	}
	f.run(u)
	f.expectEnding("confirmed", "")
	if got := f.openTimes[1].Sub(f.openTimes[0]); got != 25*time.Second {
		t.Fatalf("second Open %s after the first started, want 25s", got)
	}
}

func TestVersionTimeoutDuringSecondOpenAndConfirmation(t *testing.T) {
	for _, confirms := range []bool{true, false} {
		t.Run(map[bool]string{true: "confirms", false: "silent"}[confirms], func(t *testing.T) {
			f, u := newUpdateFixture(t)
			start := f.time
			f.openHook = func(int) (bool, error) { return false, nil }
			var secondOpen, confirmation bool
			f.versionHook = func(_ string, deadline time.Time) error {
				if f.load().Step != "confirming" {
					return nil
				}
				if !secondOpen {
					secondOpen = true
					return f.stall(deadline)
				}
				if _, ok := f.confirmed(); ok && !confirmation {
					confirmation = true
					return f.stall(deadline)
				}
				return nil
			}
			f.point = func(p string) {
				if p == "before Sleep" && confirms && f.time.Sub(start) == 60*time.Second {
					f.confirmNow()
				}
			}
			f.run(u)
			if !secondOpen {
				t.Fatal("no version check before the second Open")
			}
			if confirms {
				f.expectEnding("confirmed", "")
				f.actions("swap", "open-new")
				if !confirmation {
					t.Fatal("confirmation check did not time out")
				}
			} else {
				f.expectEnding("undone", "not-confirmed")
				f.actions("swap", "open-new", "swap", "open-old")
			}
		})
	}
}

func TestConfirmationAfterFinalLookIsUndone(t *testing.T) {
	f, u := newUpdateFixture(t)
	u.checkpoint = func(p string) {
		if p == "before save undo-stopping" {
			f.confirmNow()
		}
	}
	f.run(u)
	f.expectEnding("undone", "not-confirmed")
}

func TestOwnerChangeDuringExitWaitDeletesNothing(t *testing.T) {
	for _, which := range []string{"installed", "staged"} {
		t.Run(which, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			start := f.time
			f.processes = func() []int {
				if f.time.Sub(start) >= 40*time.Second {
					path := f.app
					if which == "staged" {
						path = f.staged()
					}
					f.foreign = map[string]bool{path: true}
				}
				return []int{123}
			}
			f.run(u)
			if which == "staged" {
				f.expectEnding("aborted", "did-not-quit")
			} else {
				f.expectEnding("needs-attention", "unexpected-app")
			}
			f.actions()
			assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
		})
	}
}

func TestOwnershipErrorIsNotUnexpectedApp(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.ownsHook = func(string) (bool, bool, error) {
		return true, false, errFakeSystem
	}
	if err := u.run(); !errors.Is(err, errCheckFailed) {
		t.Fatalf("error %v, want %v", err, errCheckFailed)
	}
	f.expectEnding("prepared", "")
	f.actions()
	assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
}

func resumeFingerprint(f *fakeUpdateSystem) string {
	f.t.Helper()
	exists := func(path string) bool {
		_, err := os.Lstat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			f.t.Fatal(err)
		}
		return err == nil
	}
	fileState := func(path string) string {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return "missing"
		}
		if err != nil {
			f.t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			f.t.Fatal(err)
		}
		return fmt.Sprintf("%o:%x", info.Mode().Perm(), b)
	}
	// Identities differ from one fixture to the next; keep only whether they are
	// the fixture's own.
	r := f.load()
	ownFolders := r.OldApp == f.oldID && r.NewApp == f.newID
	r.OldApp, r.NewApp = AppIdentity{}, AppIdentity{}
	return fmt.Sprintf("%t/%v/%s/%s/%t/%t/%t/%t/%t/%s/%s/%s",
		ownFolders,
		r,
		f.installedVersion(),
		fileState(filepath.Join(f.staged(), "version")),
		f.newRunning,
		!f.terminated.IsZero(),
		!f.killed.IsZero(),
		exists(f.staged()),
		exists(filepath.Join(f.backup(), "complete")),
		fileState(filepath.Join(f.stateDir(), "confirmed.json")),
		fileState(filepath.Join(f.data, "settings.json")),
		fileState(filepath.Join(f.backup(), "settings.json")),
	)
}

// readOnlyStops lists fake calls that change no disk or process state.
// On macOS we skip cuts around these calls so APFS persistence coverage stays
// fast; any new changing action is included automatically. Linux keeps all.
var readOnlyStops = []string{"Now", "Sleep", "RunningFrom", "OwnsDir", "BundleVersion"}

func skipOnDarwin(point string) bool {
	if runtime.GOOS == "linux" {
		return false
	}
	for _, name := range readOnlyStops {
		if point == "before "+name || point == "after "+name {
			return true
		}
	}
	return false
}

func TestSignalNewChecksVersionOncePerPass(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.completeBackup()
	if err := f.exchangeFixture(); err != nil {
		t.Fatal(err)
	}
	f.saveStep("undo-stopping")
	pids := make([]int, 20)
	for i := range pids {
		pids[i] = 1000 + i
	}
	termSignaled := map[int]bool{}
	killSignaled := map[int]bool{}
	f.processes = func() []int {
		if !f.killed.IsZero() && len(killSignaled) == len(pids) {
			return nil
		}
		return pids
	}
	f.signalHook = func(kind string, pid int) {
		if kind == "terminate" {
			termSignaled[pid] = true
		} else if kind == "kill" {
			killSignaled[pid] = true
		}
	}
	versionChecks := 0
	f.versionHook = func(bundle string, _ time.Time) error {
		if f.load().Step == "undo-stopping" {
			versionChecks++
			f.time = f.time.Add(3 * time.Second)
		}
		return nil
	}
	if err := u.resume(); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	f.expectEnding("undone", "not-confirmed")
	if len(termSignaled) != len(pids) || len(killSignaled) != len(pids) {
		t.Fatalf("signaled %d terminate and %d kill, want %d each", len(termSignaled), len(killSignaled), len(pids))
	}
	if versionChecks != 2 {
		t.Fatalf("undo-stopping performed %d version checks, want 2 (one per signal pass)", versionChecks)
	}
}

// Nothing slow may run between the last "is PAIR running" scan and the exchange.
func TestNoVersionCommandBetweenLastScanAndExchange(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
	slow := false
	f.point = func(p string) {
		switch {
		case p == "after RunningFrom":
			slow = false
		case p == "before BundleVersion":
			slow = true
		case p == "before Swap" && slow:
			t.Error("ran a version command between the last process scan and the exchange")
		}
	}
	f.run(u)
	f.expectEnding("confirmed", "")
}

func TestStagedOwnerChangeDuringSwappingWaitAborts(t *testing.T) {
	for _, problem := range []string{"foreign", "unreadable"} {
		t.Run(problem, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			start := time.Time{}
			changed := false
			f.processes = func() []int {
				if f.load().Step != "swapping" {
					return nil
				}
				if start.IsZero() {
					start = f.time
				}
				changed = true
				if f.time.Sub(start) < 10*time.Second {
					return []int{123}
				}
				return nil
			}
			f.ownsHook = func(dir string) (bool, bool, error) {
				if !changed || dir != f.staged() {
					return false, false, nil
				}
				if problem == "unreadable" {
					return true, false, errFakeSystem
				}
				return true, false, nil
			}
			f.run(u)
			f.expectEnding("aborted", "swap-failed")
			f.actions("open-old")
			assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
		})
	}
}

// The check before a signal pass has its own time budget, apart from the 10 s wait after it.
func TestTimedOutVersionTryInKillPassIsRetried(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.completeBackup()
	if err := f.exchangeFixture(); err != nil {
		t.Fatal(err)
	}
	f.saveStep("undo-stopping")
	f.newRunning, f.hung = true, true
	stalled := false
	f.versionHook = func(_ string, deadline time.Time) error {
		if !stalled && !f.terminated.IsZero() && f.load().Step == "undo-stopping" {
			stalled = true
			return f.stall(deadline)
		}
		return nil
	}
	if err := u.resume(); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if !stalled || f.killed.IsZero() {
		t.Fatalf("stalled=%t, killed=%t; want both", stalled, !f.killed.IsZero())
	}
	f.expectEnding("undone", "not-confirmed")
}

func TestStagedAppProblemBeforeExchangeReopensOldApp(t *testing.T) {
	for _, scenario := range []string{"fresh", "exit-wait", "resume-backing-up", "resume-swapping"} {
		for _, problem := range []string{"missing", "no-plist", "foreign"} {
			t.Run(scenario+"/"+problem, func(t *testing.T) {
				f, u := newUpdateFixture(t)
				applied := false
				apply := func() {
					if applied {
						return
					}
					applied = true
					switch problem {
					case "missing":
						if err := os.RemoveAll(f.staged()); err != nil {
							t.Fatal(err)
						}
					case "no-plist":
						if err := os.Remove(filepath.Join(f.staged(), "version")); err != nil {
							t.Fatal(err)
						}
					case "foreign":
						f.foreign = map[string]bool{f.staged(): true}
					}
				}
				start := f.time
				wantReason := "swap-failed"
				wantElapsed := time.Duration(0)
				switch scenario {
				case "fresh":
					apply()
				case "exit-wait":
					wantElapsed = 50 * time.Second
					f.processes = func() []int {
						if f.time.Sub(start) >= 40*time.Second {
							apply()
						}
						if f.time.Sub(start) < 50*time.Second {
							return []int{123}
						}
						return nil
					}
				case "resume-backing-up":
					f.saveStep("backing-up")
					wantReason = "interrupted"
					apply()
				case "resume-swapping":
					f.saveStep("swapping")
					f.completeBackup()
					apply()
				}
				var err error
				if strings.HasPrefix(scenario, "resume-") {
					err = u.resume()
				} else {
					err = u.run()
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				f.expectEnding("aborted", wantReason)
				f.actions("open-old")
				if got := f.time.Sub(start); got != wantElapsed {
					t.Fatalf("elapsed %s, want %s (should not retry missing/incomplete/foreign staged app)", got, wantElapsed)
				}
				if problem == "foreign" {
					assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
				}
				if problem == "no-plist" {
					if _, err := os.Lstat(f.staged()); err != nil {
						t.Fatalf("incomplete staged app should not be deleted: %v", err)
					}
				}
			})
		}
		t.Run(scenario+"/installed-foreign", func(t *testing.T) {
			f, u := newUpdateFixture(t)
			start := f.time
			switch scenario {
			case "fresh":
				f.foreign = map[string]bool{f.app: true}
			case "exit-wait":
				f.processes = func() []int {
					if f.time.Sub(start) >= 40*time.Second {
						f.foreign = map[string]bool{f.app: true}
					}
					if f.time.Sub(start) < 50*time.Second {
						return []int{123}
					}
					return nil
				}
			case "resume-backing-up":
				f.saveStep("backing-up")
				f.foreign = map[string]bool{f.app: true}
			case "resume-swapping":
				f.saveStep("swapping")
				f.completeBackup()
				f.foreign = map[string]bool{f.app: true}
			}
			var err error
			if strings.HasPrefix(scenario, "resume-") {
				err = u.resume()
			} else {
				err = u.run()
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			f.expectEnding("needs-attention", "unexpected-app")
			f.actions()
		})
	}
}

func TestRestoreStopsHaveDistinctFingerprints(t *testing.T) {
	f, _ := newUpdateFixture(t)
	f.completeBackup()
	f.saveStep("undo-restoring")
	writeFixture(t, f.data, "settings.json", "migrated", 0o600)
	before := resumeFingerprint(f)
	writeFixture(t, f.data, "settings.json", "original", 0o640)
	after := resumeFingerprint(f)
	if before == after {
		t.Fatalf("stops before and after restore produced identical fingerprint: %s", before)
	}
}
