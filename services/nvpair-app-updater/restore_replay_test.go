// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const replayScratch = ".pair-settings-restore"

func TestRestoreReadOnlyReplay(t *testing.T) {
	if uid := os.Geteuid(); uid <= 0 {
		t.Fatalf("read-only restore must run as an ordinary user (euid=%d)", uid)
	}
	for _, types := range []struct {
		name                       string
		originalDir, postUpdateDir bool
	}{
		{"folder-to-folder", true, true},
		{"folder-to-file", false, true},
		{"file-to-folder", true, false},
	} {
		for _, stop := range []string{"none", "before-retirement", "between-renames", "before-final-mode", "after-publication"} {
			t.Run(types.name+"/"+stop, func(t *testing.T) {
				dataDir := t.TempDir()
				backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
				scratch := filepath.Join(dataDir, replayScratch)
				live := filepath.Join(dataDir, "cluster")
				// Register cleanup before making any directory read-only.
				t.Cleanup(func() {
					if err := filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
						if err == nil && d.IsDir() {
							return os.Chmod(path, 0o700)
						}
						return err
					}); err != nil {
						t.Error(err)
					}
				})
				put := func(path, content string, dir bool, rootMode fs.FileMode) {
					if dir {
						writeFixture(t, path, "nested/value", content, 0o640)
						chmodFixture(t, filepath.Join(path, "nested"), 0o555)
						chmodFixture(t, path, rootMode)
					} else {
						writeFixture(t, filepath.Dir(path), filepath.Base(path), content, 0o640)
					}
				}
				put(live, "original", types.originalDir, 0o555)
				writeFixture(t, dataDir, "engine-bin/engine-state.json", "original later path", 0o640)
				if err := backupSettings(dataDir, backupDir); err != nil {
					t.Fatal(err)
				}
				// Move the fixture out of the live name without deleting a read-only tree.
				// macOS 15 refuses to rename a directory its owner cannot write.
				if types.originalDir {
					chmodFixture(t, live, 0o755)
				}
				if err := os.Rename(live, filepath.Join(dataDir, "unrelated")); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, dataDir, "engine-bin/engine-state.json", "updated later path", 0o600)
				// Materialize the on-disk states a kill leaves, without letting a
				// return through restorePath's deferred cleanup erase the evidence.
				switch stop {
				case "none":
					put(live, "updated", types.postUpdateDir, 0o555)
				case "before-retirement":
					put(live, "updated", types.postUpdateDir, 0o755)
					put(filepath.Join(scratch, "replacement"), "original", types.originalDir, 0o700)
				case "between-renames":
					put(filepath.Join(scratch, "previous"), "updated", types.postUpdateDir, 0o755)
					put(filepath.Join(scratch, "replacement"), "original", types.originalDir, 0o700)
				case "before-final-mode", "after-publication":
					put(filepath.Join(scratch, "previous"), "updated", types.postUpdateDir, 0o755)
					rootMode := fs.FileMode(0o700)
					if stop == "after-publication" {
						rootMode = 0o555
					}
					put(live, "original", types.originalDir, rootMode)
				}
				if err := restoreSettings(dataDir, backupDir); err != nil {
					t.Fatal(err)
				}
				if types.originalDir {
					assertFile(t, live, "nested/value", "original", 0o640)
					assertMode(t, filepath.Join(live, "nested"), 0o555)
					assertMode(t, live, 0o555)
				} else {
					assertFile(t, dataDir, "cluster", "original", 0o640)
				}
				assertFile(t, dataDir, "engine-bin/engine-state.json", "original later path", 0o640)
				assertAbsent(t, dataDir, replayScratch)
				assertAbsent(t, dataDir, "engine-bin/"+replayScratch)
			})
		}
	}
}

func TestRestoreClearsOnlyExactScratch(t *testing.T) {
	dataDir := t.TempDir()
	backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
	writeFixture(t, dataDir, "settings.json", "unchanged", 0o640)
	if err := backupSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	if err := restoreSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, dataDir, "engine-bin")
	for _, parent := range []string{dataDir, filepath.Join(dataDir, "engine-bin")} {
		writeFixture(t, parent, replayScratch+"/previous", "leftover", 0o600)
		writeFixture(t, parent, replayScratch+"-lookalike/value", "keep", 0o644)
	}
	if err := restoreSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	for _, parent := range []string{dataDir, filepath.Join(dataDir, "engine-bin")} {
		assertAbsent(t, parent, replayScratch)
		assertFile(t, parent, replayScratch+"-lookalike/value", "keep", 0o644)
	}
	assertFile(t, dataDir, "settings.json", "unchanged", 0o640)
	assertAbsent(t, dataDir, "engine-bin/engine-state.json")
}

func TestRestoreRefusesUnsafeScratch(t *testing.T) {
	for _, parent := range []string{".", "engine-bin"} {
		for _, kind := range []string{"link", "file"} {
			t.Run(parent+"/"+kind, func(t *testing.T) {
				dataDir, outside := t.TempDir(), t.TempDir()
				backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
				writeFixture(t, dataDir, "settings.json", "original", 0o640)
				if err := backupSettings(dataDir, backupDir); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, dataDir, "settings.json", "updated", 0o600)
				writeFixture(t, outside, "value", "keep", 0o640)
				name := filepath.Join(parent, replayScratch)
				if kind == "link" {
					if err := os.MkdirAll(filepath.Join(dataDir, parent), 0o700); err != nil {
						t.Fatal(err)
					}
					linkFixture(t, outside, filepath.Join(dataDir, name))
				} else {
					writeFixture(t, dataDir, name, "do not delete", 0o640)
				}
				if err := restoreSettings(dataDir, backupDir); err == nil {
					t.Error("restore accepted unsafe scratch")
				}
				if kind == "link" {
					if got, err := os.Readlink(filepath.Join(dataDir, name)); err != nil || got != outside {
						t.Fatalf("scratch link changed: %q, %v", got, err)
					}
				} else {
					assertFile(t, dataDir, name, "do not delete", 0o640)
				}
				assertFile(t, outside, "value", "keep", 0o640)
				assertFile(t, dataDir, "settings.json", "updated", 0o600)
			})
		}
	}
}

func TestBackupAndRestoreRefuseLinkedUpdateDirs(t *testing.T) {
	const id = "0123456789abcdef"
	for _, name := range []string{"app-update", "app-update/" + id} {
		t.Run(name, func(t *testing.T) {
			dataDir, outside := t.TempDir(), t.TempDir()
			outsideBackup := filepath.Join(outside, "app-update", id, "backup")
			linkedBackup := filepath.Join(dataDir, "app-update", id, "backup")
			writeFixture(t, outside, "settings.json", "outside", 0o640)
			if err := backupSettings(outside, outsideBackup); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dataDir, name)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			linkFixture(t, filepath.Join(outside, name), link)
			writeFixture(t, dataDir, "settings.json", "live", 0o640)
			if err := restoreSettings(dataDir, linkedBackup); err == nil {
				t.Error("restore accepted linked update directory")
			}
			if err := backupSettings(dataDir, linkedBackup); err == nil {
				t.Error("backup accepted linked completed update directory")
			}
			assertFile(t, dataDir, "settings.json", "live", 0o640)
			if err := os.Remove(filepath.Join(outsideBackup, "complete")); err != nil {
				t.Fatal(err)
			}
			if err := backupSettings(dataDir, linkedBackup); err == nil {
				t.Error("backup accepted linked incomplete update directory")
			}
			assertFile(t, outsideBackup, "settings.json", "outside", 0o600)
			assertAbsent(t, outsideBackup, "complete")
			if err := os.Rename(outsideBackup, outsideBackup+"-saved"); err != nil {
				t.Fatal(err)
			}
			if err := backupSettings(dataDir, linkedBackup); err == nil {
				t.Error("backup accepted linked update directory on first run")
			}
			if _, err := os.Stat(outsideBackup); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("created an outside backup: %v", err)
			}
		})
	}
}

func TestRestoreRetiredTreeBeyondPathLimit(t *testing.T) {
	limit := 4096
	if runtime.GOOS == "darwin" {
		limit = 1024
	} else if runtime.GOOS != "linux" {
		t.Skip("test requires the Linux or macOS pathname limit")
	}
	dataDir := t.TempDir()
	backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
	writeFixture(t, dataDir, "cluster/value", "original", 0o640)
	if err := backupSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dataDir, "cluster")
	deep := live
	for limit-16-len(deep) > 200 {
		deep = filepath.Join(deep, strings.Repeat("d", 180))
	}
	deep = filepath.Join(deep, strings.Repeat("d", limit-16-len(deep)-1))
	writeFixture(t, deep, "value", "updated", 0o640)
	chmodFixture(t, deep, 0o555)
	writeFixture(t, dataDir, replayScratch+"/replacement/value", "original", 0o640)
	previous := filepath.Join(dataDir, replayScratch, "previous")
	if err := os.Rename(live, previous); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// On a red run, put the fixture back under its reachable name.
		if _, err := os.Lstat(previous); err == nil {
			if err := os.Rename(previous, live); err != nil {
				t.Error(err)
				return
			}
			chmodFixture(t, deep, 0o700)
		}
	})
	if err := restoreSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	assertFile(t, live, "value", "original", 0o640)
	assertAbsent(t, dataDir, replayScratch)
	assertAbsent(t, live, strings.Repeat("d", 180))
}

func TestRestoreLeavesSearchOnlyEngineBinUntouched(t *testing.T) {
	if uid := os.Geteuid(); uid <= 0 {
		t.Fatalf("search-only restore must run as an ordinary user (euid=%d)", uid)
	}
	dataDir := t.TempDir()
	backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
	writeFixture(t, dataDir, "settings.json", "original", 0o640)
	writeFixture(t, dataDir, "engine-bin/keep", "unrelated", 0o640)
	engineBin := filepath.Join(dataDir, "engine-bin")
	t.Cleanup(func() { chmodFixture(t, engineBin, 0o700) })
	chmodFixture(t, engineBin, 0o111)
	if err := backupSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, dataDir, "settings.json", "updated", 0o600)
	if err := restoreSettings(dataDir, backupDir); err != nil {
		t.Fatal(err)
	}
	assertMode(t, engineBin, 0o111)
	assertFile(t, dataDir, "settings.json", "original", 0o640)
	assertFile(t, engineBin, "keep", "unrelated", 0o640)
	assertAbsent(t, engineBin, replayScratch)
}

func chmodFixture(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
