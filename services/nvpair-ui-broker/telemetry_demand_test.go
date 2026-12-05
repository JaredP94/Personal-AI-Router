// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"
)

func TestIdleTelemetryReplaysLatestAgedObservationOnDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newSchedulingDemandSink().b
		b.store = newDiscoveryStore()
		b.telemetry = newTelemetryCache()
		b.store.Upsert(EnrichedNode{HostUUID: "self", IdentityVerification: "local"}, sourceScanner)
		var out syncBuffer
		b.setScheduler(&rpcWorker{peer: NewPeer(NewCodec(writeOnlyReadWriter{&out}))})
		sample := noderec.NodeTelemetry{HostUUID: "self", TelemetryValid: true, SampleSeq: 1, MSSince: 100}
		b.ingestTelemetry(sourceScanner, sample)
		sample.SampleSeq++
		b.ingestTelemetry(sourceScanner, sample)
		if len(out.Frames()) != 0 {
			t.Fatalf("idle scheduler got %v", out.Frames())
		}
		time.Sleep(3 * time.Second)
		event := func(state string) {
			b.emitWorkloadEvent("workloads:upsert", upsertJSON(t, map[string]any{"id": "job", "originatedFrom": "self", "state": state, "createdAt": 1}))
		}
		event("queued")
		frames := out.Frames()
		if len(frames) != 2 {
			t.Fatalf("expected replay and workload: %v", frames)
		}
		var frame struct {
			Method string
			Params noderec.NodeTelemetry
		}
		if err := json.Unmarshal([]byte(frames[0]), &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Method != schedulerwire.MethodTelemetry || frame.Params.SampleSeq != 2 || frame.Params.MSSince != 3100 {
			t.Fatalf("incorrect replay: %+v", frame)
		}
		out.Reset()
		sample.SampleSeq++
		b.ingestTelemetry(sourceScanner, sample)
		if len(out.Frames()) != 1 {
			t.Fatalf("active feed: %v", out.Frames())
		}
		event("completed")
		out.Reset()
		b.ingestTelemetry(sourceScanner, sample)
		if len(out.Frames()) != 0 {
			t.Fatalf("feed remained active: %v", out.Frames())
		}
	})
}
