// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

func TestSchedulerDiscoveryFansMembershipNotResourceReadings(t *testing.T) {
	b := &Broker{store: newDiscoveryStore(), nodeID: "self"}
	var out syncBuffer
	b.setScheduler(&rpcWorker{peer: NewPeer(NewCodec(writeOnlyReadWriter{&out}))})
	b.store.SetOnChange(b.emitNodesChanged)
	node := EnrichedNode{HostUUID: "self", IdentityVerification: "local", CPU: &CPUInfo{Cores: 4}}
	b.store.Upsert(node, sourceScanner)
	node.CPU = &CPUInfo{Cores: 4, UtilizationPercent: 75}
	b.store.Upsert(node, sourceScanner)
	if len(out.Frames()) != 1 {
		t.Fatalf("scheduler got resource-only notifications: %v", out.Frames())
	}
	b.store.Remove("self", sourceScanner)
	if len(out.Frames()) != 2 {
		t.Fatal("scheduler missed removal")
	}
}
