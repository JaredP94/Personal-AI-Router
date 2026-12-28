// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Set-ID bits did not stick on a directory in the macOS test runs, so they are
// not covered here.
var setIDModes []modeCase

const unsupportedVolumeLog = "verified unsupported macOS filesystem without mutation"

// supportedVolume reads the volume itself, never the product's answer.
func supportedVolume(t *testing.T, path string) bool {
	t.Helper()
	var st unix.Statfs_t
	must(t, unix.Statfs(path, &st))
	return unix.ByteSliceToString(st.Fstypename[:]) == "apfs" &&
		st.Flags&unix.MNT_LOCAL != 0 && st.Flags&unix.MNT_IGNORE_OWNERSHIP == 0
}

// Real HFS+ and owners-off volumes need a disk image and have their own runs;
// a non-local APFS volume cannot be made in the test VM at all.
func testUnsupportedFilesystem(t *testing.T) {
	for _, tc := range []struct {
		name  string
		arch  string
		fs    string
		flags uint32
		want  error
	}{
		{"Apple Silicon with local APFS", "arm64", "apfs", unix.MNT_LOCAL, nil},
		{"Intel Mac with local APFS", "amd64", "apfs", unix.MNT_LOCAL, ErrUnsupported},
		{"HFS+", "arm64", "hfs", unix.MNT_LOCAL, ErrUnsupported},
		{"owners off", "arm64", "apfs", unix.MNT_LOCAL | unix.MNT_IGNORE_OWNERSHIP, ErrUnsupported},
		{"not local", "arm64", "apfs", 0, ErrUnsupported},
	} {
		if err := checkMount(tc.arch, tc.fs, tc.flags); !errors.Is(err, tc.want) {
			t.Errorf("%s classification: %v", tc.name, err)
		}
	}
}

func TestAcquireOnSupportedVolume(t *testing.T) {
	acquire(t, testParent(t), Ollama)
}

// An ancestor that can be searched but not listed must not block acquisition.
func TestSearchOnlyAncestor(t *testing.T) {
	outer := filepath.Join(testParent(t), "outer")
	inner := filepath.Join(outer, "inner")
	must(t, os.Mkdir(outer, 0o700))
	must(t, os.Chmod(outer, 0o700))
	must(t, os.Mkdir(inner, 0o700))
	must(t, os.Chmod(inner, 0o700))
	must(t, os.Chmod(outer, 0o100))
	t.Cleanup(func() { must(t, os.Chmod(outer, 0o700)) })
	if fd, err := unix.Open(outer, dirFlags, 0); !errors.Is(err, unix.EACCES) {
		if err == nil {
			_ = unix.Close(fd)
		}
		t.Fatalf("fixture ancestor is still readable: %v", err)
	}
	if acquire(t, inner, Ollama) == nil {
		return
	}
	wantLockError(t, inner, Ollama, ErrBusy)
}

// caseInsensitive asks the volume with a probe file, never the product.
func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "CaseProbe")
	must(t, os.WriteFile(probe, nil, 0o600))
	named, err := os.Stat(probe)
	must(t, err)
	other, err := os.Stat(filepath.Join(dir, "caseprobe"))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	must(t, err)
	return os.SameFile(named, other)
}

// On a case-insensitive volume a differently cased name reaches the same
// lock file, so a held lock must still exclude through it. On a case-sensitive
// volume it names another directory with its own lock.
func TestExclusionAcrossNameCase(t *testing.T) {
	parent := filepath.Join(testParent(t), "slotparent")
	must(t, os.Mkdir(parent, 0o700))
	must(t, os.Chmod(parent, 0o700))
	if acquire(t, parent, Ollama) == nil {
		return
	}
	recased := filepath.Join(filepath.Dir(parent), "SlotParent")
	if !caseInsensitive(t, filepath.Dir(parent)) {
		testSeparateNameCase(t, parent, recased)
		return
	}
	named, err := os.Stat(parent)
	must(t, err)
	other, err := os.Stat(recased)
	if err != nil || !os.SameFile(named, other) {
		t.Fatalf("fixture volume is not case-insensitive: %v", err)
	}
	wantLockError(t, recased, Ollama, ErrBusy)
	fd, err := unix.Open(filepath.Join(parent, ".PAIR-CONTROL", "OLLAMA.LOCK"), fileFlags, 0)
	must(t, err)
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Errorf("differently cased lock name was not excluded: %v", err)
	}
}

// testSeparateNameCase expects the caller to hold Ollama at parent.
func testSeparateNameCase(t *testing.T, parent, recased string) {
	t.Helper()
	mustBeAbsent(t, recased)
	must(t, os.Mkdir(recased, 0o700))
	must(t, os.Chmod(recased, 0o700))
	named, err := os.Stat(parent)
	must(t, err)
	other, err := os.Stat(recased)
	must(t, err)
	if os.SameFile(named, other) {
		t.Fatal("differently cased name is the same directory")
	}
	held := acquire(t, recased, Ollama)
	wantLockError(t, parent, Ollama, ErrBusy)
	wantLockError(t, recased, Ollama, ErrBusy)
	closeLock(t, held)
	wantLockError(t, parent, Ollama, ErrBusy)
	acquire(t, recased, Ollama)
}

// checkInheritedFDs probes every descriptor number of the re-executed
// synthetic process and compares it with the three expected fixture objects.
func checkInheritedFDs(t *testing.T, parent string) {
	t.Helper()
	control := filepath.Join(parent, ".pair-control")
	paths := []string{parent, control, filepath.Join(control, "ollama.lock")}
	held := make([]unix.Stat_t, len(paths))
	for i, path := range paths {
		must(t, unix.Stat(path, &held[i]))
	}
	var limit unix.Rlimit
	must(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &limit))
	if limit.Cur > 1<<20 {
		t.Fatalf("descriptor limit too large to probe: %d", limit.Cur)
	}
	matches := func() []string {
		var found []string
		for fd := range int(limit.Cur) {
			var st unix.Stat_t
			if unix.Fstat(fd, &st) != nil {
				continue // Closed, or a kind that cannot be a fixture object.
			}
			for i := range held {
				if st.Dev == held[i].Dev && st.Ino == held[i].Ino {
					found = append(found, paths[i])
				}
			}
		}
		return found
	}
	for _, path := range matches() {
		t.Errorf("exec inherited descriptor for %s", filepath.Base(path))
	}
	// Prove the probe can see a descriptor before trusting an empty result.
	own, err := unix.Open(parent, dirFlags, 0)
	must(t, err)
	defer unix.Close(own)
	if len(matches()) != 1 {
		t.Error("descriptor probe did not find a known descriptor")
	}
}
