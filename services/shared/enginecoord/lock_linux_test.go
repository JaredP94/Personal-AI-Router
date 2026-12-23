// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const helperEnv = "PAIR_ENGINECOORD_TEST_HELPER"
const parentEnv = "PAIR_ENGINECOORD_TEST_PARENT"

func TestExclusiveAcrossProcesses(t *testing.T) {
	parent := testParent(t)
	held := acquire(t, parent, Ollama)
	if held == nil {
		return
	}
	t.Run("independent_open", func(t *testing.T) {
		wantLockError(t, parent, Ollama, ErrBusy)
	})
	t.Run("reexec", func(t *testing.T) {
		out, err := helper(t, "exclude", parent).CombinedOutput()
		if !strings.Contains(string(out), "exclude helper entered\n") {
			t.Fatal("exclude helper did not enter its branch")
		}
		if err != nil {
			t.Logf("synthetic helper output: %s", out)
			t.Fatal("exclude helper assertions failed")
		}
	})
}

// Locking a replaceable slot rather than its stable sibling, unlinking the
// lock on Close, or reusing a stale descriptor would break this sequence.
func TestSlotSurvivesReplacement(t *testing.T) {
	parent := testParent(t)
	held := acquire(t, parent, Ollama)
	if held == nil {
		return
	}
	slot := filepath.Join(parent, "ollama")
	neighbor := filepath.Join(parent, "llamacpp")
	must(t, os.Mkdir(neighbor, 0o700))
	neighborMarker := filepath.Join(neighbor, "marker")
	must(t, os.WriteFile(neighborMarker, []byte("neighbor intact"), 0o600))
	other := acquire(t, parent, LlamaCPP)
	path := filepath.Join(parent, ".pair-control", "ollama.lock")
	mustBeAbsent(t, slot)
	before, err := os.Stat(path)
	must(t, err)
	must(t, os.Mkdir(slot, 0o700))
	must(t, os.WriteFile(filepath.Join(slot, "marker"), []byte("synthetic"), 0o600))
	wantLockError(t, parent, Ollama, ErrBusy)
	must(t, os.Remove(filepath.Join(slot, "marker")))
	must(t, os.Remove(slot))
	wantLockError(t, parent, Ollama, ErrBusy)
	closeLock(t, held)
	after, err := os.Stat(path)
	must(t, err)
	if !os.SameFile(before, after) {
		t.Error("lock file identity changed after Close")
	}
	acquire(t, parent, Ollama)
	closeLock(t, held)
	wantLockError(t, parent, Ollama, ErrBusy)
	wantLockError(t, parent, LlamaCPP, ErrBusy)
	closeLock(t, other)
	data, err := os.ReadFile(neighborMarker)
	must(t, err)
	if string(data) != "neighbor intact" {
		t.Error("neighbor marker changed")
	}
}

// Without CLOEXEC the fresh open is busy while the helper is alive. The
// helper also checks descriptor identity directly, so an explicit LOCK_UN
// cannot make an inherited descriptor look safe.
func TestExecDoesNotInherit(t *testing.T) {
	parent := testParent(t)
	held := acquire(t, parent, Ollama)
	if held == nil {
		return
	}
	finish := waitingHelper(t, "inherit", parent)
	closeLock(t, held)
	fresh, err := TryLock(parent, Ollama)
	if err != nil {
		t.Errorf("fresh acquisition while exec helper is alive: %v", err)
	} else {
		t.Cleanup(func() { closeLock(t, fresh) })
	}
	finish()
}

// The child must really own exclusion before it exits; no persistent PID
// marker or explicit Close from the child may be needed for a new holder.
func TestOwnerExitReleases(t *testing.T) {
	parent := testParent(t)
	if !supportedFixture(t, parent, OMLX) {
		return
	}
	finish := waitingHelper(t, "owner", parent)
	wantLockError(t, parent, OMLX, ErrBusy)
	finish()
	acquire(t, parent, OMLX)
}

// A shared filename, unsafe handling of a concurrent mkdir, or a lock on
// the directory instead of each dedicated file would fail simultaneous holds.
func TestDistinctResources(t *testing.T) {
	parent := testParent(t)
	if !supportedFixture(t, parent, DesiredState) {
		return
	}
	resources := []Resource{DesiredState, SettingsJournal, Ollama, LlamaCPP, LMStudio, OMLX}
	start := make(chan struct{})
	type result struct {
		r   Resource
		l   *Lock
		err error
	}
	results := make(chan result, len(resources))
	var ready sync.WaitGroup
	for _, r := range resources {
		ready.Add(1)
		go func() {
			ready.Done()
			<-start
			l, err := TryLock(parent, r)
			results <- result{r: r, l: l, err: err}
		}()
	}
	ready.Wait()
	close(start)
	for range resources {
		got := <-results
		if got.err != nil {
			t.Errorf("distinct resource %d acquisition: %v", got.r, got.err)
		} else {
			t.Cleanup(func() { closeLock(t, got.l) })
		}
	}
	if t.Failed() {
		return
	}
	for _, r := range resources {
		wantLockError(t, parent, r, ErrBusy)
	}
}

func TestSameResourceFirstCreate(t *testing.T) {
	parent := testParent(t)
	if !supportedFixture(t, parent, Ollama) {
		return
	}
	control := filepath.Join(parent, ".pair-control")
	must(t, os.Mkdir(control, 0o700))
	dir, err := unix.Open(control, dirFlags, 0)
	must(t, err)
	defer unix.Close(dir)

	// Pause the contender just after its real lookup of a missing entry.
	const name = "ollama.lock"
	var entry unix.Stat_t
	statErr := unix.Fstatat(dir, name, &entry, unix.AT_SYMLINK_NOFOLLOW)
	if !errors.Is(statErr, unix.ENOENT) {
		t.Fatalf("expected missing lock entry before creation, got %v", statErr)
	}
	winner := acquire(t, parent, Ollama)

	// The independent winner has created and locked the entry, so the
	// contender's exclusive create must lose before it opens that inode.
	fd, err := openLockFileAfterStat(dir, name, entry, statErr)
	if err != nil {
		t.Fatalf("open after competing first create: %v", err)
	}
	defer unix.Close(fd)
	var held, opened unix.Stat_t
	must(t, unix.Fstat(winner.state.lockFD, &held))
	must(t, unix.Fstat(fd, &opened))
	if held.Dev != opened.Dev || held.Ino != opened.Ino {
		t.Fatal("contender did not open the winner's inode")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("expected real flock contention on the existing inode, got %v", err)
	}
}

func TestLockProcess(t *testing.T) {
	mode := os.Getenv(helperEnv)
	if mode == "" {
		return
	}
	parent := os.Getenv(parentEnv)
	switch mode {
	case "exclude":
		fmt.Println("exclude helper entered")
		wantLockError(t, parent, Ollama, ErrBusy)
		l, err := TryLock(parent, LlamaCPP)
		if err != nil {
			t.Fatalf("independent resource acquisition: %v", err)
		}
		if err := l.Close(); err != nil {
			t.Fatalf("close independent resource: %v", err)
		}
	case "inherit":
		checkInheritedFDs(t, parent)
		fmt.Println("inherit helper ready")
		_, err := io.Copy(io.Discard, os.Stdin)
		must(t, err)
	case "owner":
		_, err := TryLock(parent, OMLX)
		must(t, err)
		fmt.Println("owner helper ready")
		_, err = io.Copy(io.Discard, os.Stdin)
		must(t, err)
		// Deliberately do not close the lock; the test binary now exits.
	case "fifo":
		fmt.Println("fifo helper entered")
		wantLockError(t, parent, Ollama, ErrUnsafe)
	default:
		t.Fatal("unknown synthetic helper mode")
	}
}

// Broken path, ownership/mode policy or object-type checks must not allow
// acquisition, follow aliases, or repair a preexisting object.
func TestLockNamespace(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(*testing.T, string) string
	}{
		{"relative", func(_ *testing.T, _ string) string { return "relative" }},
		{"unclean", func(_ *testing.T, p string) string { return p + "/." }},
		{"trailing_slash", func(_ *testing.T, p string) string { return p + "/" }},
		{"parent_symlink", func(t *testing.T, p string) string {
			alias := filepath.Join(testParent(t), "alias")
			must(t, os.Symlink(p, alias))
			return alias
		}},
		{"ancestor_symlink", func(t *testing.T, p string) string {
			must(t, os.Mkdir(filepath.Join(p, "child"), 0o700))
			alias := filepath.Join(testParent(t), "alias")
			must(t, os.Symlink(p, alias))
			return filepath.Join(alias, "child")
		}},
		{"parent_mode", func(t *testing.T, p string) string {
			must(t, os.Chmod(p, 0o750))
			return p
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testParent(t)
			wantLockError(t, tc.make(t, p), Ollama, ErrUnsafe)
			mustBeAbsent(t, filepath.Join(p, ".pair-control"))
			mustBeAbsent(t, filepath.Join(p, "child", ".pair-control"))
		})
	}
	for _, r := range []Resource{0, 255} {
		t.Run(fmt.Sprintf("invalid_resource_%d", r), func(t *testing.T) {
			p := testParent(t)
			wantLockError(t, p, r, ErrUnsafe)
			mustBeAbsent(t, filepath.Join(p, ".pair-control"))
		})
	}

	// Control and file fixtures are on the same volume; none can be valid on
	// unsupported volumes, where acquisition must stop before inspecting them.
	p := testParent(t)
	if !supportedFixture(t, p, Ollama) {
		return
	}
	for _, tc := range []struct {
		name string
		make func(t *testing.T, control, name, sentinel string) string
	}{
		{"control_symlink", func(t *testing.T, c, _, s string) string {
			must(t, os.Symlink(filepath.Dir(s), c))
			return c
		}},
		{"control_mode", func(t *testing.T, c, _, _ string) string {
			must(t, os.Mkdir(c, 0o750))
			must(t, os.Chmod(c, 0o750))
			return c
		}},
		{"control_regular", func(t *testing.T, c, _, _ string) string {
			must(t, os.WriteFile(c, []byte("control"), 0o600))
			return c
		}},
		{"file_symlink", func(t *testing.T, c, n, s string) string {
			must(t, os.Mkdir(c, 0o700))
			must(t, os.Symlink(s, n))
			return n
		}},
		{"file_mode", func(t *testing.T, c, n, _ string) string {
			must(t, os.Mkdir(c, 0o700))
			must(t, os.WriteFile(n, []byte("exposed"), 0o640))
			must(t, os.Chmod(n, 0o640))
			return n
		}},
		{"file_hard_link", func(t *testing.T, c, n, s string) string {
			must(t, os.Mkdir(c, 0o700))
			must(t, os.Link(s, n))
			return n
		}},
		{"file_directory", func(t *testing.T, c, n, _ string) string {
			must(t, os.Mkdir(c, 0o700))
			must(t, os.Mkdir(n, 0o700))
			return n
		}},
		{"file_fifo", func(t *testing.T, c, n, _ string) string {
			must(t, os.Mkdir(c, 0o700))
			must(t, unix.Mkfifo(n, 0o600))
			return n
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testParent(t)
			control := filepath.Join(p, ".pair-control")
			sentinelDir := testParent(t)
			sentinel := filepath.Join(sentinelDir, "sentinel")
			must(t, os.WriteFile(sentinel, []byte("untouched"), 0o600))
			entry := tc.make(t, control, filepath.Join(control, "ollama.lock"), sentinel)
			before, err := os.Lstat(entry)
			must(t, err)
			if tc.name == "file_fifo" {
				out, err := helper(t, "fifo", p).CombinedOutput()
				if !strings.Contains(string(out), "fifo helper entered\n") || err != nil {
					t.Logf("synthetic helper output: %s", out)
					t.Fatal("FIFO helper did not confirm prompt rejection")
				}
			} else {
				wantLockError(t, p, Ollama, ErrUnsafe)
			}
			after, err := os.Lstat(entry)
			must(t, err)
			if !os.SameFile(before, after) || before.Mode() != after.Mode() || before.Size() != after.Size() {
				t.Error("unsafe entry was modified or replaced")
			}
			contents, err := os.ReadFile(sentinel)
			must(t, err)
			if string(contents) != "untouched" {
				t.Error("sentinel contents changed")
			}
			mustBeAbsent(t, filepath.Join(sentinelDir, "ollama.lock"))
		})
	}
	t.Run("unsupported_filesystem", func(t *testing.T) {
		// The classification assertion also runs when this path is absent or
		// not writable. When tmpfs is available, test the real mutation boundary.
		if err := checkFilesystemType(0x01021994); !errors.Is(err, ErrUnsupported) {
			t.Errorf("tmpfs classification: %v", err)
		}
		var st unix.Statfs_t
		if unix.Statfs("/dev/shm", &st) == nil && st.Type == 0x01021994 {
			p, err := os.MkdirTemp("/dev/shm", "pair-lock-test-")
			if err == nil {
				t.Cleanup(func() { must(t, os.RemoveAll(p)) })
				wantLockError(t, p, Ollama, ErrUnsupported)
				mustBeAbsent(t, filepath.Join(p, ".pair-control"))
			}
		}
	})
	t.Run("replaced_entry", func(t *testing.T) {
		p := testParent(t)
		n := filepath.Join(p, "entry")
		must(t, os.WriteFile(n, nil, 0o600))
		dir, err := os.Open(p)
		must(t, err)
		defer dir.Close()
		file, err := os.Open(n)
		must(t, err)
		defer file.Close()
		must(t, checkEntryIdentity(int(dir.Fd()), "entry", int(file.Fd()), lockFile))
		must(t, os.Rename(n, filepath.Join(p, "old")))
		must(t, os.WriteFile(n, nil, 0o600))
		if err := checkEntryIdentity(int(dir.Fd()), "entry", int(file.Fd()), lockFile); !errors.Is(err, ErrUnsafe) {
			t.Errorf("identity check accepted a replacement: %v", err)
		}
	})
}

// checkInheritedFDs inspects only the re-executed synthetic process's
// descriptors and compares them with the three expected fixture objects.
func checkInheritedFDs(t *testing.T, parent string) {
	t.Helper()
	control := filepath.Join(parent, ".pair-control")
	paths := []string{parent, control, filepath.Join(control, "ollama.lock")}
	var held []os.FileInfo
	for _, path := range paths {
		info, err := os.Stat(path)
		must(t, err)
		held = append(held, info)
	}
	entries, err := os.ReadDir("/proc/self/fd")
	must(t, err)
	for _, entry := range entries {
		info, err := os.Stat(filepath.Join("/proc/self/fd", entry.Name()))
		if os.IsNotExist(err) { // The enumeration descriptor is already closed.
			continue
		}
		must(t, err)
		for _, expected := range held {
			if os.SameFile(info, expected) {
				t.Errorf("exec inherited descriptor for %s", expected.Name())
			}
		}
	}
}

// waitingHelper returns only after the helper signals readiness. Until
// finish closes stdin, the helper stays alive in a bounded synthetic wait.
func waitingHelper(t *testing.T, mode, parent string) func() {
	t.Helper()
	cmd := helper(t, mode, parent)
	in, err := cmd.StdinPipe()
	must(t, err)
	t.Cleanup(func() { _ = in.Close() })
	out, err := cmd.StdoutPipe()
	must(t, err)
	t.Cleanup(func() { _ = out.Close() })
	must(t, cmd.Start())
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	want := mode + " helper ready\n"
	marker := make([]byte, len(want))
	_, err = io.ReadFull(out, marker)
	if err != nil || string(marker) != want {
		t.Fatalf("%s helper did not reach its readiness barrier", mode)
	}
	return func() {
		t.Helper()
		must(t, in.Close())
		data, readErr := io.ReadAll(out)
		waitErr := cmd.Wait()
		waited = true
		must(t, readErr)
		if waitErr != nil {
			t.Logf("synthetic helper output: %s", data)
			t.Fatalf("%s helper assertions failed", mode)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustBeAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Error("unexpected entry or lookup failure")
	}
}

func testParent(t *testing.T) string {
	t.Helper()
	// Resolve the test fixture only, not paths supplied to TryLock.
	p, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// TempDir mode follows the umask; TryLock requires a private parent.
	must(t, os.Chmod(p, 0o700))
	return p
}

func helper(t *testing.T, mode, parent string) *exec.Cmd {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestLockProcess$")
	cmd.Env = append(os.Environ(), helperEnv+"="+mode, parentEnv+"="+parent)
	cmd.WaitDelay = time.Second
	return cmd
}

func supportedFixture(t *testing.T, parent string, r Resource) bool {
	t.Helper()
	var st unix.Statfs_t
	if err := unix.Statfs(parent, &st); err != nil {
		t.Fatal(err)
	}
	if st.Type != 0xef53 {
		wantLockError(t, parent, r, ErrUnsupported)
		if _, err := os.Lstat(filepath.Join(parent, ".pair-control")); !os.IsNotExist(err) {
			t.Fatal("unsupported filesystem mutated control namespace")
		}
		t.Log("verified unsupported Linux filesystem without mutation")
		return false
	}
	return true
}

func acquire(t *testing.T, parent string, r Resource) *Lock {
	t.Helper()
	if !supportedFixture(t, parent, r) {
		return nil
	}
	l, err := TryLock(parent, r)
	if err != nil {
		t.Fatalf("acquire lock: %v", err)
	}
	t.Cleanup(func() { closeLock(t, l) })
	return l
}

func wantLockError(t *testing.T, parent string, r Resource, want error) {
	t.Helper()
	l, err := TryLock(parent, r)
	if l != nil {
		closeLock(t, l)
		t.Errorf("expected %v, unexpectedly acquired lock", want)
		return
	}
	if !errors.Is(err, want) {
		t.Errorf("expected %v, got %v", want, err)
	}
}

func closeLock(t *testing.T, l *Lock) {
	t.Helper()
	if err := l.Close(); err != nil {
		t.Errorf("close lock: %v", err)
	}
}
