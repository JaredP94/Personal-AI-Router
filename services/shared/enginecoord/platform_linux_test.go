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

var setIDModes = []modeCase{{"setgid", 0o2700}, {"setuid", 0o4700}}

const unsupportedVolumeLog = "verified unsupported Linux filesystem without mutation"

// supportedVolume reads the volume itself, never the product's answer.
func supportedVolume(t *testing.T, path string) bool {
	t.Helper()
	var st unix.Statfs_t
	must(t, unix.Statfs(path, &st))
	return st.Type == 0xef53
}

func testUnsupportedFilesystem(t *testing.T) {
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
}

// With the configuration directory in another tree, only the home rule can
// refuse the first two; the last is refused because no home can be found.
func TestMakePrivateProtectsHomeApartFromConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(*testing.T, fakeUser) string
	}{
		{"home", func(_ *testing.T, u fakeUser) string { return u.home }},
		{"above home", func(_ *testing.T, u fakeUser) string { return filepath.Dir(u.home) }},
		{"no home", func(t *testing.T, u fakeUser) string {
			t.Setenv("HOME", "")
			return makeDir(t, filepath.Join(u.root, "plain"), 0o755)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, ok := privateFixture(t)
			if !ok {
				return
			}
			t.Setenv("XDG_CONFIG_HOME", makeDir(t, filepath.Join(u.root, "xdg", "conf"), 0o700))
			must(t, os.Chmod(u.home, 0o755))
			must(t, os.Chmod(filepath.Dir(u.home), 0o755))
			wantRefused(t, tc.make(t, u), ErrUnsafe)
		})
	}
}

// Only Linux takes the configuration directory from a variable of its own.
func TestMakePrivateRefusesParentComponentInConfig(t *testing.T) {
	u, ok := privateFixture(t)
	if !ok {
		return
	}
	t.Setenv("XDG_CONFIG_HOME", u.root+"/xdg/absent/../conf")
	wantRefused(t, makeDir(t, filepath.Join(u.root, "plain"), 0o755), ErrUnsafe)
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
