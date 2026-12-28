// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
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
	if err := sys.Swap(a, b); err != nil {
		t.Fatal(err)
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
}

func TestDarwinRunningFromUsesBundleBoundary(t *testing.T) {
	dir := t.TempDir()
	// The canonical executable path can differ from a spelling through /var.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	sleep, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	start := func(name string) int {
		bundle := filepath.Join(dir, name)
		writeFixture(t, bundle, "Contents/MacOS/copied sleep", string(sleep), 0o700)
		cmd := exec.Command(filepath.Join(bundle, "Contents/MacOS/copied sleep"), "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return cmd.Process.Pid
	}
	inside, outside := start("PAIR.app"), start("PAIR.app.old")
	sys := darwinSystem{}
	deadline := time.Now().Add(3 * time.Second)
	for {
		pids, err := sys.RunningFrom(filepath.Join(dir, "PAIR.app"))
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(pids, outside) {
			t.Fatal("matched outside process whose path only shares the bundle prefix")
		}
		if slices.Contains(pids, inside) {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("did not find copied sleep (pid %d): %v", inside, pids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
