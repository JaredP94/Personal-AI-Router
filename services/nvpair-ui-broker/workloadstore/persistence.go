// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workloadstore

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sort"
	"time"
)

// Persistence defaults. Only historic (terminal) records are written to disk;
// active records are ephemeral and rebuilt from the live event stream, so a
// previous session's "running" entries are never restored.
const (
	DefaultHistoryCap    = 10000 // keep newest N terminal records
	DefaultHistoryMaxAge = 7 * 24 * time.Hour
	DefaultRotations     = 3               // rotated backups kept alongside the primary
	DefaultFlushInterval = 5 * time.Second // coalesced dirty flush cadence
	DefaultDumpInterval  = 5 * time.Minute // rotation checkpoint cadence
)

// WithPersistence enables on-disk persistence of historic records at path with
// default bounds, and returns the store for chaining. Call Load once at startup
// and Run to start the coalescing flusher. With an empty path (the default),
// the store is purely in-memory and every persistence method is a no-op.
func (s *Store) WithPersistence(path string) *Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.path = path
	s.rotations = DefaultRotations
	s.historyCap = DefaultHistoryCap
	s.maxAgeMs = int64(DefaultHistoryMaxAge / time.Millisecond)
	return s
}

// Load reads persisted historic records into the store. A missing file is a
// clean first run (no error); a corrupt primary falls back to the newest good
// rotation. Any parse error is returned for logging but is non-fatal — the
// store simply starts with whatever it could recover.
func (s *Store) Load() error {
	if s.path == "" {
		return nil
	}
	infos, err := readWithFallback(s.path, s.rotations)
	now := s.now()

	s.mu.Lock()
	s.dirty = false
	s.historySeq = 0
	s.checkpointedSeq = 0
	s.backupCheckAt = 0
	for _, info := range infos {
		in, ok := ParseIncoming(info)
		if !ok {
			continue
		}
		rec := recordFrom(in, now)
		if !rec.Terminal {
			continue // only historic records are persisted
		}
		s.records[keyOf(in)] = rec
	}
	if s.pruneLocked(now.UnixMilli()) {
		s.markDirtyLocked()
	}
	s.mu.Unlock()
	return err
}

// Flush writes the historic set to the primary file (atomic temp+rename) when
// the store is dirty. A no-op when persistence is off or nothing changed since
// the last write. On write failure the dirty flag is restored so a later flush
// retries.
func (s *Store) Flush() error {
	if s.path == "" {
		return nil
	}
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	if s.pruneLocked(s.now().UnixMilli()) {
		s.historySeq++
	}
	infos := s.historyInfosLocked()
	s.dirty = false
	path := s.path
	s.mu.Unlock()

	if err := writeSnapshotFile(path, infos); err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return err
	}
	return nil
}

// Checkpoint rotates the existing primary to a numbered backup and writes a
// fresh primary when durable history changed since the last checkpoint (or
// pruning expired records changed the persisted set). A no-op while idle.
func (s *Store) Checkpoint() error {
	if s.path == "" {
		return nil
	}
	s.mu.Lock()
	now := s.now().UnixMilli()
	if s.pruneLocked(now) {
		s.dirty = true
		s.historySeq++
	}
	if !s.dirty && s.historySeq == s.checkpointedSeq {
		due := now >= s.backupCheckAt
		s.mu.Unlock()
		if due {
			return s.pruneBackups(now)
		}
		return nil
	}
	infos := s.historyInfosLocked()
	path, rotations := s.path, s.rotations
	seq := s.historySeq
	prevCheckpointed := s.checkpointedSeq
	s.dirty = false
	s.checkpointedSeq = seq
	// Reset before rotating so a transient pruneBackups failure still retries on the next checkpoint.
	s.backupCheckAt = 0
	s.mu.Unlock()

	rotate(path, rotations)
	if err := writeSnapshotFile(path, infos); err != nil {
		s.mu.Lock()
		s.dirty = true
		if s.checkpointedSeq == seq {
			s.checkpointedSeq = prevCheckpointed
		}
		s.mu.Unlock()
		return err
	}
	return s.pruneBackups(now)
}

// Check rotations on first use, after a rotation, and at the next expiry.
// Preserve unexpired backups for recovery, without rewriting them on idle ticks.
func (s *Store) pruneBackups(now int64) error {
	s.mu.Lock()
	path, rotations, maxAgeMs, historyCap := s.path, s.rotations, s.maxAgeMs, s.historyCap
	s.mu.Unlock()

	if path == "" || (maxAgeMs <= 0 && historyCap <= 0) {
		s.mu.Lock()
		s.backupCheckAt = math.MaxInt64
		s.mu.Unlock()
		return nil
	}

	type backupEntry struct {
		raw json.RawMessage
		ord int64
	}

	next := int64(math.MaxInt64)
	var firstErr error
	hadIOErr := false

	for i := 1; i <= rotations; i++ {
		rotPath := fmt.Sprintf("%s.%d", path, i)
		data, err := os.ReadFile(rotPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			hadIOErr = true
			continue
		}
		var infos []json.RawMessage
		if err := json.Unmarshal(data, &infos); err != nil {
			// Corrupt backup JSON cannot be pruned and will not self-heal on retry;
			// skip it without stalling backupCheckAt or blocking older rotations.
			continue
		}
		fi, err := os.Stat(rotPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			hadIOErr = true
			continue
		}
		entries := make([]backupEntry, 0, len(infos))
		for _, info := range infos {
			in, ok := ParseIncoming(info)
			if !ok {
				continue
			}
			rec := recordFrom(in, fi.ModTime())
			if !rec.Terminal {
				continue
			}
			ord := completionOrder(rec)
			if maxAgeMs > 0 && now-ord > maxAgeMs {
				continue
			}
			entries = append(entries, backupEntry{raw: info, ord: ord})
		}
		if historyCap > 0 && len(entries) > historyCap {
			sort.SliceStable(entries, func(a, b int) bool {
				return entries[a].ord < entries[b].ord
			})
			entries = entries[len(entries)-historyCap:]
		}
		if maxAgeMs > 0 {
			for _, e := range entries {
				next = min(next, e.ord+maxAgeMs+1)
			}
		}
		if len(entries) != len(infos) {
			kept := make([]json.RawMessage, len(entries))
			for idx, e := range entries {
				kept[idx] = e.raw
			}
			if err := writeSnapshotFile(rotPath, kept); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				hadIOErr = true
			}
		}
	}
	if !hadIOErr {
		s.mu.Lock()
		s.backupCheckAt = next
		s.mu.Unlock()
	}
	return firstErr
}

func (s *Store) isDirty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dirty
}

// Run drives the coalescing flusher until ctx is cancelled: an on-demand dirty
// flush armed after history changes, a rotation checkpoint every dumpInterval
// (when changed), and a final flush on shutdown. Intervals ≤ 0 use the defaults.
func (s *Store) Run(ctx context.Context, flushInterval, dumpInterval time.Duration) {
	if s.path == "" {
		return
	}
	if flushInterval <= 0 {
		flushInterval = DefaultFlushInterval
	}
	if dumpInterval <= 0 {
		dumpInterval = DefaultDumpInterval
	}
	dumpT := time.NewTicker(dumpInterval)
	defer dumpT.Stop()

	var flushTimer *time.Timer
	var flushCh <-chan time.Time
	armFlush := func() {
		if flushTimer == nil {
			flushTimer = time.NewTimer(flushInterval)
			flushCh = flushTimer.C
		}
	}
	stopFlush := func() {
		if flushTimer != nil {
			flushTimer.Stop()
			flushTimer = nil
			flushCh = nil
		}
	}
	defer stopFlush()

	if s.isDirty() {
		armFlush()
	}

	for {
		select {
		case <-ctx.Done():
			if err := s.Flush(); err != nil {
				slog.Warn("workload store final flush failed", "err", err)
			}
			return
		case <-s.dirtyWake:
			armFlush()
		case <-flushCh:
			flushTimer = nil
			flushCh = nil
			if err := s.Flush(); err != nil {
				slog.Warn("workload store flush failed", "err", err)
			}
			if s.isDirty() {
				armFlush()
			}
		case <-dumpT.C:
			if err := s.Checkpoint(); err != nil {
				slog.Warn("workload store checkpoint failed", "err", err)
			}
		}
	}
}

// historyInfosLocked returns the Info of every terminal record, oldest-first by
// completion time, for a stable on-disk ordering. Caller holds s.mu.
func (s *Store) historyInfosLocked() []json.RawMessage {
	recs := make([]Record, 0, len(s.records))
	for _, r := range s.records {
		// Only authoritative terminals are durable history; an inferred guess
		// (node-loss sweep) is in-memory only and never written to disk.
		if r.Terminal && !r.Inferred {
			recs = append(recs, r)
		}
	}
	sort.Slice(recs, func(i, j int) bool {
		return completionOrder(recs[i]) < completionOrder(recs[j])
	})
	out := make([]json.RawMessage, len(recs))
	for i, r := range recs {
		out[i] = r.Info
	}
	return out
}

// pruneLocked enforces the age and count caps on historic (terminal) records
// and reports whether any durable record was removed. Active records are never
// pruned. Caller holds s.mu.
func (s *Store) pruneLocked(now int64) bool {
	prunedDurable := false
	if s.maxAgeMs > 0 {
		for k, r := range s.records {
			if r.Terminal && now-completionOrder(r) > s.maxAgeMs {
				if !r.Inferred {
					prunedDurable = true
				}
				delete(s.records, k)
			}
		}
	}
	if s.historyCap <= 0 {
		return prunedDurable
	}
	type termEntry struct {
		key Key
		ord int64
	}
	term := make([]termEntry, 0)
	for k, r := range s.records {
		if r.Terminal {
			term = append(term, termEntry{key: k, ord: completionOrder(r)})
		}
	}
	if len(term) <= s.historyCap {
		return prunedDurable
	}
	sort.Slice(term, func(i, j int) bool {
		return term[i].ord < term[j].ord // oldest first
	})
	for i := 0; i < len(term)-s.historyCap; i++ {
		if r, ok := s.records[term[i].key]; ok && r.Terminal && !r.Inferred {
			prunedDurable = true
		}
		delete(s.records, term[i].key)
	}
	return prunedDurable
}

// completionOrder is a record's sort/age key: its workload completedAt when
// known, else the store clock at last update (covers a record that reached
// terminal without a completedAt on the wire).
func completionOrder(r Record) int64 {
	if r.CompletedAt > 0 {
		return r.CompletedAt
	}
	return r.LastUpdated
}

func writeSnapshotFile(path string, infos []json.RawMessage) error {
	data, err := json.Marshal(infos)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readSnapshotFile(path string) ([]json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var infos []json.RawMessage
	if err := json.Unmarshal(data, &infos); err != nil {
		return nil, err
	}
	return infos, nil
}

// readWithFallback reads the primary snapshot, falling back to the newest good
// rotation if the primary is missing or corrupt. Returns (nil, nil) on a clean
// first run (no files at all), or (nil, err) when files exist but none parse.
func readWithFallback(path string, rotations int) ([]json.RawMessage, error) {
	candidates := []string{path}
	for i := 1; i <= rotations; i++ {
		candidates = append(candidates, fmt.Sprintf("%s.%d", path, i))
	}
	var lastErr error
	sawFile := false
	for _, c := range candidates {
		infos, err := readSnapshotFile(c)
		if err == nil {
			return infos, nil
		}
		if !os.IsNotExist(err) {
			sawFile = true
			lastErr = err
		}
	}
	if !sawFile {
		return nil, nil
	}
	return nil, lastErr
}

// rotate shifts path -> path.1 -> path.2 ... dropping beyond keep. Best-effort:
// missing files are fine.
func rotate(path string, keep int) {
	if keep <= 0 {
		return
	}
	_ = os.Remove(fmt.Sprintf("%s.%d", path, keep))
	for i := keep - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", path, i), fmt.Sprintf("%s.%d", path, i+1))
	}
	_ = os.Rename(path, path+".1")
}
