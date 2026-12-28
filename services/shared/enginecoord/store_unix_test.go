// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const desiredFile = "engine-state.json"
const journalFile = "engine-settings-operations.json"
const storeHelperEnv = "PAIR_ENGINECOORD_STORE_TEST"

// On unsupported volumes, exercise the store API's refusal instead of running
// assertions that require a transaction to acquire the lock.
func supportedStoreFixture(t *testing.T, parent string) bool {
	t.Helper()
	if supportedFixture(t, parent, DesiredState) {
		return true
	}

	files := [...]struct {
		resource Resource
		name     string
		contents string
	}{
		{DesiredState, desiredFile, "existing desired state"},
		{SettingsJournal, journalFile, "existing settings journal"},
	}
	var before [len(files)]os.FileInfo
	for i, file := range files {
		path := filepath.Join(parent, file.name)
		must(t, os.WriteFile(path, []byte(file.contents), 0o600))
		info, err := os.Lstat(path)
		must(t, err)
		before[i] = info
	}
	assertUnchanged := func() {
		t.Helper()
		entries, err := os.ReadDir(parent)
		must(t, err)
		// The two original files must be the only entries; no control or temp.
		if len(entries) != len(files) {
			t.Error("unsupported store operation changed the directory entries")
		}
		for i, file := range files {
			path := filepath.Join(parent, file.name)
			after, err := os.Lstat(path)
			must(t, err)
			if !os.SameFile(before[i], after) || before[i].Mode() != after.Mode() || !before[i].ModTime().Equal(after.ModTime()) {
				t.Fatalf("unsupported store operation changed %s", file.name)
			}
			assertFile(t, path, file.contents)
		}
	}
	for _, file := range files {
		if got, err := Read(parent, file.resource); got != nil || !errors.Is(err, ErrUnsupported) {
			t.Errorf("read of %s did not refuse unsupported filesystem without returning bytes", file.name)
		}
		assertUnchanged()
		called := false
		err := Update(parent, file.resource, func([]byte) ([]byte, error) {
			called = true
			return []byte("replacement"), nil
		})
		if called || !errors.Is(err, ErrUnsupported) {
			t.Errorf("update of %s did not refuse unsupported filesystem before the transform", file.name)
		}
		assertUnchanged()
	}
	if !t.Failed() {
		t.Log("verified store refusal for both resources without mutation")
	}
	return false
}

// Moving exclusion after the transform would let the contender act on stale input.
func TestUpdateExcludesStaleRead(t *testing.T) {
	p := testParent(t)
	if !supportedStoreFixture(t, p) {
		return
	}
	setStoreWait(t, 50*time.Millisecond)
	must(t, os.WriteFile(filepath.Join(p, desiredFile), []byte("baseline"), 0o600))
	finish := startStoreHelper(t, p, "transform")
	called := false
	err := Update(p, DesiredState, func([]byte) ([]byte, error) { called = true; return nil, nil })
	if !errors.Is(err, ErrBusy) || called {
		t.Fatal("same store did not reject contention before the transform")
	}
	if _, err := Read(p, DesiredState); !errors.Is(err, ErrBusy) {
		t.Fatal("read did not respect exclusion")
	}
	must(t, Update(p, SettingsJournal, func(current []byte) ([]byte, error) {
		if current != nil {
			t.Fatal("other store was not initially absent")
		}
		return []byte("independent"), nil
	}))
	assertStore(t, p, SettingsJournal, "independent")
	l, err := TryLock(p, Ollama)
	must(t, err)
	must(t, l.Close())
	finish(false)
	must(t, Update(p, DesiredState, func(current []byte) ([]byte, error) {
		if string(current) != "saved" {
			t.Fatal("retry did not reload the saved input")
		}
		return nil, nil
	}))
	assertStore(t, p, DesiredState, "saved")
}

// A missing initialized file must not be handed to a new transform as nil.
func TestMissingAfterInitialization(t *testing.T) {
	for _, tc := range []string{"first publication", "adopted by read", "adopted by update"} {
		t.Run(tc, func(t *testing.T) {
			p := testParent(t)
			if !supportedStoreFixture(t, p) {
				return
			}
			path := filepath.Join(p, desiredFile)
			if tc != "first publication" {
				must(t, os.WriteFile(path, nil, 0o600))
			}
			switch tc {
			case "first publication":
				must(t, Update(p, DesiredState, func(current []byte) ([]byte, error) {
					if current != nil {
						t.Fatal("first publication got a present file")
					}
					return []byte{}, nil
				}))
			case "adopted by read":
				before, err := os.Stat(path)
				must(t, err)
				assertStore(t, p, DesiredState, "")
				after, err := os.Stat(path)
				must(t, err)
				if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() {
					t.Fatal("read modified data")
				}
			case "adopted by update":
				must(t, Update(p, DesiredState, func(current []byte) ([]byte, error) {
					if current == nil || len(current) != 0 {
						t.Fatal("present empty data became absence")
					}
					return nil, nil
				}))
			}
			must(t, os.Remove(path))
			if got, err := Read(p, DesiredState); got != nil || !errors.Is(err, ErrUncertain) {
				t.Error("read accepted disappearance after initialization")
			}
			err := Update(p, DesiredState, func([]byte) ([]byte, error) { t.Fatal("transform ran on a lost store"); return nil, nil })
			if !errors.Is(err, ErrUncertain) {
				t.Fatal("update did not block on missing initialized data")
			}
			mustBeAbsent(t, path)
		})
	}
}

func TestFirstAbsenceRemainsUninitialized(t *testing.T) {
	p := testParent(t)
	if !supportedStoreFixture(t, p) {
		return
	}
	if got, err := Read(p, DesiredState); got != nil || err != nil {
		t.Fatal("first read did not report absence")
	}
	rejected := errors.New("synthetic transform rejection")
	if err := Update(p, DesiredState, func(current []byte) ([]byte, error) {
		if current != nil {
			t.Fatal("expected first absence")
		}
		return []byte("discard"), rejected
	}); !errors.Is(err, rejected) {
		t.Fatal("transform error lost")
	}
	must(t, Update(p, DesiredState, func(current []byte) ([]byte, error) {
		if current != nil {
			t.Fatal("rejection initialized the store")
		}
		return nil, nil
	}))
	mustBeAbsent(t, filepath.Join(p, desiredFile))
	if got, err := Read(p, DesiredState); got != nil || err != nil {
		t.Fatal("no-op initialized the store")
	}
}

// Reject data aliases and special/exposed files before handing bytes to a caller.
func TestUnsafeStore(t *testing.T) {
	for _, kind := range []string{"symlink", "hard link", "directory", "fifo", "exposed"} {
		t.Run(kind, func(t *testing.T) {
			p := testParent(t)
			if !supportedStoreFixture(t, p) {
				return
			}
			path, sentinel := filepath.Join(p, desiredFile), filepath.Join(p, "sentinel")
			must(t, os.WriteFile(sentinel, []byte("untouched"), 0o600))
			switch kind {
			case "symlink":
				must(t, os.Symlink(sentinel, path))
			case "hard link":
				must(t, os.Link(sentinel, path))
			case "directory":
				must(t, os.Mkdir(path, 0o700))
			case "fifo":
				must(t, unix.Mkfifo(path, 0o600))
			case "exposed":
				must(t, os.WriteFile(path, nil, 0o600))
				must(t, os.Chmod(path, 0o644))
			}
			before, err := os.Lstat(path)
			must(t, err)
			if kind == "fifo" {
				startStoreHelper(t, p, "unsafe fifo")(false)
			} else {
				assertUnsafeStore(t, p)
			}
			after, err := os.Lstat(path)
			must(t, err)
			if !os.SameFile(before, after) || before.Mode() != after.Mode() || before.Size() != after.Size() {
				t.Fatal("unsafe data entry modified")
			}
			assertFile(t, sentinel, "untouched")
		})
	}
	t.Run("malformed marker", func(t *testing.T) {
		p := testParent(t)
		if !supportedStoreFixture(t, p) {
			return
		}
		control := filepath.Join(p, ".pair-control")
		must(t, os.Mkdir(control, 0o700))
		marker := filepath.Join(control, "engine-state.json.initialized")
		must(t, os.WriteFile(marker, []byte("unexpected"), 0o600))
		must(t, os.WriteFile(filepath.Join(p, desiredFile), []byte("original"), 0o600))
		assertUnsafeStore(t, p)
		assertFile(t, marker, "unexpected")
	})
	t.Run("unsupported resource", func(t *testing.T) {
		p := testParent(t)
		if got, err := Read(p, Ollama); got != nil || !errors.Is(err, ErrUnsafe) {
			t.Fatal("engine slot accepted as a store")
		}
		mustBeAbsent(t, filepath.Join(p, ".pair-control"))
	})
}

func assertUnsafeStore(t *testing.T, p string) {
	t.Helper()
	if got, err := Read(p, DesiredState); got != nil || !errors.Is(err, ErrUnsafe) {
		t.Error("read accepted unsafe data")
	}
	if err := Update(p, DesiredState, func([]byte) ([]byte, error) { t.Fatal("transform ran with unsafe data"); return nil, nil }); !errors.Is(err, ErrUnsafe) {
		t.Fatal("update did not refuse unsafe data")
	}
}

// The transform receives detached bytes and cannot publish on error.
func TestRejectedChangePreservesBytes(t *testing.T) {
	p := testParent(t)
	if !supportedStoreFixture(t, p) {
		return
	}
	path := filepath.Join(p, journalFile)
	must(t, os.WriteFile(path, []byte("original"), 0o600))
	before, err := os.Stat(path)
	must(t, err)
	reject := errors.New("synthetic validation error")
	err = Update(p, SettingsJournal, func(current []byte) ([]byte, error) {
		if string(current) != "original" {
			t.Fatal("transform did not receive the original bytes")
		}
		current[0] = 'X'
		return current, reject
	})
	if !errors.Is(err, reject) {
		t.Fatal("transform rejection not returned")
	}
	after, err := os.Stat(path)
	must(t, err)
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("rejected transform mutated data")
	}
	assertStore(t, p, SettingsJournal, "original")
}

// Prior to publication, every failure must preserve the old entry and clean
// up only the temp just created by the failed invocation.
func TestPublicationFailures(t *testing.T) {
	fault := errors.New("synthetic filesystem failure")
	for _, phase := range []storeStage{"write temp", "sync temp", "close temp", "rename"} {
		t.Run(string(phase), func(t *testing.T) {
			p := testParent(t)
			if !supportedStoreFixture(t, p) {
				return
			}
			path := filepath.Join(p, desiredFile)
			neighbor := filepath.Join(p, ".engine-state.json.tmp-unrelated")
			must(t, os.WriteFile(path, []byte("old"), 0o600))
			must(t, os.WriteFile(neighbor, []byte("untouched"), 0o600))
			_, err := transactStoreWithProbe(p, DesiredState, writeNew, failStoreStage(phase, fault))
			if !errors.Is(err, fault) || errors.Is(err, ErrUncertain) {
				t.Error("pre-publication failure misclassified")
			}
			assertStore(t, p, DesiredState, "old")
			assertFile(t, neighbor, "untouched")
			entries, err := filepath.Glob(filepath.Join(p, ".engine-state.json.tmp-*"))
			must(t, err)
			if len(entries) != 1 || entries[0] != neighbor {
				t.Error("temp cleanup removed a foreign entry or left its own")
			}
		})
	}
	t.Run("after rename", func(t *testing.T) {
		p := testParent(t)
		if !supportedStoreFixture(t, p) {
			return
		}
		path := filepath.Join(p, desiredFile)
		must(t, os.WriteFile(path, []byte("old"), 0o600))
		_, err := transactStoreWithProbe(p, DesiredState, writeNew, failStoreStage("sync publication", fault))
		if !errors.Is(err, fault) || !errors.Is(err, ErrUncertain) {
			t.Error("visible but unconfirmed publication was accepted")
		}
		assertFile(t, path, "new")
		for _, phase := range []storeStage{"sync current", "sync marker", "sync control", "sync data directory"} {
			got, err := transactStoreWithProbe(p, DesiredState, nil, failStoreStage(phase, fault))
			if got != nil || !errors.Is(err, ErrUncertain) {
				t.Errorf("read did not fail closed at %s", phase)
			}
			_, err = transactStoreWithProbe(p, DesiredState, func([]byte) ([]byte, error) { t.Fatal("transform ran before reconciliation"); return nil, nil }, failStoreStage(phase, fault))
			if !errors.Is(err, ErrUncertain) {
				t.Errorf("update did not fail closed at %s", phase)
			}
		}
		assertStore(t, p, DesiredState, "new")
	})
	t.Run("first publication rename", func(t *testing.T) {
		p := testParent(t)
		if !supportedStoreFixture(t, p) {
			return
		}
		_, err := transactStoreWithProbe(p, DesiredState, writeNew, failStoreStage("rename", fault))
		if !errors.Is(err, fault) {
			t.Error("first publication failure lost its cause")
		}
		if !errors.Is(err, ErrUncertain) {
			t.Error("blocked first publication was reported as rejected")
		}
		mustBeAbsent(t, filepath.Join(p, desiredFile))
		entries, err := filepath.Glob(filepath.Join(p, ".engine-state.json.tmp-*"))
		must(t, err)
		if len(entries) != 0 {
			t.Error("failed first publication left its temp")
		}
		if got, err := Read(p, DesiredState); got != nil || !errors.Is(err, ErrUncertain) {
			t.Error("failed first publication became first absence")
		}
	})
	// The parent stays private at 0500, so every check passes and the real
	// rename call is what fails.
	t.Run("rename call failure", func(t *testing.T) {
		p := testParent(t)
		if !supportedStoreFixture(t, p) {
			return
		}
		must(t, os.WriteFile(filepath.Join(p, desiredFile), []byte("old"), 0o600))
		t.Cleanup(func() { must(t, os.Chmod(p, 0o700)) })
		_, err := transactStoreWithProbe(p, DesiredState, writeNew, func(stage storeStage) error {
			if stage == renameTemp {
				must(t, os.Chmod(p, 0o500))
			}
			return nil
		})
		must(t, os.Chmod(p, 0o700))
		if !errors.Is(err, unix.EACCES) {
			t.Fatalf("rename call did not fail as arranged: %v", err)
		}
		if !errors.Is(err, ErrUncertain) {
			t.Error("failed rename call was reported as rejected")
		}
		assertStore(t, p, DesiredState, "old")
	})
	// A failed create can still leave the entry, so even a clean refusal is
	// uncertain. The control directory turns 0500 after the last check.
	t.Run("first publication marker not created", func(t *testing.T) {
		p := testParent(t)
		if !supportedStoreFixture(t, p) {
			return
		}
		control := filepath.Join(p, ".pair-control")
		t.Cleanup(func() { must(t, os.Chmod(control, 0o700)) })
		_, err := transactStoreWithProbe(p, DesiredState, writeNew, func(stage storeStage) error {
			if stage == createMarker {
				must(t, os.Chmod(control, 0o500))
			}
			return nil
		})
		must(t, os.Chmod(control, 0o700))
		if !errors.Is(err, unix.EACCES) {
			t.Fatalf("marker create did not fail as arranged: %v", err)
		}
		if !errors.Is(err, ErrUncertain) {
			t.Error("failed marker create was reported as rejected")
		}
		mustBeAbsent(t, filepath.Join(p, desiredFile))
		mustBeAbsent(t, filepath.Join(control, "engine-state.json.initialized"))
	})
	// The marker is created under a umask that strips owner write, so the
	// check right after creation refuses it.
	t.Run("first publication marker refused", func(t *testing.T) {
		p := testParent(t)
		if !supportedStoreFixture(t, p) {
			return
		}
		prior := -1
		restore := func() {
			if prior >= 0 {
				unix.Umask(prior)
				prior = -1
			}
		}
		defer restore()
		_, err := transactStoreWithProbe(p, DesiredState, writeNew, func(stage storeStage) error {
			if stage == closeTemp {
				prior = unix.Umask(0o200)
			}
			return nil
		})
		restore()
		if !errors.Is(err, ErrUnsafe) {
			t.Fatalf("marker was not refused as arranged: %v", err)
		}
		if !errors.Is(err, ErrUncertain) {
			t.Error("blocked first publication was reported as rejected")
		}
		mustBeAbsent(t, filepath.Join(p, desiredFile))
		info, err := os.Lstat(filepath.Join(p, ".pair-control", "engine-state.json.initialized"))
		must(t, err)
		if info.Mode().Perm() != 0o400 {
			t.Error("marker did not keep the refused mode")
		}
		if got, err := Read(p, DesiredState); got != nil || !errors.Is(err, ErrUnsafe) {
			t.Errorf("read accepted the refused marker: %v", err)
		}
	})
	t.Run("release after publication", func(t *testing.T) {
		p := testParent(t)
		if !supportedStoreFixture(t, p) {
			return
		}
		must(t, os.WriteFile(filepath.Join(p, desiredFile), []byte("old"), 0o600))
		_, err := transactStoreWithProbe(p, DesiredState, writeNew, failStoreStage("release lock", fault))
		if !errors.Is(err, fault) {
			t.Error("release failure lost its cause")
		}
		if !errors.Is(err, ErrUncertain) {
			t.Error("durable publication was reported as rejected")
		}
		assertStore(t, p, DesiredState, "new")
	})
	t.Run("release without publication", func(t *testing.T) {
		p := testParent(t)
		if !supportedStoreFixture(t, p) {
			return
		}
		must(t, os.WriteFile(filepath.Join(p, desiredFile), []byte("old"), 0o600))
		reject := errors.New("synthetic transform rejection")
		for _, tc := range []struct {
			name   string
			change func([]byte) ([]byte, error)
			cause  error
		}{
			{"read", nil, nil},
			{"no-op", func([]byte) ([]byte, error) { return nil, nil }, nil},
			{"rejected", func([]byte) ([]byte, error) { return nil, reject }, reject},
		} {
			got, err := transactStoreWithProbe(p, DesiredState, tc.change, failStoreStage("release lock", fault))
			if got != nil || !errors.Is(err, fault) || (tc.cause != nil && !errors.Is(err, tc.cause)) {
				t.Errorf("release failure lost its cause on %s", tc.name)
			}
			if errors.Is(err, ErrUncertain) {
				t.Errorf("release failure without publication was uncertain on %s", tc.name)
			}
		}
		assertStore(t, p, DesiredState, "old")
	})
	t.Run("initial marker barrier", func(t *testing.T) {
		p := testParent(t)
		if !supportedStoreFixture(t, p) {
			return
		}
		_, err := transactStoreWithProbe(p, DesiredState, writeNew, failStoreStage("sync control", fault))
		if !errors.Is(err, ErrUncertain) {
			t.Error("unconfirmed initialization was accepted")
		}
		mustBeAbsent(t, filepath.Join(p, desiredFile))
		if got, err := Read(p, DesiredState); got != nil || !errors.Is(err, ErrUncertain) {
			t.Error("interrupted initialization became first absence")
		}
	})
}

func failStoreStage(phase storeStage, failure error) func(storeStage) error {
	return func(at storeStage) error {
		if at == phase {
			return failure
		}
		return nil
	}
}

func writeNew([]byte) ([]byte, error) { return []byte("new"), nil }

// Substitution after preparation must not overwrite a replacement entry, or
// remove a replacement temp that the transaction does not own.
func TestStoreRevalidatesBeforeRename(t *testing.T) {
	for _, entry := range []string{"data", "marker", "temp"} {
		t.Run(entry, func(t *testing.T) {
			p := testParent(t)
			if !supportedStoreFixture(t, p) {
				return
			}
			path := filepath.Join(p, desiredFile)
			must(t, os.WriteFile(path, []byte("old"), 0o600))
			var swapped string
			_, err := transactStoreWithProbe(p, DesiredState, writeNew, func(stage storeStage) error {
				if stage != renameTemp {
					return nil
				}
				switch entry {
				case "data":
					swapped = path
				case "marker":
					swapped = filepath.Join(p, ".pair-control", "engine-state.json.initialized")
				case "temp":
					matches, err := filepath.Glob(filepath.Join(p, ".engine-state.json.tmp-*"))
					must(t, err)
					if len(matches) != 1 {
						t.Fatal("expected exactly one publication temp")
					}
					swapped = matches[0]
				}
				must(t, os.Rename(swapped, filepath.Join(p, "moved")))
				must(t, os.WriteFile(swapped, []byte("replacement"), 0o600))
				return nil
			})
			if !errors.Is(err, ErrUnsafe) {
				t.Fatal("publication accepted a substituted entry")
			}
			assertFile(t, swapped, "replacement")
			if entry != "data" {
				assertFile(t, path, "old")
			}
		})
	}
}

// An abandoned temp is never authoritative; after rename fresh access must
// establish durability on the visible replacement. A killed process must
// release exclusion without running any defers.
func TestStoreWriterProcessDeath(t *testing.T) {
	for _, phase := range []storeStage{"rename", "sync publication"} {
		for _, initial := range []bool{false, true} {
			name := string(phase)
			if initial {
				name += " first"
			} else {
				name += " replacement"
			}
			t.Run(name, func(t *testing.T) {
				p := testParent(t)
				if !supportedStoreFixture(t, p) {
					return
				}
				setStoreWait(t, 50*time.Millisecond)
				path := filepath.Join(p, desiredFile)
				if !initial {
					must(t, os.WriteFile(path, []byte("old"), 0o600))
				}
				finish := startStoreHelper(t, p, string(phase))
				if _, err := Read(p, DesiredState); !errors.Is(err, ErrBusy) {
					t.Error("child did not hold exclusion at the publication boundary")
				}
				if phase == "sync publication" {
					assertFile(t, path, "new")
				} else if initial {
					mustBeAbsent(t, path)
				} else {
					assertFile(t, path, "old")
				}
				finish(true)
				switch {
				case phase == "sync publication":
					assertStore(t, p, DesiredState, "new")
				case initial:
					if got, err := Read(p, DesiredState); got != nil || !errors.Is(err, ErrUncertain) {
						t.Error("killed first writer allowed silent reseed")
					}
				default:
					assertStore(t, p, DesiredState, "old")
				}
			})
		}
	}
}

func setStoreWait(t *testing.T, limit time.Duration) {
	t.Helper()
	prior := storeLockWait
	storeLockWait = limit
	t.Cleanup(func() { storeLockWait = prior })
}

func storeSaves() map[string]func(string, func()) error {
	return map[string]func(string, func()) error{
		"read": func(p string, _ func()) error {
			_, err := Read(p, DesiredState)
			return err
		},
		"update": func(p string, entered func()) error {
			return Update(p, DesiredState, func([]byte) ([]byte, error) {
				entered()
				return []byte("new"), nil
			})
		},
	}
}

// Without the retry a save fails as soon as another writer is mid-save.
func TestStoreWaitsForHolder(t *testing.T) {
	for name, save := range storeSaves() {
		t.Run(name, func(t *testing.T) {
			p := testParent(t)
			if !supportedStoreFixture(t, p) {
				return
			}
			setStoreWait(t, 5*time.Second)
			held := acquire(t, p, DesiredState)
			var released atomic.Bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(100 * time.Millisecond)
				released.Store(true)
				closeLock(t, held)
			}()
			defer func() { <-done }()
			calls := 0
			err := save(p, func() {
				calls++
				if !released.Load() {
					t.Error("transform ran while the lock was held elsewhere")
				}
			})
			if err != nil {
				t.Fatalf("save did not wait for the holder: %v", err)
			}
			want := 0
			if name == "update" {
				want = 1
			}
			if calls != want {
				t.Errorf("transform calls = %d", calls)
			}
		})
	}
}

func TestStoreWaitIsBounded(t *testing.T) {
	const limit = 200 * time.Millisecond
	for name, save := range storeSaves() {
		t.Run(name, func(t *testing.T) {
			p := testParent(t)
			if !supportedStoreFixture(t, p) {
				return
			}
			setStoreWait(t, limit)
			acquire(t, p, DesiredState)
			start := time.Now()
			err := save(p, func() { t.Error("transform ran without the lock") })
			elapsed := time.Since(start)
			if !errors.Is(err, ErrBusy) {
				t.Fatalf("held store did not report busy: %v", err)
			}
			if elapsed < limit || elapsed > limit+2*time.Second {
				t.Errorf("busy was reported after %d ms", elapsed.Milliseconds())
			}
		})
	}
}

// TryLock reports a busy engine to the user, and no other store error is
// worth retrying.
func TestStoreWaitOnlyForBusy(t *testing.T) {
	p := testParent(t)
	if !supportedStoreFixture(t, p) {
		return
	}
	if storeLockWait != 2*time.Second {
		t.Error("default store wait changed")
	}
	setStoreWait(t, 5*time.Second)
	acquire(t, p, DesiredState)
	start := time.Now()
	wantLockError(t, p, DesiredState, ErrBusy)
	if time.Since(start) > time.Second {
		t.Error("TryLock waited for the holder")
	}
	must(t, os.Chmod(p, 0o750))
	start = time.Now()
	if _, err := Read(p, DesiredState); !errors.Is(err, ErrUnsafe) {
		t.Errorf("unsafe parent: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Error("an unsafe parent was retried")
	}
}

func assertFile(t *testing.T, path, expected string) {
	t.Helper()
	got, err := os.ReadFile(path)
	must(t, err)
	if string(got) != expected {
		t.Fatal("file contents did not match the expected fixture")
	}
}

func assertStore(t *testing.T, parent string, r Resource, expected string) {
	t.Helper()
	got, err := Read(parent, r)
	must(t, err)
	if got == nil || string(got) != expected {
		t.Fatal("store bytes did not match the expected fixture")
	}
}

func TestStoreProcess(t *testing.T) {
	mode := os.Getenv(storeHelperEnv)
	if mode == "" {
		return
	}
	p := os.Getenv(parentEnv)
	switch mode {
	case "transform":
		valid := false
		must(t, Update(p, DesiredState, func(current []byte) ([]byte, error) {
			valid = string(current) == "baseline"
			storeBarrier(t)
			return []byte("saved"), nil
		}))
		if !valid {
			t.Fatal("writer did not load baseline")
		}
	case "rename", "sync publication":
		_, err := transactStoreWithProbe(p, DesiredState, writeNew, func(stage storeStage) error {
			if string(stage) == mode {
				storeBarrier(t)
			}
			return nil
		})
		must(t, err)
	case "unsafe fifo":
		storeBarrier(t)
		assertUnsafeStore(t, p)
	default:
		t.Fatal("unexpected store helper mode")
	}
}

func storeBarrier(t *testing.T) {
	t.Helper()
	_, err := fmt.Fprintln(os.Stdout, "store barrier")
	must(t, err)
	_, err = io.Copy(io.Discard, os.Stdin)
	must(t, err)
}

func startStoreHelper(t *testing.T, p, mode string) func(kill bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	bin, err := os.Executable()
	must(t, err)
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestStoreProcess$")
	cmd.Env = append(os.Environ(), storeHelperEnv+"="+mode, parentEnv+"="+p)
	cmd.WaitDelay = time.Second
	in, err := cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		_ = in.Close()
		_ = out.Close()
	})
	const ready = "store barrier\n"
	buf := make([]byte, len(ready))
	_, err = io.ReadFull(out, buf)
	if err != nil || string(buf) != ready {
		t.Fatal("owned helper did not reach the expected barrier")
	}
	return func(kill bool) {
		t.Helper()
		if kill {
			must(t, cmd.Process.Kill())
		} else {
			must(t, in.Close())
		}
		_, readErr := io.Copy(io.Discard, out)
		err := cmd.Wait()
		waited = true
		must(t, readErr)
		if kill {
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ProcessState.ExitCode() != -1 {
				t.Fatal("owned helper did not die by signal")
			}
		} else if err != nil {
			t.Fatalf("owned helper failed: %v", err)
		}
	}
}
