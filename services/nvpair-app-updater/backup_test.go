// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

var sampleSettings = []string{
	"settings.json", "node-id.json", "engine-settings-operations.json",
	"proxy-port.json", "lmstudio-proxy-port.json", "omlx-proxy-port.json", "llamacpp-proxy-port.json",
	"cluster/nodes.json", "configs/config.json", "engines/config.json", "engine-bin/engine-state.json", "engine-bin/lmstudio-load-profiles.json",
	".pair-control/engine-settings-operations.json.initialized",
	"engine-bin/.pair-control/engine-state.json.initialized",
}

var notSettings = []string{"engine-bin/ollama/bin", "logs/a.log", "session/x", "updates/x.dmg", "workloads-history.json"}

func TestBackupCopiesOnlySettings(t *testing.T) {
	dataDir := t.TempDir()
	backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
	for _, files := range [][]string{sampleSettings, notSettings} {
		for _, path := range files {
			writeFixture(t, dataDir, path, path, 0o644)
		}
	}
	if err := backupSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{".": true, "cluster": true, "configs": true, "engines": true, "engine-bin": true, ".pair-control": true, "engine-bin/.pair-control": true, "manifest.json": false, "complete": false}
	for _, path := range sampleSettings {
		want[path] = false
	}
	got := map[string]bool{}
	if err := filepath.WalkDir(backupDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(backupDir, path)
		if err != nil {
			return err
		}
		got[rel] = entry.IsDir()
		mode := fs.FileMode(0o600)
		if entry.IsDir() {
			mode = 0o700
		}
		assertMode(t, path, mode)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("backup tree = %v; want %v", got, want)
	}
	for _, path := range sampleSettings {
		assertFile(t, backupDir, path, path, 0o600)
	}
}

func TestRestoreReturnsExactSettings(t *testing.T) {
	dataDir, backupDir := restoreFixture(t)
	if err := restoreSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	assertRestored(t, dataDir)
}

func TestRestoreCanRepeatAfterInterruption(t *testing.T) {
	for n := 1; n <= len(sampleSettings); n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			dataDir, backupDir := restoreFixture(t)
			interrupted := errors.New("interrupted")
			seen := 0
			err := restoreSettingsWithHook(dataDir, backupDir, func(path string) error {
				seen++
				if seen == n {
					return interrupted
				}
				return nil
			})
			if !errors.Is(err, interrupted) || seen != n {
				t.Fatalf("restore = %v after %d paths; wanted interruption after %d", err, seen, n)
			}
			if err := restoreSettings(dataDir, backupDir); err != nil {
				t.Fatal(err)
			}
			assertRestored(t, dataDir)
		})
	}
}

func TestIncompleteBackupIsNotRestored(t *testing.T) {
	dataDir, backupDir := restoreFixture(t)
	if err := os.Remove(filepath.Join(backupDir, "complete")); err != nil {
		t.Fatal(err)
	}
	if err := restoreSettings(dataDir, backupDir); err == nil {
		t.Fatal("restored incomplete backup")
	}
	assertMutated(t, dataDir)
	// A subsequent backup can replace the incomplete one, but a completed
	// backup must survive another call without capturing newer settings.
	if err := backupSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, dataDir, "settings.json", "post-backup", 0o600)
	if err := backupSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	if err := restoreSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	assertMutated(t, dataDir)
}

func TestIncompleteBackupRefusesSymlinkParent(t *testing.T) {
	dataDir, outside := t.TempDir(), t.TempDir()
	backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, outside, "engine-state.json", "outside engine", 0o644)
	linkFixture(t, outside, filepath.Join(backupDir, "engine-bin"))
	if err := backupSettings(dataDir, backupDir); err == nil {
		t.Error("accepted a symlink parent in the incomplete backup")
	}
	assertFile(t, outside, "engine-state.json", "outside engine", 0o644)
}

func TestSymlinksAreLeftAlone(t *testing.T) {
	dataDir, outside := t.TempDir(), t.TempDir()
	backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
	writeFixture(t, outside, "settings.json", "outside", 0o644)
	writeFixture(t, outside, "engine-state.json", "outside engine", 0o644)
	link := filepath.Join(dataDir, "settings.json")
	target := filepath.Join(outside, "settings.json")
	linkFixture(t, target, link)
	linkFixture(t, outside, filepath.Join(dataDir, "engine-bin"))
	if err := backupSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, backupDir, "settings.json")
	assertAbsent(t, backupDir, "engine-bin")
	lateLink := filepath.Join(dataDir, "node-id.json")
	linkFixture(t, target, lateLink)
	if err := restoreSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{link: target, lateLink: target, filepath.Join(dataDir, "engine-bin"): outside} {
		if got, err := os.Readlink(path); err != nil || got != want {
			t.Fatalf("readlink: %q, %v; want %q", got, err, want)
		}
	}
	assertFile(t, outside, "settings.json", "outside", 0o644)
	assertFile(t, outside, "engine-state.json", "outside engine", 0o644)
}

func TestRestoreUndoesLoadProfileChanges(t *testing.T) {
	const name = "engine-bin/lmstudio-load-profiles.json"
	cases := []struct {
		label         string
		before, after string // "" means no file
	}{
		{"changed", "old", "new"},
		{"deleted", "old", ""},
		{"first created", "", "new"},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			dataDir := t.TempDir()
			backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
			writeFixture(t, dataDir, "engine-bin/ollama/bin", "bin", 0o644)
			if c.before != "" {
				writeFixture(t, dataDir, name, c.before, 0o600)
			}
			if err := backupSettings(dataDir, backupDir); err != nil {
				t.Fatal(err)
			}
			if c.after != "" {
				writeFixture(t, dataDir, name, c.after, 0o600)
			} else if err := os.Remove(filepath.Join(dataDir, name)); err != nil {
				t.Fatal(err)
			}
			if err := restoreSettings(dataDir, backupDir); err != nil {
				t.Fatal(err)
			}
			if c.before == "" {
				assertAbsent(t, dataDir, name)
			} else {
				assertFile(t, dataDir, name, c.before, 0o600)
			}
		})
	}
}

func restoreFixture(t *testing.T) (dataDir, backupDir string) {
	t.Helper()
	dataDir = t.TempDir()
	backupDir = filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
	for _, path := range sampleSettings {
		if path != "proxy-port.json" {
			writeFixture(t, dataDir, path, path, 0o640)
		}
	}
	for _, path := range notSettings {
		writeFixture(t, dataDir, path, path, 0o644)
	}
	if err := os.Chmod(filepath.Join(dataDir, "cluster"), 0o751); err != nil {
		t.Fatal(err)
	}
	if err := backupSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dataDir, "node-id.json")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"settings.json", "cluster/new.json", "proxy-port.json", "engine-bin/ollama/bin"} {
		writeFixture(t, dataDir, path, "new", 0o600)
	}
	return dataDir, backupDir
}

func assertRestored(t *testing.T, dataDir string) {
	t.Helper()
	for _, path := range sampleSettings {
		if path != "proxy-port.json" {
			assertFile(t, dataDir, path, path, 0o640)
		}
	}
	assertMode(t, filepath.Join(dataDir, "cluster"), 0o751)
	assertAbsent(t, dataDir, "cluster/new.json")
	assertAbsent(t, dataDir, "proxy-port.json")
	for _, path := range notSettings {
		if path == "engine-bin/ollama/bin" {
			assertFile(t, dataDir, path, "new", 0o600)
		} else {
			assertFile(t, dataDir, path, path, 0o644)
		}
	}
}

func assertMutated(t *testing.T, dataDir string) {
	t.Helper()
	assertAbsent(t, dataDir, "node-id.json")
	for _, path := range []string{"settings.json", "cluster/new.json", "proxy-port.json", "engine-bin/ollama/bin"} {
		assertFile(t, dataDir, path, "new", 0o600)
	}
}

func writeFixture(t *testing.T, dir, name, contents string, mode fs.FileMode) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func linkFixture(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func assertFile(t *testing.T, dir, name, contents string, mode fs.FileMode) {
	t.Helper()
	path := filepath.Join(dir, name)
	b, err := os.ReadFile(path)
	if err != nil || string(b) != contents {
		t.Fatalf("%s = %q, %v; want %q", name, b, err, contents)
	}
	assertMode(t, path, mode)
}

func assertMode(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != mode {
		t.Fatalf("%s mode = %o; want %o", path, got, mode)
	}
}

func assertAbsent(t *testing.T, dir, name string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s should be absent: %v", name, err)
	}
}
