// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-ui-broker/nodemetrics"
)

func TestMetricsWindowExpiryPushesWithoutAnotherCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out syncBuffer
		b := NewBroker(NewCodec(writeOnlyReadWriter{&out}), workerPaths{})
		b.nodeMetrics = nodemetrics.NewStore(3 * time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go b.runNodeMetricsPush(ctx)
		b.applyWorkloadEvent("workloads:upsert", nodeMetricsWorkloadEvent("1", "completed", "worker"), workloadRemote, noSightingGuard)
		time.Sleep(time.Second)
		synctest.Wait()
		if len(out.Frames()) != 0 {
			t.Fatal("metrics pushed without subscriber")
		}
		id := json.RawMessage("1")
		b.subscribeNodeMetrics(&Message{ID: &id})
		time.Sleep(time.Second)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		frames := out.Frames()
		if len(frames) != 3 {
			t.Fatalf("want subscribe, active rates, expired rates; got %v", frames)
		}
		for i, want := range []float64{10, 0} {
			var push struct{ Params NodeMetricsResult }
			if err := json.Unmarshal([]byte(frames[i+1]), &push); err != nil {
				t.Fatal(err)
			}
			if len(push.Params.Nodes) != 1 {
				t.Fatalf("wrong node snapshot: %+v", push)
			}
			n := push.Params.Nodes[0]
			if n.Rates.DecodeTokensPerSecond != want || n.Totals.Requests != 1 {
				t.Fatalf("wrong window or totals: %+v", n)
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(out.Frames()) != 3 {
			t.Fatal("idle metrics kept pushing")
		}
	})
}
