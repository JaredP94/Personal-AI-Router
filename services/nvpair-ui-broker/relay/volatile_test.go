// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"testing"

	"nvpair-shared/noderec"
)

func TestDirectoryReadingChurnDoesNotMaskInventoryChanges(t *testing.T) {
	d := NewDirectory()
	rec := &recordingSub{}
	d.Subscribe(&Subscriber{Send: rec.send})
	n := olNode("peer")
	n.CPU = &noderec.CPUInfo{Name: "cpu", Cores: 8}
	n.Memory = &noderec.MemoryInfo{TotalBytes: 100}
	used := uint64(10)
	n.GPUs = []noderec.GPUInfo{{Name: "gpu", VRAMUsedBytes: &used}}
	d.Apply(noderec.NotifyNodeDiscovered, n)
	n.CPU = &noderec.CPUInfo{Name: "cpu", Cores: 8, UtilizationPercent: 22}
	n.Memory = &noderec.MemoryInfo{TotalBytes: 100, UsedBytes: 23}
	used2 := uint64(20)
	n.GPUs = []noderec.GPUInfo{{Name: "gpu", VRAMUsedBytes: &used2}}
	d.Apply(noderec.NotifyNodeUpdated, n)
	if len(rec.snaps) != 1 {
		t.Errorf("live readings triggered %d extra worker snapshots", len(rec.snaps)-1)
	}
	if d.Snapshot("")[0].CPU.UtilizationPercent != 22 {
		t.Fatal("latest reading was not cached")
	}
	count := len(rec.snaps)
	n.DownloadedByEngine = map[string][]noderec.DownloadedModel{"ollama": {{ID: "model"}}}
	d.Apply(noderec.NotifyNodeUpdated, n)
	if len(rec.snaps) != count+1 {
		t.Fatal("downloaded inventory change lost")
	}
	n.DownloadErrorsByEngine = map[string]string{"ollama": "failed"}
	d.Apply(noderec.NotifyNodeUpdated, n)
	if len(rec.snaps) != count+2 {
		t.Fatal("download error change lost")
	}
	n.Memory = &noderec.MemoryInfo{TotalBytes: 200, UsedBytes: 23}
	d.Apply(noderec.NotifyNodeUpdated, n)
	if len(rec.snaps) != count+3 {
		t.Fatal("capacity change lost")
	}
}
