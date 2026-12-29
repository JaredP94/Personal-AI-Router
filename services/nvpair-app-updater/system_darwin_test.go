// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDarwinSwap(t *testing.T) {
	dir := t.TempDir()
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	if kind := strings.TrimRight(string(fs.Fstypename[:]), "\x00"); kind != "apfs" {
		t.Fatalf("Swap test needs APFS, got %s", kind)
	}
	a, b := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	writeFixture(t, a, "value", "first", 0o600)
	writeFixture(t, b, "value", "second", 0o600)
	sys := darwinSystem{}
	identity := func(path string) AppIdentity {
		t.Helper()
		id, err := sys.Identity(path)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first, second := identity(a), identity(b)
	if !first.valid() || !second.valid() || first == second {
		t.Fatalf("identities %v and %v do not tell the folders apart", first, second)
	}
	if err := sys.Swap(a, b); err != nil {
		t.Fatal(err)
	}
	if identity(a) != second || identity(b) != first {
		t.Fatal("the exchange did not keep the folder identities")
	}
	assertFile(t, a, "value", "second", 0o600)
	assertFile(t, b, "value", "first", 0o600)
	missing := filepath.Join(dir, "missing")
	if err := sys.Swap(a, missing); err == nil {
		t.Fatal("Swap accepted a missing side")
	}
	assertFile(t, a, "value", "second", 0o600)
	assertFile(t, b, "value", "first", 0o600)
	assertAbsent(t, dir, "missing")
	if identity(missing) != (AppIdentity{}) {
		t.Fatal("a missing folder has an identity")
	}
	// A hand install makes a new folder at the same path. The replaced one is
	// kept aside so that its inode cannot be reused.
	kept := identity(a)
	if err := os.Rename(a, filepath.Join(dir, "aside")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, a, "value", "second", 0o600)
	if identity(a) == kept {
		t.Fatal("a new folder kept the old identity")
	}
}

func TestDarwinProcessQueryOmitsItself(t *testing.T) {
	self := os.Getpid()
	path, err := processPath(self)
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Dir(path)
	pids, err := (darwinSystem{}).RunningFrom(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pids, self) {
		t.Fatal("the exchange guard incorrectly ignored its own location")
	}
	var out bytes.Buffer
	if err := writeAppProcesses(&out, bundle); err != nil {
		t.Fatal(err)
	}
	for dec := json.NewDecoder(&out); ; {
		var p appProcess
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if p.PID == self {
			t.Fatal("the read-only command included itself")
		}
	}
}

func TestDarwinRunningFromUsesBundleBoundary(t *testing.T) {
	if os.Getenv("PAIR_UPDATER_PROCESS_TEST") == "sleep" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	// The kernel reports a canonical executable path, not an alias through /var.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(dir, "PAIR.app")
	sibling := filepath.Join(dir, "PAIR.app.old")
	const relative = "./Contents/MacOS/nvpair copy"
	inside := filepath.Join(app, relative)
	outside := filepath.Join(sibling, relative)
	writeFixture(t, app, relative, string(binary), 0700)
	writeFixture(t, sibling, relative, string(binary), 0700)
	link := filepath.Join(dir, "link")
	linkFixture(t, inside, link)
	start := func(path, cwd, argv0 string) int {
		t.Helper()
		cmd := exec.Command(path, "-test.run=^TestDarwinRunningFromUsesBundleBoundary$")
		cmd.Dir = cwd
		if argv0 != "" {
			cmd.Args[0] = argv0
		}
		cmd.Env = append(os.Environ(), "PAIR_UPDATER_PROCESS_TEST=sleep")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd.Process.Pid
	}
	want := []int{start(inside, "", ""), start(relative, app, ""), start(inside, "", "nvpair"), start(link, "", "")}
	unwanted := start(outside, "", "")
	requireProcesses := func(bundle, path string, want []int) {
		t.Helper()
		sys := darwinSystem{}
		pids, err := sys.RunningFrom(bundle)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(want)
		slices.Sort(pids)
		if !slices.Equal(pids, want) {
			t.Fatalf("%s: got %v; want %v (outside pid %d)", bundle, pids, want, unwanted)
		}
		// The read-only command path writes complete JSON lines with identity.
		var out bytes.Buffer
		if err := writeAppProcesses(&out, bundle); err != nil {
			t.Fatal(err)
		}
		rows := json.NewDecoder(&out)
		var got []int
		for {
			var p appProcess
			if err := rows.Decode(&p); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if p.Path != path || int(p.UID) != os.Geteuid() {
				t.Fatalf("wrong process metadata: %+v", p)
			}
			got = append(got, p.PID)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("JSON contains pids %v, want %v", got, want)
		}
	}
	requireProcesses(app, inside, want)
	moved := filepath.Join(dir, ".PAIR-update-0123456789abcdef.app")
	if err := os.Rename(app, moved); err != nil {
		t.Fatal(err)
	}
	requireProcesses(app, inside, nil)
	requireProcesses(moved, filepath.Join(moved, relative), want)
}

func TestDarwinBundleVersion(t *testing.T) {
	const plist = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>CFBundleShortVersionString</key><string>1.4.1</string></dict></plist>
`
	for _, c := range []struct {
		name, version string
		fails         bool
		setup         func(t *testing.T, app string)
	}{
		{name: "missing app", setup: func(*testing.T, string) {}},
		{name: "missing Contents", setup: func(t *testing.T, app string) {
			if err := os.Mkdir(app, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "missing Info.plist", setup: func(t *testing.T, app string) {
			if err := os.MkdirAll(filepath.Join(app, "Contents"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unreadable plist", fails: true, setup: func(t *testing.T, app string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			writeFixture(t, app, "Contents/Info.plist", plist, 0o000)
		}},
		{name: "broken plist", fails: true, setup: func(t *testing.T, app string) {
			writeFixture(t, app, "Contents/Info.plist", "not a plist {", 0o600)
		}},
		{name: "good plist", version: "1.4.1", setup: func(t *testing.T, app string) {
			writeFixture(t, app, "Contents/Info.plist", plist, 0o600)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			app := filepath.Join(t.TempDir(), "PAIR.app")
			c.setup(t, app)
			version, err := (darwinSystem{}).BundleVersion(app, time.Now().Add(10*time.Second))
			if (err != nil) != c.fails {
				t.Fatalf("error %v, want failure %t", err, c.fails)
			}
			if !c.fails && version != c.version {
				t.Fatalf("version %q, want %q", version, c.version)
			}
		})
	}
}
