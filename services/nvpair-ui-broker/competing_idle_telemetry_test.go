// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/noderec"
	"nvpair-shared/pollcadence"
	"nvpair-shared/schedulerwire"
)

type demandBridgeWriter struct {
	demand *pollcadence.Demand
	buf    *lockedBuffer
}

func (w *demandBridgeWriter) Write(p []byte) (int, error) {
	var frame struct {
		Method string                         `json:"method"`
		Params noderec.SchedulingDemandParams `json:"params"`
	}
	if err := json.Unmarshal(p, &frame); err == nil && frame.Method == noderec.MethodSetSchedulingDemand {
		w.demand.Store(frame.Params.Active)
	}
	return w.buf.Write(p)
}

type recordedTelemetryFrame struct {
	receivedAt time.Time
	value      noderec.NodeTelemetry
}

type telemetryCaptureWriter struct {
	mu     sync.Mutex
	frames []recordedTelemetryFrame
}

func (w *telemetryCaptureWriter) Write(p []byte) (int, error) {
	var frame struct {
		Method string                `json:"method"`
		Params noderec.NodeTelemetry `json:"params"`
	}
	if err := json.Unmarshal(p, &frame); err == nil && frame.Method == schedulerwire.MethodTelemetry {
		w.mu.Lock()
		w.frames = append(w.frames, recordedTelemetryFrame{
			receivedAt: time.Now(),
			value:      frame.Params,
		})
		w.mu.Unlock()
	}
	return len(p), nil
}

func (w *telemetryCaptureWriter) Reset() {
	w.mu.Lock()
	w.frames = nil
	w.mu.Unlock()
}

func (w *telemetryCaptureWriter) Latest(hostUUID string) (recordedTelemetryFrame, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := len(w.frames) - 1; i >= 0; i-- {
		if w.frames[i].value.HostUUID == hostUUID {
			return w.frames[i], true
		}
	}
	return recordedTelemetryFrame{}, false
}

func (w *telemetryCaptureWriter) Count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.frames)
}

// simulatedNodeSampler models nvpair-node-info's SamplingPolicy:
// 10 s idle sampling on background peeks, 5 s sampling with a 6 s lease on
// scheduling-intent polls, plus immediate collection on idle->scheduling raise.
type simulatedNodeSampler struct {
	mu           sync.Mutex
	hostUUID     string
	peerRecordID string
	gpuPct       uint32
	leaseUntil   time.Time
	lastSampleAt time.Time
	sampleSeq    uint64
	pollCount    int
}

func (s *simulatedNodeSampler) poll(now time.Time, renew bool) noderec.NodeTelemetry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pollCount++
	wasActive := now.Before(s.leaseUntil)
	if renew {
		s.leaseUntil = now.Add(6 * time.Second)
	}
	cadence := 10 * time.Second
	if renew || wasActive {
		cadence = 5 * time.Second
	}
	if s.sampleSeq == 0 || (renew && !wasActive) || now.Sub(s.lastSampleAt) >= cadence {
		s.sampleSeq++
		s.lastSampleAt = now
	}
	return noderec.NodeTelemetry{
		HostUUID:          s.hostUUID,
		PeerRecordID:      s.peerRecordID,
		TelemetryValid:    true,
		GPUUtilizationPct: s.gpuPct,
		MSSince:           now.Sub(s.lastSampleAt).Milliseconds(),
		SampleSeq:         s.sampleSeq,
	}
}

func (s *simulatedNodeSampler) polls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pollCount
}

func TestCompetingIdleTelemetryStaysFreshAcrossIdleCycles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := inventoryTestBroker(t)
		peer := verifiedDirectoryForTest(b)
		var demand pollcadence.Demand
		scannerBuf := &lockedBuffer{}
		manualBuf := &lockedBuffer{}
		schedSink := &telemetryCaptureWriter{}

		b.setScanner(&scannerProcess{peer: NewPeer(NewCodec(writeOnlyReadWriter{&demandBridgeWriter{demand: &demand, buf: scannerBuf}}))})
		b.setManualNodes(&rpcWorker{peer: NewPeer(NewCodec(writeOnlyReadWriter{&demandBridgeWriter{demand: &demand, buf: manualBuf}}))})
		b.setScheduler(&rpcWorker{peer: NewPeer(NewCodec(writeOnlyReadWriter{schedSink}))})
		b.store.SetOnChange(b.emitNodesChanged)

		selfSampler := &simulatedNodeSampler{hostUUID: "self", gpuPct: 95}
		peerSampler := &simulatedNodeSampler{hostUUID: "peer", peerRecordID: peer.PeerRecordID, gpuPct: 0}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			demand.Run(ctx, 2*time.Second, pollcadence.IdleInterval, func() {
				now := time.Now()
				renew := demand.Load()
				nodes := b.schedulerNodes()
				for _, n := range nodes {
					switch n.HostUUID {
					case "self":
						b.ingestTelemetryAt(sourceScanner, selfSampler.poll(now, renew), now)
					case "peer":
						b.ingestTelemetryAt(sourceScanner, peerSampler.poll(now, renew), now)
					}
				}
			})
		}()
		defer func() {
			cancel()
			<-loopDone
		}()

		// Phase 1: lone idle node stays on 15 s background peeks and feeds no periodic telemetry.
		b.store.Upsert(EnrichedNode{ID: "self", HostUUID: "self", IdentityVerification: "local"}, sourceScanner)
		synctest.Wait()
		if demand.Load() {
			t.Fatal("lone idle node raised scheduling demand")
		}
		for sec := 0; sec < 20; sec++ {
			time.Sleep(time.Second)
			synctest.Wait()
		}
		if got := selfSampler.polls(); got != 1 {
			t.Fatalf("lone idle node polls in 20 s = %d, want 1 (15 s idle interval)", got)
		}
		if schedSink.Count() != 0 {
			t.Fatalf("lone idle node sent %d telemetry frames to scheduler, want 0", schedSink.Count())
		}

		// Phase 2: 2nd eligible node joins while idle; telemetry must stay <= 10 s for 45 s.
		b.store.Upsert(directoryToEnriched(peer), sourceScanner)
		synctest.Wait()
		if !demand.Load() {
			t.Fatal("competing idle nodes did not raise scheduling demand")
		}
		for sec := 0; sec < 45; sec++ {
			now := time.Now()
			for _, id := range []string{"self", "peer"} {
				frame, ok := schedSink.Latest(id)
				if !ok {
					t.Fatalf("t=%ds: missing scheduler telemetry for %s", sec, id)
				}
				age := frame.value.MSSince + now.Sub(frame.receivedAt).Milliseconds()
				if age > 10_000 {
					t.Fatalf("t=%ds: %s telemetry age = %d ms, exceeds 10000 ms bound", sec, id, age)
				}
			}
			time.Sleep(time.Second)
			synctest.Wait()
		}

		// Phase 3: workload transitions while two nodes remain preserve <= 10 s telemetry.
		b.emitWorkloadEvent("workloads:upsert", upsertJSON(t, map[string]any{
			"id":             "job-1",
			"originatedFrom": "self",
			"state":          "queued",
			"createdAt":      1,
		}))
		b.emitWorkloadEvent("workloads:upsert", upsertJSON(t, map[string]any{
			"id":             "job-1",
			"originatedFrom": "self",
			"state":          "completed",
			"createdAt":      1,
			"completedAt":    2,
		}))
		synctest.Wait()
		if !demand.Load() {
			t.Fatal("competing idle nodes lost scheduling demand after workload completed")
		}
		for sec := 0; sec < 20; sec++ {
			now := time.Now()
			for _, id := range []string{"self", "peer"} {
				frame, ok := schedSink.Latest(id)
				if !ok {
					t.Fatalf("post-job t=%ds: missing telemetry for %s", sec, id)
				}
				age := frame.value.MSSince + now.Sub(frame.receivedAt).Milliseconds()
				if age > 10_000 {
					t.Fatalf("post-job t=%ds: %s telemetry age = %d ms, exceeds 10000 ms bound", sec, id, age)
				}
			}
			time.Sleep(time.Second)
			synctest.Wait()
		}

		// Phase 4: departing peer restores lone-node 15 s idle peeks and stops scheduler telemetry.
		b.store.Remove("peer", sourceScanner)
		b.removeTelemetry(sourceScanner, "peer")
		synctest.Wait()
		if demand.Load() {
			t.Fatal("lone idle node retained scheduling demand after peer departure")
		}
		schedSink.Reset()
		pollsBefore := selfSampler.polls()
		for sec := 0; sec < 20; sec++ {
			time.Sleep(time.Second)
			synctest.Wait()
		}
		if got := selfSampler.polls() - pollsBefore; got != 1 {
			t.Fatalf("returned lone idle node polls in 20 s = %d, want 1", got)
		}
		if schedSink.Count() != 0 {
			t.Fatalf("returned lone idle node sent %d periodic frames to scheduler, want 0", schedSink.Count())
		}
	})
}
