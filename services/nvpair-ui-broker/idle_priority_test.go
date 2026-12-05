// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"
)

// The proxy reserves its first destination before it reports workload:started.
// Exercise the actual scheduler: sending telemetry after a competing discovery
// snapshot (or only after a job arrives) is too late for its first priority.
func TestFirstIdlePriorityUsesEligibleTelemetryBeforeWorkload(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "scheduler.exe")
	build := exec.Command("go", "build", "-o", binary, ".")
	build.Dir = "../nvpair-job-scheduler"
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build scheduler: %v\n%s", err, out)
	}
	b := inventoryTestBroker(t)
	priorities := make(chan schedulerwire.EnginePriority, 32)
	sc, err := startRPCWorker("scheduler", binary, nil, func(method string, raw json.RawMessage) {
		if method != "schedule:priority" {
			return
		}
		var p schedulerwire.EnginePriority
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Errorf("decode priority: %v", err)
			return
		}
		if p.Engine == "ollama" {
			priorities <- p
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.Stop)
	b.setScheduler(sc)
	b.store.SetOnChange(b.emitNodesChanged)
	// An ordered request acts as a barrier for preceding input/priority frames.
	drain := func() []schedulerwire.EnginePriority {
		t.Helper()
		if _, rpcErr, err := sc.Call(context.Background(), "scheduler:get-status", nil); err != nil || rpcErr != nil {
			t.Fatalf("scheduler status: %v %v", err, rpcErr)
		}
		var out []schedulerwire.EnginePriority
		for {
			select {
			case p := <-priorities:
				out = append(out, p)
			default:
				return out
			}
		}
	}
	firstPair := func(want string) {
		t.Helper()
		got := drain()
		for _, p := range got {
			if len(p.Nodes) == 2 {
				if p.Nodes[0] != want {
					t.Errorf("first two-node priority = %+v, want %s first", p, want)
				}
				return
			}
		}
		t.Errorf("no two-node priority, want %s first: %+v", want, got)
	}
	b.store.Upsert(EnrichedNode{HostUUID: "self", IdentityVerification: "local"}, sourceScanner)
	idleSelf := noderec.NodeTelemetry{HostUUID: "self", SampleSeq: 1, TelemetryValid: true, GPUUtilizationPct: 0}
	b.ingestTelemetry(sourceScanner, idleSelf)
	peer := verifiedDirectoryForTest(b)
	addPeer := func() { b.store.Upsert(directoryToEnriched(peer), sourceScanner) }
	addPeer()
	firstPair("self") // Measured idle beats unknown. A neutral tie would pick peer.
	b.ingestTelemetry(sourceScanner, noderec.NodeTelemetry{HostUUID: "peer", PeerRecordID: peer.PeerRecordID, SampleSeq: 2, TelemetryValid: true, GPUUtilizationPct: 0})
	firstPair("peer") // Both measured idle: lexical tie-break, still no workloads.
	b.store.Remove("peer", sourceScanner)
	b.removeTelemetry(sourceScanner, "peer")
	drain()
	b.ingestTelemetryAt(sourceScanner, idleSelf, time.Now().Add(-11*time.Second))
	if got := drain(); len(got) != 0 {
		t.Errorf("one idle destination should not get new priorities: %+v", got)
	}
	addPeer()
	firstPair("peer") // Replaying the expired self reading must not make it fresh.
}
