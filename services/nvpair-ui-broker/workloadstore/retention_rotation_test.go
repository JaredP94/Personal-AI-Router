// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workloadstore

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Record expires while the broker is running and idle.
func TestExpiredRecordsAgeOutOfRotations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wl.json")
	nowMs := int64(1_700_000_000_000)
	s := New().WithPersistence(path)
	s.now = func() time.Time { return time.UnixMilli(nowMs) }
	s.Apply(mkTerm("expired-secret-id", "a", nowMs-1000, nowMs-500))
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	nowMs += int64((DefaultHistoryMaxAge + time.Hour) / time.Millisecond)
	for i := 0; i < 6; i++ { // 30 minutes of dump ticks
		if err := s.Checkpoint(); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{path, path + ".1", path + ".2", path + ".3"} {
		if data, err := os.ReadFile(p); err == nil && bytes.Contains(data, []byte("expired-secret-id")) {
			t.Errorf("%s still holds the record past retention after 6 checkpoints", filepath.Base(p))
		}
	}
}

func TestRotationPruningPreservesUnexpiredRecoveryAndSkipsIdleWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wl.json")
	nowMs := int64(1_700_000_000_000)
	s := New().WithPersistence(path)
	s.maxAgeMs = 10_000
	s.now = func() time.Time { return time.UnixMilli(nowMs) }

	// Seed an older record, checkpoint to move it into .1, then add a fresher one.
	s.Apply(mkTerm("old-rec", "a", nowMs-2000, nowMs-1500))
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	s.Apply(mkTerm("fresh-rec", "a", nowMs-500, nowMs))
	if err := s.Checkpoint(); err != nil {
		t.Fatal(err)
	}

	// Advance clock so old-rec expires (nowMs - (nowMs-1500) = 11500 > 10000)
	// while fresh-rec remains within maxAgeMs (10000 == 10000).
	nowMs += 10_000
	if err := s.Checkpoint(); err != nil {
		t.Fatal(err)
	}

	rot1Data, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rot1Data, []byte("old-rec")) {
		t.Fatalf("expired record remained in rotation .1")
	}

	// Wait until idle ticks repeat: mtimes of primary and .1 must remain untouched.
	past := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(path, past, past)
	_ = os.Chtimes(path+".1", past, past)
	if err := s.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	pInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	rInfo, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if !pInfo.ModTime().Equal(past) || !rInfo.ModTime().Equal(past) {
		t.Fatalf("idle checkpoint rewrote files after backup pruning")
	}

	// Simulate fresh unexpired backup in .1 when primary is corrupt -> Load recovers fresh-rec.
	s2 := New().WithPersistence(path)
	s2.maxAgeMs = 10_000
	s2.now = func() time.Time { return time.UnixMilli(nowMs) }
	s2.Apply(mkTerm("fresh-in-rot1", "a", nowMs-500, nowMs))
	if err := s2.Flush(); err != nil {
		t.Fatal(err)
	}
	s2.Apply(mkTerm("primary-rec", "a", nowMs-100, nowMs))
	if err := s2.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	recovered := New().WithPersistence(path)
	recovered.maxAgeMs = 10_000
	recovered.now = func() time.Time { return time.UnixMilli(nowMs) }
	if err := recovered.Load(); err != nil {
		t.Fatalf("Load failed on fallback to .1: %v", err)
	}
	if _, ok := recovered.Get("a", "fresh-in-rot1"); !ok {
		t.Fatal("Load failed to recover unexpired backup record from .1")
	}
}

func TestCorruptRotationDoesNotBlockCleaningOlderRotationsAndEnforcesCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wl.json")
	nowMs := int64(1_700_000_000_000)
	s := New().WithPersistence(path)
	s.maxAgeMs = 10_000
	s.historyCap = 1
	s.now = func() time.Time { return time.UnixMilli(nowMs) }

	// Write a corrupt .1 and an over-cap + expired .2 directly.
	if err := os.WriteFile(path+".1", []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldInfo := mkTerm("cap-old", "a", nowMs-1000, nowMs-500).Info
	freshInfo := mkTerm("cap-keep", "a", nowMs-200, nowMs).Info
	if err := writeSnapshotFile(path+".2", append([]json.RawMessage(nil), oldInfo, freshInfo)); err != nil {
		t.Fatal(err)
	}
	if err := s.Checkpoint(); err != nil {
		t.Fatalf("checkpoint with corrupt .1 failed: %v", err)
	}
	rot2, err := readSnapshotFile(path + ".2")
	if err != nil {
		t.Fatal(err)
	}
	if len(rot2) != 1 || !bytes.Contains(rot2[0], []byte("cap-keep")) || bytes.Contains(rot2[0], []byte("cap-old")) {
		t.Fatalf("rotation .2 was not pruned down to cap-keep: %s", rot2)
	}
}
