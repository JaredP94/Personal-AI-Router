// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workloadstore

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A record that expired while the app was not running is pruned from memory at
// Load, but (new in this PR) the idle Checkpoint no longer rewrites the file.
func TestLoadPruningReachesDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wl.json")
	nowMs := int64(1_700_000_000_000)
	s := New().WithPersistence(path)
	s.now = func() time.Time { return time.UnixMilli(nowMs) }
	s.Apply(mkTerm("expired-secret-id", "a", nowMs-1000, nowMs-500))
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}

	later := nowMs + int64((DefaultHistoryMaxAge+time.Hour)/time.Millisecond)
	r := New().WithPersistence(path)
	r.now = func() time.Time { return time.UnixMilli(later) }
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	if r.Len() != 0 {
		t.Fatalf("setup: expired record not pruned in memory, len=%d", r.Len())
	}
	for i := 0; i < 3; i++ { // three 5-minute dump ticks
		if err := r.Checkpoint(); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Flush(); err != nil { // and the shutdown flush
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if bytes.Contains(data, []byte("expired-secret-id")) {
		t.Fatalf("record past the 7-day retention is still on disk after Load+Checkpoint+Flush")
	}
}
