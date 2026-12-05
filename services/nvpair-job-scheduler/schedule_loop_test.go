// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// A long configured job interval must not extend the ten-second freshness
// window. With no jobs, the loop wakes for the observation's expiry itself.
func TestScheduleLoopWakesFromIdleToExpirePressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := &capRW{}
		m := NewManager(NewCodec(out), time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go m.scheduleLoop(ctx)
		synctest.Wait()
		m.handleMessage(&Message{JSONRPC: "2.0", Method: "discovery:nodes-changed", Params: []byte(`[{"hostUuid":"a"}]`)})
		m.handleMessage(&Message{JSONRPC: "2.0", Method: "scheduler:telemetry", Params: []byte(`{"hostUuid":"a","msSince":9750,"gpuUtilizationPercent":95,"telemetryValid":true}`)})
		synctest.Wait()
		time.Sleep(250*time.Millisecond + time.Nanosecond)
		synctest.Wait()
		got := out.priorities("ollama")
		if len(got) != 3 || got[1].Ranks[0].GPUPressure != 3 || got[2].Ranks[0].GPUPressure != 1 {
			t.Fatalf("priority after telemetry expired = %+v", got)
		}
	})
}

// A staged state change without its normal event lets the test observe a
// periodic reconciliation separately from the synchronous event path.
func TestScheduleLoopArmsOnlyForPendingWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := &capRW{}
		m := NewManager(NewCodec(out), time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go m.scheduleLoop(ctx)
		synctest.Wait()
		m.applyNodesChanged([]byte(`[{"hostUuid":"a"}]`))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := out.priorities("ollama"); len(got) != 0 {
			t.Fatalf("idle reconciliation: %+v", got)
		}
		m.handleMessage(&Message{JSONRPC: "2.0", Method: "workloads:upsert", Params: []byte(`{"workloadInfo":{"id":"1","state":"queued"}}`)})
		time.Sleep(time.Second)
		synctest.Wait()
		if got := out.priorities("ollama"); len(got) != 1 {
			t.Fatalf("unplaced pending work did not arm reconciliation: %+v", got)
		}
		m.handleMessage(&Message{JSONRPC: "2.0", Method: "workloads:upsert", Params: []byte(`{"workloadInfo":{"id":"1","state":"completed"}}`)})
		m.applyNodesChanged([]byte(`[]`))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := out.priorities("ollama"); len(got) != 1 {
			t.Fatalf("terminal work kept reconciliation active: %+v", got)
		}
	})
}
