// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package main

import (
	"errors"
	"slices"
	"testing"

	"nvpair-shared/enginecoord"
)

// Every manager runs completeRepairs as it starts, while another process may be
// changing an engine. A lock taken there refuses that change as busy.
func TestInstallOpCompleteRepairsLocksOnlyAWaitingRepair(t *testing.T) {
	f := newLifeFix(t)
	f.ready("ollama")
	resource, err := engineResource("ollama")
	if err != nil {
		t.Fatal(plain(err))
	}
	held := func() ([]string, error) {
		t.Helper()
		lock, err := enginecoord.TryLock(f.e.baseDir, resource)
		if err != nil {
			t.Fatal(plain(err))
		}
		defer lock.Close()
		return f.e.completeRepairs()
	}
	if cleared, err := held(); err != nil || len(cleared) != 0 {
		t.Fatalf("L1 no record: %s", plain(err))
	}
	f.damageSave("engine-operation-ollama.json", "unreadable")
	if cleared, err := held(); !errors.Is(err, enginecoord.ErrBusy) || len(cleared) != 0 {
		t.Fatalf("L2 unreadable record: %s", plain(err))
	}
	f.repaired("ollama", repairRestart)
	f.earlierBoot("ollama")
	if cleared, err := held(); !errors.Is(err, enginecoord.ErrBusy) || len(cleared) != 0 {
		t.Fatalf("L3 waiting repair: %s", plain(err))
	}
	if cleared, err := f.e.completeRepairs(); err != nil || !slices.Equal(cleared, []string{"ollama"}) {
		t.Fatalf("L4 %s", plain(err))
	}
	if cleared, err := held(); err != nil || len(cleared) != 0 {
		t.Fatalf("L5 finished record: %s", plain(err))
	}
}
