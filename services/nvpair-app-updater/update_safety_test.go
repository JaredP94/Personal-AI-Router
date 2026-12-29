// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInterruptedAbortCannotInstallPartialStage(t *testing.T) {
	f, u := newUpdateFixture(t)
	writeFixture(t, f.app, "Contents/MacOS/PAIR", "old executable", 0700)
	writeFixture(t, f.staged(), "Contents/Info.plist", f.record.ToVersion, 0600)
	writeFixture(t, f.staged(), "Contents/MacOS/PAIR", "executable", 0700)
	stop := errors.New("interrupted")
	cut := func(start func() error, at string, mutate func()) {
		t.Helper()
		defer func() {
			if got := recover(); got != stop {
				t.Fatalf("expected stop at %s, got %v", at, got)
			}
		}()
		u.checkpoint = func(p string) {
			if p == at {
				mutate()
				panic(stop)
			}
		}
		if err := start(); err != nil {
			t.Fatal(err)
		}
	}
	cut(u.run, "after save swapping", func() {})
	f.processes = func() []int { return []int{123} }
	cut(u.resume, "before remove staged", func() {
		if err := os.Remove(filepath.Join(f.staged(), "Contents/MacOS/PAIR")); err != nil {
			t.Fatal(err)
		}
	})
	assertFile(t, f.staged(), "Contents/Info.plist", f.record.ToVersion, 0600)
	assertAbsent(t, f.staged(), "Contents/MacOS/PAIR")
	f.processes = nil
	u.checkpoint = nil
	if err := u.resume(); err != nil {
		t.Fatal(err)
	}
	f.actions()
	f.expectEnding("aborted", "did-not-quit")
	assertFile(t, f.app, "version", f.record.FromVersion, 0600)
	assertFile(t, f.app, "Contents/MacOS/PAIR", "old executable", 0700)
	assertFile(t, f.data, "settings.json", "original", 0640)
}

func TestOpeningRequestsLaunchAndRetriesOnce(t *testing.T) {
	for _, mode := range []string{"exiting", "cli", "open-fails"} {
		t.Run(mode, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			f.openHook = func(n int) (bool, error) {
				if mode == "open-fails" {
					return false, errFakeSystem
				}
				// LaunchServices activates the exiting copy, but launches nothing.
				return mode != "exiting" || n != 1, nil
			}
			f.processes = func() []int {
				if f.installedVersion() == f.record.ToVersion && (mode == "cli" || mode == "exiting" && f.time.Before(time.Unix(1, 0))) {
					return []int{605} // Not the PID of the app started by Open.
				}
				return nil
			}
			if mode != "open-fails" {
				f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
			}
			f.run(u)
			switch mode {
			case "cli":
				f.expectEnding("confirmed", "")
				f.actions("swap", "open-new")
			case "exiting":
				f.expectEnding("confirmed", "")
				f.actions("swap", "open-new", "open-new")
			case "open-fails":
				f.expectEnding("undone", "not-confirmed")
				f.actions("swap", "open-new", "open-new", "swap", "open-old")
			}
			if len(f.openTimes) > 1 && f.openTimes[1].Sub(f.openTimes[0]) != 5*time.Second {
				t.Fatal("retry did not wait five seconds")
			}
			if mode == "open-fails" && f.time.Sub(f.openTimes[0]) != 2*time.Minute {
				t.Fatal("Open failure changed the confirmation deadline")
			}
		})
	}
}

func TestRecordLostDuringQueryPreventsAction(t *testing.T) {
	for _, step := range []string{"opening", "confirming", "undo-stopping"} {
		t.Run(step, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			var scans int
			if step == "confirming" {
				f.openHook = func(int) (bool, error) { return false, nil }
			}
			f.point = func(p string) {
				if p != "after RunningFrom" && p != "after BundleVersion" {
					return
				}
				r, err := loadRecord(f.stateDir())
				if err != nil || r.Step != step {
					return
				}
				if step == "opening" && p != "after BundleVersion" {
					return
				}
				if step != "opening" {
					if p != "after RunningFrom" {
						return
					}
					scans++
					if scans != 2 {
						return
					}
				}
				if err := os.Remove(filepath.Join(f.stateDir(), "record.json")); err != nil {
					t.Fatal(err)
				}
			}
			if err := u.run(); !errors.Is(err, errInvalidRecord) {
				t.Fatalf("lost record: %v", err)
			}
			if step == "opening" {
				f.actions("swap")
			} else {
				f.actions("swap", "open-new")
			}
		})
	}
}

func TestSignalRequiresFreshMembership(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.point = func(p string) {
		if p == "after RunningFrom" && f.load().Step == "undo-stopping" {
			// The PID from the first returned slice has exited, and must not
			// be signaled. This is different from testing that some scan ran.
			f.newRunning = false
		}
	}
	f.run(u)
	f.expectEnding("undone", "not-confirmed")
	f.actions("swap", "open-new", "swap", "open-old")
}

func TestOnlyOwnerCanUpdateOrRemoveEarlierFolders(t *testing.T) {
	for _, mode := range []string{"installed", "staged", "earlier"} {
		t.Run(mode, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			old := filepath.Join(f.dir, ".PAIR-update-"+previousID+".app")
			prior := filepath.Join(f.stateDir(), previousID)
			writeFixture(t, old, "version", "1.3.1", 0600)
			writeFixture(t, prior, "backup/keep", "prior", 0600)
			if mode == "earlier" {
				f.foreign = map[string]bool{old: true, prior: true}
				f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
			} else {
				f.foreign = map[string]bool{map[string]string{"installed": f.app, "staged": f.staged()}[mode]: true}
			}
			f.run(u)
			assertFile(t, old, "version", "1.3.1", 0600)
			assertFile(t, prior, "backup/keep", "prior", 0600)
			if mode == "earlier" {
				f.expectEnding("confirmed", "")
				return
			}
			if mode == "staged" {
				f.actions("open-old")
				f.expectEnding("aborted", "swap-failed")
			} else {
				f.actions()
				f.expectEnding("needs-attention", "unexpected-app")
			}
			assertFile(t, f.app, "version", f.record.FromVersion, 0600)
			assertFile(t, f.staged(), "version", f.record.ToVersion, 0600)
			assertAbsent(t, f.stateDir(), f.record.ID)
		})
	}
}

func TestRestoreWaitsForProcessesInBothBundles(t *testing.T) {
	f, u := newUpdateFixture(t)
	u.checkpoint = func(p string) {
		if p == "after save undo-restoring" {
			f.stagedPIDs = []int{901}
		}
		if p == "before restore" {
			t.Fatal("restore while staged app is still running")
		}
	}
	f.run(u)
	f.expectEnding("needs-attention", "restore-failed")
	f.actions("swap", "open-new", "terminate", "swap")
	if f.time.Sub(f.terminated) != 90*time.Second {
		t.Fatal("wrong wait for staged processes")
	}
	assertFile(t, f.data, "settings.json", "migrated", 0600)
}

func TestPostExchangeFlushFailureReplaysWithoutAnotherSwap(t *testing.T) {
	for _, step := range []string{"swapping", "undo-swapping"} {
		t.Run(step, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			f.swapSyncFailureAt = step
			if step == "swapping" {
				f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
			}
			if err := u.run(); !errors.Is(err, errSwapSync) {
				t.Fatalf("expected flush error, got %v", err)
			}
			if f.load().Step != step {
				t.Fatal("advanced before flush")
			}
			flushed := false
			u.checkpoint = func(p string) {
				if p == "after sync exchange" {
					flushed = true
				}
				if (p == "before save opening" || p == "before save undo-restoring") && !flushed {
					t.Fatal("advanced without re-flushing the completed exchange")
				}
			}
			if err := u.resume(); err != nil {
				t.Fatal(err)
			}
			if step == "swapping" {
				f.actions("swap", "open-new")
				f.expectEnding("confirmed", "")
			} else {
				f.actions("swap", "open-new", "terminate", "swap", "open-old")
				f.expectEnding("undone", "not-confirmed")
			}
		})
	}
}

func TestRequiredWorkerBoundsLeaveRoomForEveryStep(t *testing.T) {
	f, _ := newUpdateFixture(t)
	r := f.record
	tooMany := make([]string, 33)
	for i := range tooMany {
		tooMany[i] = "scanner"
	}
	for _, invalid := range [][]string{tooMany, {""}, {"proxy name"}, {"PROXY"}, {"proxy_name"}, {strings.Repeat("a", 65)}} {
		r.RequiredWorkers = invalid
		if err := saveRecord(f.stateDir(), r); err == nil {
			t.Errorf("accepted invalid workers: %q", invalid)
		}
	}
	r.RequiredWorkers = make([]string, 32)
	for i := range r.RequiredWorkers {
		r.RequiredWorkers[i] = strings.Repeat("a", 62) + "-1"
	}
	r.FromVersion = "1.4.0+" + strings.Repeat("a", maxVersionBytes-len("1.4.0+")-len(r.ToVersion))
	for _, step := range []string{"prepared", "waiting-for-exit", "backing-up", "swapping", "opening", "confirming", "confirmed", "undo-stopping", "undo-swapping", "undo-restoring", "undone", "aborted", "needs-attention"} {
		r.Step, r.Reason = step, "unexpected-app"
		if step == "swapping" {
			// Recorded from here on, so the later steps are sized with them.
			r.OldApp, r.NewApp = f.oldID, f.newID
		}
		if err := saveRecord(f.stateDir(), r); err != nil {
			t.Fatalf("cannot write %s: %v", step, err)
		}
	}
	r.Step, r.Reason = "prepared", ""
	r.OldApp, r.NewApp = AppIdentity{}, AppIdentity{}
	info, err := os.Stat(filepath.Join(f.stateDir(), "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	r.FromVersion += strings.Repeat("a", maxRecordSize-int(info.Size())+len("needs-attention")+len("unexpected-app")-len("prepared"))
	if err := saveRecord(f.stateDir(), r); err == nil {
		t.Fatal("accepted versions leaving no room for later steps")
	}
}
