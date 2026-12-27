// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"path/filepath"
	"testing"
)

func TestJournalOpPortMigrationLeavesConfigureRecordsAlone(t *testing.T) {
	for _, phase := range []string{"applying", "failed"} {
		t.Run(phase, func(t *testing.T) {
			parent, ok := opStore(t)
			if !ok {
				return
			}
			writeJournalDocument(t, parent, untaggedManagedDocument(phase))
			b := &Broker{clusterDir: filepath.Join(parent, "cluster")}
			b.initSavedPortMigration()
			before := journalOpBytes(t, parent)
			b.checkSavedPort(context.Background(), "ollama")
			if !b.portMigrationOver("ollama") {
				t.Error("configure record kept saved-port migration pending")
			}
			requireUnchanged(t, parent, before)
		})
	}
}
