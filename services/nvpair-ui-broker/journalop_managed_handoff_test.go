// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	settings "nvpair-shared/enginesettings"
)

func TestJournalOpManagedRecoveryHandsOffPeerRecord(t *testing.T) {
	for _, phase := range []string{"applying", "failed", "absent"} {
		t.Run(phase, func(t *testing.T) {
			parent, ok := opStore(t)
			if !ok {
				return
			}
			writeJournalDocument(t, parent, managedDocument)
			b := &Broker{clusterDir: filepath.Join(parent, "cluster")}
			ctx := context.Background()
			if handled, recovered := b.recoverManagedJournal(ctx, "ollama"); !handled || recovered {
				t.Fatal("tagged record with no manager did not block")
			}
			doc := untaggedManagedDocument(phase)
			if phase == "absent" {
				doc = `{}`
			}
			writeJournalDocument(t, parent, doc)
			before := journalOpBytes(t, parent)
			handled, _ := b.recoverManagedJournal(ctx, "ollama")
			b.engineConfigMu.Lock()
			managed, normal := b.settingsManagedBlocked["ollama"], b.settingsRecoveryBlocked["ollama"]
			b.engineConfigMu.Unlock()
			if managed || normal != (phase != "absent") || (phase != "absent" && handled) {
				t.Errorf("handoff: managed block=%v, configure block=%v, managed handled=%v", managed, normal, handled)
			}
			requireUnchanged(t, parent, before)
		})
	}
}

func TestJournalOpManagedRefreshRetriesLateRestore(t *testing.T) {
	parent, ok := opStore(t)
	if !ok {
		return
	}
	writeJournalDocument(t, parent, managedDocument)
	fm := newFakeBrokerManager(t, parent, 11002)
	b := fm.broker
	b.ollamaPortReady = make(chan struct{})
	b.lmstudioPortReady = make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var restores atomic.Int32
	fm.mu.Lock()
	fm.onNotify = func(method string, raw json.RawMessage) {
		if method == restoreEnabledEnginesMethod {
			var r settings.RestoreEnabled
			if json.Unmarshal(raw, &r) != nil || slices.Contains(r.ExcludedEngines, "ollama") || len(r.ExcludedEngines) != len(managedSettingsEngines)-1 {
				t.Error("late restore did not target only Ollama")
			}
			restores.Add(1)
		}
	}
	fm.mu.Unlock()
	fm.setHandler(func(_ context.Context, method string, _ json.RawMessage) (any, *RPCError) {
		if method != "worker/health" {
			t.Errorf("unexpected fixture RPC %s", method)
		}
		return nil, nil
	})
	b.engineConfigMu.Lock()
	b.blockManagedJournalLocked("ollama")
	b.engineConfigMu.Unlock()
	// Simulate settlement by another broker, followed by this broker's
	// recovery in a different entry point, before startup records exclusions.
	writeJournalDocument(t, parent, `{}`)
	if !b.tryRecoverEngineSettingsForStart("ollama") {
		t.Fatal("prepare-start recovery did not complete")
	}
	b.noteLeftOutOfRestore([]string{"ollama"})
	assertPending := func(want bool) {
		t.Helper()
		b.engineConfigMu.Lock()
		pending := b.restoreLeftOut["ollama"]
		b.engineConfigMu.Unlock()
		if pending != want {
			t.Errorf("late restore still pending = %v, want %v", pending, want)
		}
	}
	b.markOllamaPortReady()
	b.refreshManagedJournalRecoveries(ctx)
	assertPending(true)
	b.markLMStudioPortReady()
	op := b.portOperation("ollama")
	op.mu.Lock()
	b.refreshManagedJournalRecoveries(ctx)
	op.mu.Unlock()
	assertPending(true)
	b.refreshManagedJournalRecoveries(ctx)
	assertPending(false)
	b.workersMu.Lock()
	claimed := b.engineRestoreClaims["ollama"]
	b.workersMu.Unlock()
	if !claimed {
		t.Error("the next ready refresh did not claim the left-out engine")
	}
	b.refreshManagedJournalRecoveries(ctx)
	// The fixture reads the pipe in order. This reply fences both refreshes'
	// notifications before counting them.
	if _, rpcErr, err := fm.worker.Call(ctx, "worker/health", nil); rpcErr != nil || err != nil {
		t.Fatal("could not fence the restore notifications")
	}
	if restores.Load() != 1 {
		t.Errorf("refreshes sent %d restore requests, want 1", restores.Load())
	}
}

func untaggedManagedDocument(phase string) string {
	doc := strings.Replace(managedDocument, `,"managed":{"from":11001,"to":11003}`, "", 1)
	return strings.Replace(doc, `"phase":"applying"`, `"phase":"`+phase+`"`, 1)
}
