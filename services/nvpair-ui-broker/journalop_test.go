// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func journalOpBytes(t *testing.T, parent string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(parent, journalFileName))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal("read synthetic journal")
	}
	return data
}

func requireUnchanged(t *testing.T, parent string, before []byte) {
	t.Helper()
	after := journalOpBytes(t, parent)
	if !bytes.Equal(before, after) || (before == nil) != (after == nil) {
		t.Fatal("journal file changed")
	}
}

func writeJournalDocument(t *testing.T, parent, document string) {
	t.Helper()
	if os.WriteFile(filepath.Join(parent, journalFileName), []byte(document), 0o600) != nil {
		t.Fatal("seed synthetic journal")
	}
}

func TestJournalOpAttemptField(t *testing.T) {
	t.Run("stored-and-compared", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		record := journalRecord("ollama", 11001, 11002)
		record.Attempt = "a1"
		view := seedJournal(t, parent, record)
		if view["ollama"].Attempt != "a1" {
			t.Fatal("attempt was not stored")
		}
		stale := readJournal(t, parent)
		stale["ollama"].Attempt = "a2"
		next := readJournal(t, parent)["ollama"]
		next.Snapshot.Revision = 2
		requireRefused(t, parent, "ollama", stale, next, errSettingsConflict)
	})
	t.Run("legacy-loader-and-new-reader", func(t *testing.T) {
		parent, supported := journalFixture(t)
		if !supported {
			return
		}
		writeJournalDocument(t, parent, edit(`"explicit":false`, `"explicit":false,"attempt":"a1"`))
		view, err := readSettingsJournal(parent)
		if err != nil || view["ollama"] == nil || view["ollama"].Attempt != "a1" {
			t.Fatal("new reader did not read the attempt")
		}
		b := &Broker{clusterDir: filepath.Join(parent, "cluster")}
		if err := b.loadEngineSettingsLocked(); err != nil || b.engineSettings["ollama"] == nil || b.engineSettings["ollama"].Attempt != "a1" {
			t.Fatal("broker loader did not read the attempt")
		}
		writeJournalDocument(t, parent, validDocument)
		if view, err := readSettingsJournal(parent); err != nil || view["ollama"] == nil || view["ollama"].Attempt != "" {
			t.Fatal("document without attempt was not accepted")
		}
	})
	t.Run("strict-refusals", func(t *testing.T) {
		requireMalformed(t,
			edit(`"explicit":false`, `"explicit":false,"attempt":null`),
			edit(`"explicit":false`, `"explicit":false,"attempt":"a","attempt":"b"`),
			edit(`"explicit":false`, `"explicit":false,"attempt":7`),
			edit(`"explicit":false`, `"explicit":false,"Attempt":"a"`))
	})
}
