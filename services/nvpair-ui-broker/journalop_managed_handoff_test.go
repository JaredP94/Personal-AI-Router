// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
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

func untaggedManagedDocument(phase string) string {
	doc := strings.Replace(managedDocument, `,"managed":{"from":11001,"to":11003}`, "", 1)
	return strings.Replace(doc, `"phase":"applying"`, `"phase":"`+phase+`"`, 1)
}
