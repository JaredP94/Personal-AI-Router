// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"nvpair-shared/enginecoord"
)

// Reads each store with its real reader after an undo.
func TestRestoreKeepsStoreInitialization(t *testing.T) {
	stores := []struct {
		label, parent, data string
		resource            enginecoord.Resource
	}{
		{"desired state", "engine-bin", "engine-state.json", enginecoord.DesiredState},
		{"settings journal", "", "engine-settings-operations.json", enginecoord.SettingsJournal},
	}
	write := func(t *testing.T, parent string, resource enginecoord.Resource, value string) {
		t.Helper()
		err := enginecoord.Update(parent, resource, func([]byte) ([]byte, error) { return []byte(value), nil })
		if errors.Is(err, enginecoord.ErrUnsupported) {
			t.Skip("no engine store on this platform")
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, store := range stores {
		for _, existed := range []bool{false, true} {
			label := store.label + " created by the new version"
			if existed {
				label = store.label + " that existed before"
			}
			t.Run(label, func(t *testing.T) {
				dataDir, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				parent := filepath.Join(dataDir, store.parent)
				if err := os.MkdirAll(parent, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(parent, 0o700); err != nil {
					t.Fatal(err)
				}
				backupDir := filepath.Join(dataDir, "app-update", "0123456789abcdef", "backup")
				if existed {
					write(t, parent, store.resource, "old")
				}
				if err := backupSettings(dataDir, backupDir); err != nil {
					t.Fatal(err)
				}
				write(t, parent, store.resource, "new")
				if err := restoreSettings(dataDir, backupDir); err != nil {
					t.Fatal(err)
				}
				got, err := enginecoord.Read(parent, store.resource)
				if err != nil {
					t.Fatalf("read after restore: %v", err)
				}
				if existed && string(got) != "old" || !existed && got != nil {
					t.Fatalf("store after restore = %q", got)
				}
				if !existed {
					return
				}
				// The restored marker still protects the restored data.
				if err := os.Remove(filepath.Join(parent, store.data)); err != nil {
					t.Fatal(err)
				}
				if _, err := enginecoord.Read(parent, store.resource); !enginecoord.IsStoreMissing(err) {
					t.Fatalf("read of lost data = %v; want missing store", err)
				}
			})
		}
	}
}
