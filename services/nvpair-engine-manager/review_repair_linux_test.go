// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package main

import (
	"os"
	"testing"
)

// /dev/shm is a tmpfs, which the engine record store does not support.
func TestCompletedRepairsSkipUnsupportedStorage(t *testing.T) {
	dir, err := os.MkdirTemp("/dev/shm", "pair-repair-")
	if err != nil {
		t.Fatal("no tmpfs fixture folder")
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	e := NewExecutor(buildRegistry(""), NewReporter(nil), nil, dir)
	if _, err := e.completeRepairs(); err != nil {
		t.Error("unsupported storage failed repair completion")
	}
	e.reportCompletedRepairs()
	for _, r := range e.Errors() {
		if r.ID == completeRepairsFailedID {
			t.Error("unsupported storage raised a startup error")
		}
	}
}
