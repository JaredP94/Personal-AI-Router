// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"context"
	"errors"
	"testing"
)

func TestStaticGPUsFromIORegistry(t *testing.T) {
	const systemMemory = uint64(36 << 30)
	gpus, err := staticGPUsFromIORegistry([]byte(ioRegistryGPUFixture), systemMemory)
	if err != nil {
		t.Fatalf("staticGPUsFromIORegistry() error = %v", err)
	}
	if len(gpus) != 2 {
		t.Fatalf("got %d GPUs, want 2", len(gpus))
	}

	apple := gpus[0]
	if apple.Name != "Apple M3 Max" || (apple.VRAMBytes == nil || *apple.VRAMBytes != systemMemory) ||
		apple.statsKey != "ioreg:2a" {
		t.Fatalf("unexpected Apple GPU: %+v", apple)
	}
	if apple.VRAMUsedBytes != nil || apple.UtilizationPercent != nil {
		t.Fatalf("static detection published dynamic fields: %+v", apple)
	}

	discrete := gpus[1]
	if discrete.Name != "AMD Radeon Pro" || (discrete.VRAMBytes == nil || *discrete.VRAMBytes != 8<<30) ||
		discrete.statsKey != "ioreg:63" {
		t.Fatalf("unexpected discrete GPU: %+v", discrete)
	}
}

func TestReadDarwinIOAcceleratorEntriesCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := readDarwinIOAcceleratorEntries(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context canceled", err)
	}
}

func TestReadDarwinIOAcceleratorEntriesLive(t *testing.T) {
	entries, err := readDarwinIOAcceleratorEntries(context.Background())
	if err != nil {
		t.Fatalf("readDarwinIOAcceleratorEntries() error = %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected at least one IOAccelerator entry on macOS")
	}
	for i, entry := range entries {
		if entry.EntryID == 0 {
			t.Fatalf("entry %d has zero EntryID", i)
		}
		if entry.Model == "" && entry.EntryName == "" && entry.ObjectClass == "" {
			t.Fatalf("entry %d missing identity fields: %+v", i, entry)
		}
	}
	reading := dynamicGPUReadingFromEntries(entries, cachedDarwinMemoryTotal())
	if len(reading.inventory) == 0 || len(reading.stats) == 0 {
		t.Fatalf("expected non-empty inventory and stats, got %+v", reading)
	}
}
