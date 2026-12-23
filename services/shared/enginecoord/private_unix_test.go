// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func modeOf(t *testing.T, path string) uint32 {
	t.Helper()
	var st unix.Stat_t
	must(t, unix.Lstat(path, &st))
	return uint32(st.Mode) & 0o7777
}

func makeDir(t *testing.T, path string, mode uint32) string {
	t.Helper()
	must(t, os.MkdirAll(path, 0o700))
	must(t, unix.Chmod(path, mode))
	if got := modeOf(t, path); got != mode {
		t.Fatalf("fixture mode = %o, want %o", got, mode)
	}
	return path
}

type modeCase struct {
	name string
	mode uint32
}

type fakeUser struct{ root, home, config string }

// privateFixture points home and the configuration directory into the test
// tree. On an unsupported volume it checks the refusal instead.
func privateFixture(t *testing.T) (fakeUser, bool) {
	t.Helper()
	root := testParent(t)
	if !supportedVolume(t, root) {
		data := makeDir(t, filepath.Join(root, "data"), 0o755)
		if err := MakePrivate(data); !errors.Is(err, ErrUnsupported) {
			t.Errorf("unsupported volume: %v", err)
		}
		if modeOf(t, data) != 0o755 {
			t.Error("unsupported volume mode changed")
		}
		if !t.Failed() {
			t.Log(unsupportedVolumeLog)
		}
		return fakeUser{}, false
	}
	u := fakeUser{root: root, home: filepath.Join(root, "users", "me")}
	t.Setenv("HOME", u.home)
	t.Setenv("XDG_CONFIG_HOME", "")
	config, err := os.UserConfigDir()
	must(t, err)
	u.config = config
	must(t, os.MkdirAll(u.config, 0o700))
	return u, true
}

func TestMakePrivateRepairs(t *testing.T) {
	for _, tc := range append([]modeCase{
		{"group", 0o750}, {"other", 0o705}, {"common", 0o755}, {"open", 0o777},
		{"search only", 0o701}, {"sticky", 0o1700},
	}, setIDModes...) {
		t.Run(tc.name, func(t *testing.T) {
			u, ok := privateFixture(t)
			if !ok {
				return
			}
			parent := makeDir(t, u.config, 0o755)
			dir := makeDir(t, filepath.Join(parent, "pair"), 0o700)
			child := makeDir(t, filepath.Join(dir, "child"), 0o755)
			file := filepath.Join(dir, "file")
			must(t, os.WriteFile(file, nil, 0o600))
			must(t, os.Chmod(file, 0o644))
			// Set-ID bits stick only when the file group is one of ours.
			must(t, os.Chown(dir, -1, os.Getegid()))
			must(t, unix.Chmod(dir, tc.mode))
			if modeOf(t, dir) != tc.mode {
				t.Fatalf("fixture mode = %o", modeOf(t, dir))
			}
			if err := MakePrivate(dir); err != nil {
				t.Fatalf("make private: %v", err)
			}
			if got := modeOf(t, dir); got != 0o700 {
				t.Errorf("mode = %o", got)
			}
			if modeOf(t, parent) != 0o755 || modeOf(t, child) != 0o755 || modeOf(t, file) != 0o644 {
				t.Error("a parent or child mode changed")
			}
			acquire(t, dir, Ollama)
		})
	}
}

// ctime moves on any chmod, even one that keeps the mode.
func TestMakePrivateLeavesPrivateUnchanged(t *testing.T) {
	for _, mode := range []uint32{0o700, 0o500} {
		u, ok := privateFixture(t)
		if !ok {
			return
		}
		dir := makeDir(t, filepath.Join(u.config, "pair"), mode)
		t.Cleanup(func() { must(t, os.Chmod(dir, 0o700)) })
		var before, after unix.Stat_t
		must(t, unix.Lstat(dir, &before))
		time.Sleep(20 * time.Millisecond)
		if err := MakePrivate(dir); err != nil {
			t.Fatalf("private directory: %v", err)
		}
		must(t, unix.Lstat(dir, &after))
		if before.Mode != after.Mode || before.Ctim != after.Ctim {
			t.Errorf("private directory with mode %o was changed", mode)
		}
	}
}

func wantRefused(t *testing.T, path string, want error) {
	t.Helper()
	var before, after unix.Stat_t
	lookup := unix.Stat(path, &before)
	if err := MakePrivate(path); !errors.Is(err, want) {
		t.Errorf("expected %v, got %v", want, err)
	}
	if now := unix.Stat(path, &after); now != lookup {
		t.Error("refused path appeared or disappeared")
	}
	if before.Mode != after.Mode {
		t.Errorf("refused path mode changed to %o", uint32(after.Mode)&0o7777)
	}
}

// Home, the configuration directory and everything above them hold other
// applications' data, whatever name reaches them.
func TestMakePrivateProtectsUserDirectories(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(*testing.T, fakeUser) string
	}{
		{"home", func(_ *testing.T, u fakeUser) string { return u.home }},
		{"above home", func(_ *testing.T, u fakeUser) string { return filepath.Dir(u.home) }},
		{"config", func(_ *testing.T, u fakeUser) string { return u.config }},
		{"above config", func(_ *testing.T, u fakeUser) string { return filepath.Dir(u.config) }},
		{"private home", func(t *testing.T, u fakeUser) string { return makeDir(t, u.home, 0o700) }},
		{"home through a link", func(t *testing.T, u fakeUser) string {
			alias := filepath.Join(u.root, "alias")
			must(t, os.Symlink(u.home, alias))
			t.Setenv("HOME", alias)
			return u.home
		}},
		{"above a linked home", func(t *testing.T, u fakeUser) string {
			alias := filepath.Join(u.root, "alias")
			must(t, os.Symlink(u.home, alias))
			t.Setenv("HOME", alias)
			return filepath.Dir(u.home)
		}},
		// Only the ancestors of the name itself reach this folder.
		{"holds the home link", func(t *testing.T, u fakeUser) string {
			holder := makeDir(t, filepath.Join(u.root, "holder"), 0o755)
			alias := filepath.Join(holder, "me")
			must(t, os.Symlink(u.home, alias))
			t.Setenv("HOME", alias)
			return holder
		}},
		{"above a linked config", func(t *testing.T, u fakeUser) string {
			outside := makeDir(t, filepath.Join(u.root, "outside"), 0o755)
			target := makeDir(t, filepath.Join(outside, "conf"), 0o755)
			must(t, os.Remove(u.config))
			must(t, os.Symlink(target, u.config))
			return outside
		}},
		// A dangling link cannot be resolved, so the folder it points into
		// cannot be compared and the request is refused.
		{"above a dangling config link", func(t *testing.T, u fakeUser) string {
			outside := makeDir(t, filepath.Join(u.root, "outside"), 0o755)
			must(t, os.Remove(u.config))
			must(t, os.Symlink(filepath.Join(outside, "missing"), u.config))
			return outside
		}},
		{"above a dangling config parent link", func(t *testing.T, u fakeUser) string {
			outside := makeDir(t, filepath.Join(u.root, "outside"), 0o755)
			parent := filepath.Dir(u.config)
			must(t, os.Remove(u.config))
			must(t, os.Remove(parent))
			must(t, os.Symlink(filepath.Join(outside, "missing"), parent))
			return outside
		}},
		{"above missing directories", func(t *testing.T, u fakeUser) string {
			other := makeDir(t, filepath.Join(u.root, "other"), 0o755)
			t.Setenv("HOME", filepath.Join(other, "missing", "me"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(other, "missing", "conf"))
			return other
		}},
		{"no home", func(t *testing.T, u fakeUser) string {
			t.Setenv("HOME", "")
			return makeDir(t, filepath.Join(u.root, "plain"), 0o755)
		}},
		// Cleaning such a name can leave the directory the system would use.
		{"home with a parent component", func(t *testing.T, u fakeUser) string {
			t.Setenv("HOME", u.root+"/users/absent/../me")
			t.Setenv("XDG_CONFIG_HOME", makeDir(t, filepath.Join(u.root, "xdg"), 0o700))
			return makeDir(t, filepath.Join(u.root, "plain"), 0o755)
		}},
		{"relative home", func(t *testing.T, u fakeUser) string {
			t.Setenv("HOME", "relative/home")
			return makeDir(t, filepath.Join(u.root, "plain"), 0o755)
		}},
		// Refused by the owner check, not by the ancestor rule.
		{"filesystem root", func(_ *testing.T, _ fakeUser) string { return "/" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, ok := privateFixture(t)
			if !ok {
				return
			}
			must(t, os.Chmod(u.home, 0o755))
			must(t, os.Chmod(filepath.Dir(u.home), 0o755))
			must(t, os.Chmod(u.config, 0o755))
			wantRefused(t, tc.make(t, u), ErrUnsafe)
		})
	}
}

func TestMakePrivatePathRules(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(t *testing.T, u fakeUser, dir string) string
	}{
		{"missing", func(_ *testing.T, u fakeUser, _ string) string { return filepath.Join(u.root, "absent") }},
		{"regular file", func(t *testing.T, u fakeUser, _ string) string {
			file := filepath.Join(u.root, "file")
			must(t, os.WriteFile(file, nil, 0o600))
			must(t, os.Chmod(file, 0o644))
			return file
		}},
		{"symlink", func(t *testing.T, u fakeUser, dir string) string {
			alias := filepath.Join(u.root, "alias")
			must(t, os.Symlink(dir, alias))
			return alias
		}},
		{"symlink ancestor", func(t *testing.T, u fakeUser, dir string) string {
			alias := filepath.Join(u.root, "alias")
			must(t, os.Symlink(filepath.Dir(dir), alias))
			return filepath.Join(alias, filepath.Base(dir))
		}},
		{"unclean", func(_ *testing.T, _ fakeUser, dir string) string { return dir + "/." }},
		{"trailing slash", func(_ *testing.T, _ fakeUser, dir string) string { return dir + "/" }},
		{"relative", func(t *testing.T, _ fakeUser, dir string) string {
			t.Chdir(filepath.Dir(dir))
			return filepath.Base(dir)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, ok := privateFixture(t)
			if !ok {
				return
			}
			dir := makeDir(t, filepath.Join(u.root, "holder", "data"), 0o755)
			wantRefused(t, tc.make(t, u, dir), ErrUnsafe)
			if modeOf(t, dir) != 0o755 {
				t.Error("target mode changed")
			}
		})
	}
	t.Run("another owner", func(t *testing.T) {
		if _, ok := privateFixture(t); !ok {
			return
		}
		var st unix.Stat_t
		must(t, unix.Stat("/usr", &st))
		if int(st.Uid) == os.Geteuid() {
			t.Fatal("fixture directory is owned by the test user")
		}
		want := ErrUnsafe
		if !supportedVolume(t, "/usr") {
			want = ErrUnsupported
		}
		wantRefused(t, "/usr", want)
	})
}

// The name is confirmed before and after the change, so a substitute is never
// touched and never reported as repaired.
func TestMakePrivateConfirmsName(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "before change"
		if changed {
			name = "after change"
		}
		t.Run(name, func(t *testing.T) {
			u, ok := privateFixture(t)
			if !ok {
				return
			}
			dir := makeDir(t, filepath.Join(u.root, "data"), 0o755)
			moved := filepath.Join(u.root, "moved")
			swapped := false
			err := makePrivate(dir, func(at bool) {
				if at != changed {
					return
				}
				swapped = true
				must(t, os.Rename(dir, moved))
				makeDir(t, dir, 0o755)
			})
			if !swapped || !errors.Is(err, ErrUnsafe) {
				t.Fatalf("substituted directory was accepted: %v", err)
			}
			want := uint32(0o755)
			if changed {
				want = 0o700
			}
			if modeOf(t, moved) != want || modeOf(t, dir) != 0o755 {
				t.Error("unexpected mode after substitution")
			}
		})
	}
}
