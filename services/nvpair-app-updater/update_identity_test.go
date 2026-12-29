// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// reinstall replaces the app folder at path with a new one of the given version,
// as a hand install does. The replaced folder stays aside so that its inode
// cannot be reused.
func (f *fakeUpdateSystem) reinstall(path, version string) {
	f.t.Helper()
	if err := os.Rename(path, filepath.Join(filepath.Dir(f.dir), "replaced")); err != nil {
		f.t.Fatal(err)
	}
	writeFixture(f.t, path, "version", version, 0o600)
}

func TestAppInstalledByHandStopsRecovery(t *testing.T) {
	for _, test := range []struct {
		name, step string
		exchanged  bool
		running    bool
	}{
		{name: "swapping before the exchange", step: "swapping"},
		{name: "swapping after the exchange", step: "swapping", exchanged: true},
		{name: "opening", step: "opening", exchanged: true},
		{name: "confirming", step: "confirming", exchanged: true},
		{name: "undo-stopping", step: "undo-stopping", exchanged: true},
		{name: "undo-stopping while running", step: "undo-stopping", exchanged: true, running: true},
		{name: "undo stopped before its exchange", step: "undo-swapping", exchanged: true},
		{name: "undo-swapping while running", step: "undo-swapping", exchanged: true, running: true},
		{name: "undo-swapping after its exchange", step: "undo-swapping"},
		{name: "undo-restoring", step: "undo-restoring"},
		{name: "undo-restoring while running", step: "undo-restoring", running: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			f.completeBackup()
			installed, staged := f.record.FromVersion, f.record.ToVersion
			if test.exchanged {
				if err := f.exchangeFixture(); err != nil {
					t.Fatal(err)
				}
				installed, staged = staged, installed
			}
			f.saveStep(test.step)
			f.reinstall(f.app, installed)
			f.newRunning = test.running
			writeFixture(t, f.data, "settings.json", "changed by hand", 0o600)

			if err := u.resume(); err != nil {
				t.Fatal(err)
			}
			f.expectEnding("needs-attention", "unexpected-app")
			f.actions()
			assertFile(t, f.app, "version", installed, 0o600)
			assertFile(t, f.staged(), "version", staged, 0o600)
			assertFile(t, f.data, "settings.json", "changed by hand", 0o600)
			assertFile(t, f.backup(), "settings.json", "original", 0o600) // backups are private
		})
	}
}

// Before the first exchange a wrong staged app keeps its earlier ending, but it
// is not ours to delete.
func TestReplacedStagedAppIsNeitherInstalledNorDeleted(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.completeBackup()
	f.saveStep("swapping")
	f.reinstall(f.staged(), f.record.ToVersion)
	if err := u.resume(); err != nil {
		t.Fatal(err)
	}
	f.expectEnding("aborted", "swap-failed")
	f.actions("open-old")
	assertFile(t, f.app, "version", f.record.FromVersion, 0o600)
	assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
}

func TestUnreadableIdentityIsNotUnexpectedApp(t *testing.T) {
	f, u := newUpdateFixture(t)
	f.completeBackup()
	if err := f.exchangeFixture(); err != nil {
		t.Fatal(err)
	}
	f.saveStep("opening")
	f.identityHook = func(string) error { return errFakeSystem }
	if err := u.resume(); !errors.Is(err, errCheckFailed) {
		t.Fatalf("error %v, want %v", err, errCheckFailed)
	}
	f.expectEnding("opening", "")
	f.actions()
}

func TestUpdateAndUndoRecordBothFolders(t *testing.T) {
	for _, test := range []struct {
		name, ending string
		confirms     bool
	}{
		{name: "update", ending: "confirmed", confirms: true},
		{name: "undo", ending: "undone"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			if test.confirms {
				f.confirmation, f.confirmVersion = f.record.ID, f.record.ToVersion
			}
			if err := u.run(); err != nil {
				t.Fatal(err)
			}
			r := f.load()
			if r.Step != test.ending || r.OldApp != f.oldID || r.NewApp != f.newID {
				t.Fatalf("record %s with %v / %v, want %s with %v / %v", r.Step, r.OldApp, r.NewApp, test.ending, f.oldID, f.newID)
			}
			want := f.newID
			if !test.confirms {
				want = f.oldID
			}
			if got := f.identity(f.app); got != want {
				t.Fatalf("installed folder %v, want %v", got, want)
			}
		})
	}
}

func TestAppGoneBeforeIdentitiesAreRecorded(t *testing.T) {
	for _, gone := range []string{"staged", "installed"} {
		t.Run(gone, func(t *testing.T) {
			f, u := newUpdateFixture(t)
			path := f.staged()
			if gone == "installed" {
				path = f.app
			}
			removed := false
			u.checkpoint = func(p string) {
				if p != "after backup" {
					return
				}
				removed = true
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			}
			f.run(u)
			if !removed {
				t.Fatal("the backup checkpoint was never reached")
			}
			if gone == "staged" {
				f.expectEnding("aborted", "swap-failed")
				f.actions("open-old")
				assertFile(t, f.app, "version", f.record.FromVersion, 0o600)
				return
			}
			f.expectEnding("needs-attention", "unexpected-app")
			f.actions()
			assertFile(t, f.staged(), "version", f.record.ToVersion, 0o600)
		})
	}
}
