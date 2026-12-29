// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const previousID = "1111111111111111"

var errFakeSystem = errors.New("fake failure")

var _ system = (*fakeUpdateSystem)(nil)

type fakeUpdateSystem struct {
	t                 *testing.T
	data, dir, app    string
	record            Record
	oldID, newID      AppIdentity // of the two folders the fixture creates
	identityHook      func(dir string) error
	time              time.Time
	pollJump          time.Duration
	trace             []string
	point             func(string)
	processes         func() []int
	stagedPIDs        []int
	foreign           map[string]bool
	ownsHook          func(dir string) (bool, bool, error)
	openTimes         []time.Time
	openHook          func(n int) (launch bool, err error)
	versionHook       func(bundle string, deadline time.Time) error
	signalHook        func(kind string, pid int)
	swapSyncFailureAt string
	newRunning        bool
	hung              bool
	survivesKill      bool
	swapFails         bool
	confirmation      string
	confirmVersion    string
	corruptBackup     bool
	terminated        time.Time
	killed            time.Time
}

func newUpdateFixture(t *testing.T) (*fakeUpdateSystem, *updater) {
	t.Helper()
	root := t.TempDir()
	f := &fakeUpdateSystem{t: t, data: filepath.Join(root, "data"), dir: filepath.Join(root, "apps"), time: time.Unix(0, 0)}
	f.app = filepath.Join(f.dir, "PAIR.app")
	f.record = Record{
		Schema: 1, ID: "0123456789abcdef", Step: "prepared", FromVersion: "1.4.0", ToVersion: "1.4.1",
		InstalledApp: installedAppPath, StagedApp: "/Applications/.PAIR-update-0123456789abcdef.app",
		RequiredWorkers: []string{"scanner", "proxy", "node-info", "settings"},
	}
	writeFixture(t, f.app, "version", f.record.FromVersion, 0o600)
	writeFixture(t, f.staged(), "version", f.record.ToVersion, 0o600)
	writeFixture(t, f.data, "settings.json", "original", 0o640)
	f.oldID, f.newID = f.identity(f.app), f.identity(f.staged())
	if err := os.Mkdir(f.stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveRecord(f.stateDir(), f.record); err != nil {
		t.Fatal(err)
	}
	return f, f.updater(nil)
}

func (f *fakeUpdateSystem) updater(point func(string)) *updater {
	return &updater{sys: f, dataDir: f.data, applicationsDir: f.dir, checkpoint: point}
}

func (f *fakeUpdateSystem) stateDir() string { return filepath.Join(f.data, "app-update") }
func (f *fakeUpdateSystem) backup() string   { return filepath.Join(f.stateDir(), f.record.ID, "backup") }
func (f *fakeUpdateSystem) staged() string {
	return filepath.Join(f.dir, filepath.Base(f.record.StagedApp))
}

func (f *fakeUpdateSystem) mark(point string) {
	if f.point != nil {
		f.point(point)
	}
}

func (f *fakeUpdateSystem) RunningFrom(app string) ([]int, error) {
	f.mark("before RunningFrom")
	defer f.mark("after RunningFrom")
	f.trace = append(f.trace, "running")
	if app == f.staged() {
		return f.stagedPIDs, nil
	}
	if app != f.app {
		f.t.Fatalf("wrong bundle in process query: %s", app)
	}
	if f.processes != nil {
		if p := f.processes(); len(p) != 0 {
			return p, nil
		}
	}
	if f.newRunning {
		return []int{207}, nil
	}
	return nil, nil
}

func (f *fakeUpdateSystem) Swap(a, b string) error {
	f.mark("before Swap")
	defer f.mark("after Swap")
	if a != f.app || b != f.staged() {
		f.t.Fatal("exchanged unexpected app paths")
	}
	if f.newRunning || f.processes != nil && len(f.processes()) != 0 {
		f.t.Fatal("exchanged a running app")
	}
	switch step := f.load().Step; step {
	case "swapping", "undo-swapping":
	default:
		f.t.Fatalf("exchanged without recording the step: %s", step)
	}
	f.trace = append(f.trace, "swap")
	if f.swapFails {
		return errFakeSystem
	}
	if f.load().Step == "swapping" {
		if _, err := os.Stat(filepath.Join(f.backup(), "complete")); err != nil {
			f.t.Fatalf("exchanged before completing backup: %v", err)
		}
	}
	// Model one indivisible action; neither hook can see these test-only renames.
	for _, rename := range [][2]string{{a, a + ".temp"}, {b, a}, {a + ".temp", b}} {
		if err := os.Rename(rename[0], rename[1]); err != nil {
			f.t.Fatal(err)
		}
	}
	if f.swapSyncFailureAt == f.load().Step {
		return errSwapSync
	}
	return nil
}

func (f *fakeUpdateSystem) OwnsDir(dir string) (bool, error) {
	f.mark("before OwnsDir")
	defer f.mark("after OwnsDir")
	if f.ownsHook != nil {
		if handled, owned, err := f.ownsHook(dir); handled {
			return owned, err
		}
	}
	return !f.foreign[dir] && requireRealDir(dir) == nil, nil
}

// Identity uses the real inode, which follows a folder through the fake's
// renames. The creation time is fixed: Linux Lstat does not report it.
func (f *fakeUpdateSystem) Identity(dir string) (AppIdentity, error) {
	f.mark("before Identity")
	defer f.mark("after Identity")
	if f.identityHook != nil {
		if err := f.identityHook(dir); err != nil {
			return AppIdentity{}, err
		}
	}
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return AppIdentity{}, nil
		}
		return AppIdentity{}, err
	}
	return AppIdentity{Inode: strconv.FormatUint(uint64(st.Ino), 10), Created: "1"}, nil
}

func (f *fakeUpdateSystem) identity(dir string) AppIdentity {
	f.t.Helper()
	id, err := f.Identity(dir)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fakeUpdateSystem) BundleVersion(bundle string, deadline time.Time) (string, error) {
	budget := deadline.Sub(f.time)
	if budget <= 0 {
		f.t.Fatalf("version command given an expired deadline: %s", budget)
	}
	if budget > 10*time.Second {
		f.t.Fatalf("invalid version command budget: %s", budget)
	}
	f.mark("before BundleVersion")
	defer f.mark("after BundleVersion")
	if f.versionHook != nil {
		if err := f.versionHook(bundle, deadline); err != nil {
			return "", err
		}
	}
	b, err := os.ReadFile(filepath.Join(bundle, "version"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(b), err
}

func (f *fakeUpdateSystem) installedVersion() string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.app, "version"))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *fakeUpdateSystem) Open(bundle string, deadline time.Time) error {
	budget := deadline.Sub(f.time)
	if budget <= 0 {
		f.t.Fatalf("open given an expired deadline: %s", budget)
	}
	if budget > 30*time.Second {
		f.t.Fatalf("invalid open command budget: %s", budget)
	}
	f.mark("before Open")
	defer f.mark("after Open")
	if bundle != f.app {
		f.t.Fatal("opened wrong bundle")
	}
	r := f.load()
	if f.installedVersion() == f.record.FromVersion {
		if f.newRunning || f.processes != nil && len(f.processes()) != 0 {
			f.t.Fatal("reopened while old app still running")
		}
		if !r.Ended() {
			f.t.Fatalf("old app opened before recording ending: %s", r.Step)
		}
		release, held, err := acquireLock(f.stateDir())
		if err != nil || held {
			f.t.Fatalf("final reopen still holds lock: held=%t, %v", held, err)
		}
		release()
		f.trace = append(f.trace, "open-old")
		return nil
	}
	if r.Step != "opening" && r.Step != "confirming" {
		f.t.Fatalf("new app opened at step %s", r.Step)
	}
	f.trace = append(f.trace, "open-new")
	f.openTimes = append(f.openTimes, f.time)
	if f.openHook != nil {
		if launch, err := f.openHook(len(f.openTimes)); err != nil || !launch {
			return err
		}
	}
	f.newRunning = true
	writeFixture(f.t, f.data, "settings.json", "migrated", 0o600)
	if f.corruptBackup {
		if err := os.Remove(filepath.Join(f.backup(), "complete")); err != nil {
			f.t.Fatal(err)
		}
	}
	if f.confirmation != "" {
		b, err := json.Marshal(map[string]string{"id": f.confirmation, "version": f.confirmVersion})
		if err != nil {
			f.t.Fatal(err)
		}
		writeFixture(f.t, f.stateDir(), "confirmed.json", string(b), 0o600)
	}
	return nil
}

func (f *fakeUpdateSystem) Terminate(pid int) error {
	f.mark("before Terminate")
	defer f.mark("after Terminate")
	f.checkSignal(pid)
	if f.signalHook != nil {
		f.signalHook("terminate", pid)
	}
	f.trace = append(f.trace, "terminate")
	f.terminated = f.time
	if !f.hung {
		f.newRunning = false
	}
	return nil
}

func (f *fakeUpdateSystem) Kill(pid int) error {
	f.mark("before Kill")
	defer f.mark("after Kill")
	f.checkSignal(pid)
	if f.signalHook != nil {
		f.signalHook("kill", pid)
	}
	f.trace = append(f.trace, "kill")
	f.killed = f.time
	f.newRunning = f.survivesKill
	return nil
}

func (f *fakeUpdateSystem) checkSignal(pid int) {
	f.t.Helper()
	if f.load().Step != "undo-stopping" || f.installedVersion() != f.record.ToVersion ||
		f.trace[len(f.trace)-1] != "running" {
		f.t.Fatal("signaled without recording undo, rechecking a new app process, or verifying the installed version")
	}
	if f.signalHook == nil && (!f.newRunning || pid != 207) {
		f.t.Fatal("signaled without recording undo, rechecking a new app process, or verifying the installed version")
	}
}

func (f *fakeUpdateSystem) Now() time.Time {
	f.mark("before Now")
	defer f.mark("after Now")
	return f.time
}

func (f *fakeUpdateSystem) Sleep(d time.Duration) {
	f.mark("before Sleep")
	defer f.mark("after Sleep")
	if d <= 0 || d > 200*time.Millisecond {
		f.t.Fatalf("invalid poll interval: %v", d)
	}
	f.time = f.time.Add(max(d, f.pollJump))
}

func (f *fakeUpdateSystem) load() Record {
	f.t.Helper()
	r, err := loadRecord(f.stateDir())
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fakeUpdateSystem) expectEnding(step, reason string) {
	f.t.Helper()
	if r := f.load(); r.Step != step || r.Reason != reason {
		f.t.Fatalf("ended %s / %s, want %s / %s", r.Step, r.Reason, step, reason)
	}
}

func (f *fakeUpdateSystem) requireOldAppAndOriginalSettings() {
	f.t.Helper()
	if f.installedVersion() != f.record.FromVersion {
		f.t.Fatal("old app is not installed")
	}
	assertFile(f.t, f.data, "settings.json", "original", 0o640)
	assertAbsent(f.t, f.dir, filepath.Base(f.staged()))
}

func (f *fakeUpdateSystem) run(u *updater) {
	f.t.Helper()
	if err := u.run(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeUpdateSystem) actions(want ...string) {
	f.t.Helper()
	var got []string
	for _, event := range f.trace {
		if event != "running" {
			got = append(got, event)
		}
	}
	if !slices.Equal(got, want) {
		f.t.Fatalf("actions %q, want %q", strings.Join(got, ", "), strings.Join(want, ", "))
	}
}

func TestUpdateConfirms(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
	u.checkpoint = func(point string) {
		if point == "before backup" && (len(f.trace) == 0 || f.trace[0] != "running") {
			t.Fatal("backed up before waiting for the old app")
		}
	}
	f.run(u)
	f.actions("swap", "open-new")
	f.expectEnding("confirmed", "")
	assertFile(t, f.staged(), "version", f.record.FromVersion, 0o600)
	assertFile(t, f.backup(), "settings.json", "original", 0o600)
}

func TestAppThatWillNotQuitIsNotReplaced(t *testing.T) {
	for _, scenario := range []string{"leaves", "stays", "next-update"} {
		t.Run(scenario, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			start := f.time
			f.processes = func() []int {
				elapsed := f.time.Sub(start)
				if elapsed == 100*time.Second && scenario == "next-update" && f.load().ID == f.record.ID {
					r := f.record
					r.ID, r.StagedApp = previousID, "/Applications/.PAIR-update-"+previousID+".app"
					if err := saveRecord(f.stateDir(), r); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "stays" || elapsed < 110*time.Second {
					return []int{123}
				}
				return nil
			}
			f.run(u)
			if scenario == "next-update" {
				f.actions()
				if f.load().ID != previousID {
					t.Fatal("overwrote a later record")
				}
				if f.time.Sub(start) > 100*time.Second+pollInterval {
					t.Fatal("did not return promptly when ID changed")
				}
			} else {
				f.expectEnding("aborted", "did-not-quit")
				if scenario == "leaves" {
					f.actions("open-old")
				} else {
					f.actions()
					if f.time.Sub(start) != 690*time.Second {
						t.Fatalf("wrong final wait: %v", f.time.Sub(start))
					}
				}
			}
			f.requireOldAppAndOriginalSettings()
		})
	}
}

func TestProcessAppearingAfterBackupBlocksSwap(t *testing.T) {
	for _, leave := range []bool{true, false} {
		t.Run(fmt.Sprint(leave), func(t *testing.T) {
			f, u := newUpdateFixture(t)
			f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
			start := f.time
			var backedUp bool
			u.checkpoint = func(point string) { backedUp = backedUp || point == "after backup" }
			f.processes = func() []int {
				elapsed := f.time.Sub(start)
				if elapsed < 80*time.Second || backedUp && !leave || backedUp && elapsed < 85*time.Second {
					return []int{123}
				}
				return nil
			}
			f.run(u)
			if leave {
				f.actions("swap", "open-new")
				f.expectEnding("confirmed", "")
				if f.time.Sub(start) != 85*time.Second {
					t.Fatal("did not wait for the process that appeared after backup")
				}
			} else {
				f.actions()
				f.expectEnding("aborted", "did-not-quit")
				if f.time.Sub(start) != 690*time.Second {
					t.Fatal("started a new 90-second deadline after backup")
				}
			}
		})
	}
}

func TestBackupFailureReopensOldApp(t *testing.T) {
	f, u := newUpdateFixture(t)
	writeFixture(t, f.stateDir(), f.record.ID, "obstruct backup directory", 0o600)
	f.run(u)
	f.actions("open-old")
	f.expectEnding("aborted", "backup-failed")
	f.requireOldAppAndOriginalSettings()
}

func TestSwapFailureReopensOldApp(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.swapFails = true
	f.run(u)
	f.actions("swap", "open-old")
	f.expectEnding("aborted", "swap-failed")
	f.requireOldAppAndOriginalSettings()
}

func TestUnconfirmedAppIsUndone(t *testing.T) {
	f, u := newUpdateFixture(t)
	start := f.time
	u.checkpoint = func(point string) {
		if point == "before restore" {
			f.actions("swap", "open-new", "terminate", "swap")
			if f.load().Step != "undo-restoring" || f.installedVersion() != f.record.FromVersion {
				t.Fatal("restored settings before recording the step or exchanging apps back")
			}
		}
	}
	f.run(u)
	f.actions("swap", "open-new", "terminate", "swap", "open-old")
	f.expectEnding("undone", "not-confirmed")
	f.requireOldAppAndOriginalSettings()
	if f.terminated.Sub(start) != 2*time.Minute {
		t.Fatalf("wrong confirmation timeout: %v", f.terminated.Sub(start))
	}
}

func TestWrongConfirmationIsIgnored(t *testing.T) {
	for _, wrong := range []string{"id", "version"} {
		t.Run(wrong, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
			if wrong == "id" {
				f.confirmation = previousID
			} else {
				f.confirmVersion = f.record.FromVersion
			}
			f.run(u)
			f.expectEnding("undone", "not-confirmed")
			f.requireOldAppAndOriginalSettings()
		})
	}
}

func TestHungNewAppIsKilledOnlyDuringUndo(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.hung = true
	f.run(u)
	f.actions("swap", "open-new", "terminate", "kill", "swap", "open-old")
	f.expectEnding("undone", "not-confirmed")
	if f.killed.Sub(f.terminated) != 60*time.Second {
		t.Fatalf("wrong delay before killing: %v", f.killed.Sub(f.terminated))
	}
}

func TestRestoreFailureIsReported(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.corruptBackup = true
	f.run(u)
	f.actions("swap", "open-new", "terminate", "swap", "open-old")
	f.expectEnding("needs-attention", "restore-failed")
	assertFile(t, f.backup(), "settings.json", "original", 0o600)
	assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
}

func TestCleanupHappensOnlyOnSuccess(t *testing.T) {
	for _, ending := range []string{"aborted", "confirmed", "undone"} {
		t.Run(ending, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			oldApp := ".PAIR-update-" + previousID + ".app"
			oldBackup := previousID + "/backup/keep"
			writeFixture(t, f.dir, oldApp+"/version", "older", 0o600)
			writeFixture(t, f.stateDir(), oldBackup, "keep until success", 0o600)
			writeFixture(t, f.dir, ".PAIR-update-notes.txt", "keep", 0o600)
			writeFixture(t, f.dir, ".PAIR-update-111111111111111A.app/version", "lookalike", 0o600)
			writeFixture(t, f.stateDir(), "111111111111111A/keep", "lookalike", 0o600)
			outside := t.TempDir()
			writeFixture(t, outside, "keep", "outside", 0o600)
			appLink := ".PAIR-update-2222222222222222.app"
			linkFixture(t, outside, filepath.Join(f.dir, appLink))
			linkFixture(t, outside, filepath.Join(f.stateDir(), "2222222222222222"))
			switch ending {
			case "aborted":
				f.swapFails = true
			case "confirmed":
				f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
			}
			f.run(u)
			if f.load().Step != ending {
				t.Fatalf("wanted %s", ending)
			}
			if ending == "confirmed" {
				assertAbsent(t, f.dir, oldApp)
				assertAbsent(t, f.stateDir(), previousID)
				assertFile(t, f.staged(), "version", f.record.FromVersion, 0o600)
			} else {
				assertFile(t, f.dir, oldApp+"/version", "older", 0o600)
				assertFile(t, f.stateDir(), oldBackup, "keep until success", 0o600)
			}
			assertFile(t, f.backup(), "settings.json", "original", 0o600)
			assertFile(t, f.dir, ".PAIR-update-notes.txt", "keep", 0o600)
			assertFile(t, f.dir, ".PAIR-update-111111111111111A.app/version", "lookalike", 0o600)
			assertFile(t, f.stateDir(), "111111111111111A/keep", "lookalike", 0o600)
			for _, name := range []string{filepath.Join(f.dir, appLink), filepath.Join(f.stateDir(), "2222222222222222")} {
				if dest, err := os.Readlink(name); err != nil || dest != outside {
					t.Fatalf("changed a reserved-looking symlink: %s, %v", dest, err)
				}
			}
			assertFile(t, outside, "keep", "outside", 0o600)
		})
	}
}

func TestEarlierUpdatePrunedOnlyAfterConfirmedSave(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failSave bool
	}{
		{name: "saved"},
		{name: "save-fails", failSave: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.failSave && os.Geteuid() == 0 {
				t.Skip("requires a non-root user to make the record directory unwritable")
			}
			f, u := newUpdateFixture(t)
			f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
			oldApp := ".PAIR-update-" + previousID + ".app"
			oldSettings := previousID + "/backup/settings.json"
			writeFixture(t, f.dir, oldApp+"/version", "1.3.1", 0o600)
			writeFixture(t, f.stateDir(), oldSettings, "earlier settings", 0o600)
			assertRetained := func() {
				t.Helper()
				assertFile(t, f.dir, oldApp+"/version", "1.3.1", 0o600)
				assertFile(t, f.stateDir(), oldSettings, "earlier settings", 0o600)
			}
			sawSave := false
			u.checkpoint = func(point string) {
				switch point {
				case "before save confirmed":
					if tc.failSave {
						// Keep record.json readable for requireCurrent, but prevent
						// the durable write from creating its temporary file.
						if err := os.Chmod(f.stateDir(), 0o500); err != nil {
							t.Fatal(err)
						}
					}
				case "after save confirmed":
					sawSave = true
					if !tc.failSave {
						f.expectEnding("confirmed", "")
						assertRetained()
					}
				}
			}
			if tc.failSave {
				defer func() {
					if err := os.Chmod(f.stateDir(), 0o700); err != nil {
						t.Error(err)
					}
				}()
			}
			err := u.run()
			if !sawSave {
				t.Fatalf("did not reach the confirmation save: %v", err)
			}
			if tc.failSave {
				if err == nil || err.Error() != "could not write app update record" {
					t.Fatalf("expected confirmation save error, got %v", err)
				}
				if got := f.load(); got.Step != "confirming" || got.Reason != "" {
					t.Fatalf("failed save changed the record to %s/%s", got.Step, got.Reason)
				}
				assertRetained()
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertAbsent(t, f.dir, oldApp)
			assertAbsent(t, f.stateDir(), previousID)
		})
	}
}

func TestConfirmedCleanupDoesNotDeleteNextStagedApp(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
	next := ".PAIR-update-3333333333333333.app"
	u.checkpoint = func(point string) {
		if point == "after save confirmed" {
			// PAIR can start staging its next update as soon as the record ends.
			writeFixture(t, f.dir, next+"/version", "1.4.2", 0o600)
		}
	}
	f.run(u)
	f.expectEnding("confirmed", "")
	assertFile(t, f.dir, next+"/version", "1.4.2", 0o600)
}

func TestInterruptedAtEveryPoint(t *testing.T) {
	for _, confirms := range []bool{true, false} {
		t.Run(fmt.Sprintf("confirms=%t", confirms), func(t *testing.T) {
			setup := func() *fakeUpdateSystem {
				f, _ := newUpdateFixture(t)
				// Poll timing has dedicated tests. Model clock jumps here to limit
				// the equivalent before/after polls in the replay matrix.
				f.pollJump = 30 * time.Second
				writeFixture(t, f.dir, ".PAIR-update-"+previousID+".app/version", "1.3.1", 0600)
				writeFixture(t, f.stateDir(), previousID+"/backup/value", "earlier snapshot", 0600)
				if confirms {
					f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
				} else {
					f.hung = true
				}
				return f
			}

			execute := func(f *fakeUpdateSystem, resume bool, cut int, wantPoint string) (points []string) {
				t.Helper()
				interrupted := new(int)
				defer func() {
					if got := recover(); got != nil {
						if got != interrupted {
							panic(got)
						}
					} else if cut >= 0 {
						t.Fatalf("never stopped at point %d (%s)", cut, wantPoint)
					}
					f.point = nil
				}()
				mark := func(p string) {
					if p == "before restore" && (f.newRunning || len(f.stagedPIDs) > 0 || f.processes != nil && len(f.processes()) > 0) {
						t.Fatal("restored with a PAIR process running")
					}
					if cut >= 0 && len(points) == cut {
						if p != wantPoint {
							t.Fatalf("unstable trace at %d: got %s, want %s", cut, p, wantPoint)
						}
						panic(interrupted)
					}
					points = append(points, p)
				}
				f.point = mark
				u := f.updater(mark)
				start := u.run
				if resume {
					start = u.resume
				}
				if err := start(); err != nil {
					t.Fatal(err)
				}
				return points
			}

			wantEnding := func(first Record) string {
				switch first.Step {
				case "prepared", "waiting-for-exit", "backing-up":
					return "aborted"
				}
				if confirms {
					return "confirmed"
				}
				return "undone"
			}
			check := func(f *fakeUpdateSystem, want string) {
				t.Helper()
				wantVersion, wantReason, swaps := f.record.FromVersion, "interrupted", 0
				switch want {
				case "confirmed":
					wantVersion, wantReason, swaps = f.record.ToVersion, "", 1
				case "undone":
					wantReason, swaps = "not-confirmed", 2
				}
				f.expectEnding(want, wantReason)
				if f.installedVersion() != wantVersion {
					t.Fatalf("wrong installed version after %s", want)
				}
				got := 0
				for _, action := range f.trace {
					if action == "swap" {
						got++
					}
				}
				if got != swaps {
					t.Fatalf("exchanged %d times after %s, want %d", got, want, swaps)
				}
				if want != "confirmed" {
					assertFile(t, f.data, "settings.json", "original", 0640)
					// Interruption after the ending can leave the unneeded stage behind.
					if _, err := os.Lstat(f.staged()); err == nil {
						assertFile(t, f.staged(), "version", f.record.ToVersion, 0600)
					} else if !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
				} else {
					assertFile(t, f.staged(), "version", f.record.FromVersion, 0600)
				}
			}

			f := setup()
			points := execute(f, false, -1, "")
			for _, p := range []string{"after save swapping", "before Swap", "after Open", "before Sleep", "after save confirmed", "before restore"} {
				if p == "after save confirmed" && !confirms || (p == "before Sleep" || p == "before restore") && confirms {
					continue
				}
				if !slices.Contains(points, p) {
					t.Fatalf("missing interruption point %q", p)
				}
			}

			// Exhaust the second stops on each distinct replay trace and durable
			// state. Other first cuts still replay and must have exactly that same
			// second trace; re-running their identical second cuts costs O(polls²).
			// The full second-stop matrix runs on Linux. On macOS, skip cuts around
			// fake calls that change no disk or process state so APFS persistence
			// coverage stays fast; any new changing action is included automatically.
			seen := make(map[string]bool)
			pairs, total := 0, 0
			for i, p := range points {
				if skipOnDarwin(p) {
					continue
				}
				f := setup()
				execute(f, false, i, p)
				first := f.load()
				want := wantEnding(first)
				key := resumeFingerprint(f)
				began := f.time
				replay := execute(f, true, -1, "")
				check(f, want)
				if first.Step == "confirming" && !confirms && f.terminated.Sub(began) != confirmTimeout {
					t.Fatalf("resumed confirmation window was %s; want %s", f.terminated.Sub(began), confirmTimeout)
				}
				key += strings.Join(replay, "\n")
				total += len(replay)
				if seen[key] {
					continue
				}
				seen[key] = true
				for j, q := range replay {
					if skipOnDarwin(q) {
						continue
					}
					f := setup()
					execute(f, false, i, p)
					execute(f, true, j, q)
					execute(f, true, -1, "")
					check(f, want)
					pairs++
				}
			}
			t.Logf("covered %d interruption points and %d/%d second-stop pairs (%d distinct replay outcomes/traces)", len(points), pairs, total, len(seen))
		})
	}
}

func TestUpdateDoesNothingWhenEndedOrLocked(t *testing.T) {
	for _, mode := range []string{"ended", "locked", "missing", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			locked := mode == "locked"
			var wantError bool
			switch mode {
			case "locked":
				release, held, err := acquireLock(f.stateDir())
				if err != nil || held {
					t.Fatalf("could not lock fixture: %v", err)
				}
				defer release()
			case "ended":
				r := f.record
				r.Step, r.Reason = "aborted", "interrupted"
				if err := saveRecord(f.stateDir(), r); err != nil {
					t.Fatal(err)
				}
			case "missing":
				wantError = true
				if err := os.Remove(filepath.Join(f.stateDir(), "record.json")); err != nil {
					t.Fatal(err)
				}
			case "invalid":
				wantError = true
				writeFixture(t, f.stateDir(), "record.json", "not json", 0o600)
			}
			f.point = func(point string) { t.Fatalf("called system action %s", point) }
			u.checkpoint = func(point string) { t.Fatalf("called updater action %s", point) }
			for _, start := range []func() error{u.run, u.resume} {
				if err := start(); (err != nil) != wantError {
					t.Fatalf("unexpected error result: %v", err)
				}
			}
			if !locked {
				assertAbsent(t, f.stateDir(), "lock")
			}
			assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
		})
	}
}

func TestRecordWriteFailureStopsBeforeNextAction(t *testing.T) {
	f, u := newUpdateFixture(t)
	u.checkpoint = func(point string) {
		if point == "before save backing-up" {
			chmodFixture(t, f.stateDir(), 0o500)
			t.Cleanup(func() { chmodFixture(t, f.stateDir(), 0o700) })
		}
	}
	if err := u.run(); err == nil {
		t.Fatal("failed to report a record write error")
	}
	f.expectEnding("waiting-for-exit", "")
	f.actions()
	assertAbsent(t, f.stateDir(), f.record.ID)
	assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
}

func TestUndoFailuresPreserveBothAppsAndBackup(t *testing.T) {
	for _, failure := range []string{"did-not-quit", "swap-failed", "restore-failed"} {
		t.Run(failure, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			start := f.time
			u.checkpoint = func(point string) {
				if point == "before restore" {
					t.Fatal("restored settings after undo failed or while the old app still ran")
				}
				if failure == "swap-failed" && point == "before save undo-swapping" {
					f.swapFails = true
				}
				if failure == "restore-failed" && point == "after save undo-restoring" {
					f.processes = func() []int { return []int{123} }
				}
			}
			if failure == "did-not-quit" {
				f.hung, f.survivesKill = true, true
			}
			f.run(u)
			f.expectEnding("needs-attention", failure)
			staged := f.record.FromVersion
			switch failure {
			case "did-not-quit":
				f.actions("swap", "open-new", "terminate", "kill")
				if f.time.Sub(f.killed) != 10*time.Second {
					t.Fatal("wrong wait after Kill")
				}
			case "swap-failed":
				f.actions("swap", "open-new", "terminate", "swap")
			case "restore-failed":
				f.actions("swap", "open-new", "terminate", "swap")
				staged = f.record.ToVersion
				if f.time.Sub(start) != 210*time.Second {
					t.Fatal("wrong wait before giving up on restore")
				}
			}
			assertFile(t, f.staged(), "version", staged, 0o600)
			installed := f.record.ToVersion
			if failure == "restore-failed" {
				installed = f.record.FromVersion
			}
			assertFile(t, f.app, "version", installed, 0600)
			assertFile(t, f.backup(), "settings.json", "original", 0o600)
			assertFile(t, f.data, "settings.json", "migrated", 0o600)
		})
	}
}

func TestRecordLostBeforeAbortDoesNotDeleteStaged(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.swapFails = true
	u.checkpoint = func(point string) {
		if point == "before remove staged" {
			if err := os.Remove(filepath.Join(f.stateDir(), "record.json")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := u.run(); err == nil {
		t.Fatal("lost record was not reported")
	}
	f.actions("swap")
	assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
}

func TestResumeWithUnexpectedAppMovesNothing(t *testing.T) {
	for _, step := range []string{"swapping", "undo-swapping"} {
		t.Run(step, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			writeFixture(t, f.app, "version", "9.9.9", 0o600)
			f.saveStep(step)
			if err := u.resume(); err != nil {
				t.Fatal(err)
			}
			f.actions()
			f.expectEnding("needs-attention", "unexpected-app")
			assertFile(t, f.app, "version", "9.9.9", 0o600)
			assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
		})
	}
}
