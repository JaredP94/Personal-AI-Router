// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/clustertrusttest"
	"nvpair-shared/noderec"
	"nvpair-ui-broker/workloadstore"
)

type manualLossFixture struct {
	b          *Broker
	good, miss manualNodeStatus
	client     bytes.Buffer
}

func setupManualLoss(t *testing.T) *manualLossFixture {
	t.Helper()
	b := inventoryTestBroker(t)
	good := ownedManualStatus(t, b, manualNodeStatus{Kind: "pair", ID: "alias", Address: "192.0.2.2", HostUUID: "peer", NodeInfoUp: true, OllamaUp: true})
	good.IdentityVerification = "verified"
	good.PeerMetadata.Services[noderec.ServiceOllama] = 11434
	good.PeerMetadata.Services[noderec.ServiceNodeInfo] = 14318
	good.OllamaPort, good.NodeInfoPort = 11434, 14318
	f := &manualLossFixture{b: b, good: good, miss: manualNodeStatus{Kind: "pair", ID: good.ID, Address: good.Address, IdentityVerification: "unverified"}}
	b.codec = NewCodec(&f.client)
	b.workloadsSubscribed = true
	f.manual(t, "node/discovered", good)
	b.ingestTelemetry(sourceManual, noderec.NodeTelemetry{HostUUID: "peer", PeerRecordID: good.PeerRecordID, TelemetryValid: true, GPUUtilizationPct: 42})
	if !b.hasDecisionInventory("peer") || len(b.relayDir.Snapshot(noderec.ServiceOllama)) != 1 || len(b.telemetry.Snapshot(time.Now())) != 1 {
		t.Fatal("initial manual-only peer did not establish inventory, route and telemetry")
	}
	f.local(t, "local", "running", "workload:started")
	f.remote(t, "remote", "running")
	f.expect(t, "initial", "running", "running")
	return f
}

func (f *manualLossFixture) manual(t *testing.T, method string, s manualNodeStatus) {
	t.Helper()
	f.b.forwardManualNodesNotification(method, mustManualLossJSON(t, s))
}

func (f *manualLossFixture) local(t *testing.T, id, state, method string) {
	t.Helper()
	in := storeIncoming(id, "self", "ollama", "run", state, "peer")
	f.b.routeProxyWorkloadMethod(method, mustManualLossJSON(t, map[string]json.RawMessage{"workloadInfo": in.Info}))
}

func (f *manualLossFixture) remote(t *testing.T, id, state string) {
	t.Helper()
	in := storeIncoming(id, "peer", "ollama", "run", state, "self")
	f.b.forwardWorkloadManagerNotification("workloads:upsert", mustManualLossJSON(t, map[string]json.RawMessage{"workloadInfo": in.Info}))
}

func mustManualLossJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f *manualLossFixture) expect(t *testing.T, step, local, remote string) {
	t.Helper()
	for _, job := range []struct{ origin, id, want string }{{"self", "local", local}, {"peer", "remote", remote}} {
		got, ok := f.b.workloads.Get(job.origin, job.id)
		if !ok || got.State != job.want {
			t.Errorf("%s: %s workload = %q (inferred=%v), want %q", step, job.id, got.State, got.Inferred, job.want)
		}
	}
}

func TestManualWorkloadLossDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupManualLoss(t)
		f.manual(t, "node/updated", f.miss)
		for range 2 {
			time.Sleep(10 * time.Second)
			// Only the first changed probe is normally published; sending the
			// same preview again must not extend the deadline.
			f.manual(t, "node/updated", f.miss)
		}
		time.Sleep(10*time.Second - time.Nanosecond)
		synctest.Wait()
		f.expect(t, "just before the deadline", "running", "running")
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		f.expect(t, "at the deadline", "failed", "failed")
	})
}

func TestManualWorkloadLossNewWindowAfterRecovery(t *testing.T) {
	for _, source := range []string{"manual", "other manual alias"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupManualLoss(t)
				f.manual(t, "node/updated", f.miss)
				time.Sleep(10 * time.Second)
				switch source {
				case "manual":
					f.manual(t, "node/updated", f.good)
					f.manual(t, "node/updated", f.miss)
				case "other manual alias":
					otherGood, otherMiss := f.good, f.miss
					otherGood.ID, otherMiss.ID = "other", "other"
					f.manual(t, "node/discovered", otherGood)
					f.manual(t, "node/updated", otherMiss)
				}
				time.Sleep(20 * time.Second)
				synctest.Wait()
				f.expect(t, "first deadline after second miss", "running", "running")
				time.Sleep(10 * time.Second)
				synctest.Wait()
				f.expect(t, "fresh deadline after second miss", "failed", "failed")
			})
		})
	}
}

func TestManualWorkloadLossExplicitDeparture(t *testing.T) {
	for _, departure := range []string{"remove", "different identity"} {
		t.Run(departure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupManualLoss(t)
				f.manual(t, "node/updated", f.miss)
				time.Sleep(10 * time.Second)
				f.expect(t, "before explicit departure", "running", "running")
				if departure == "remove" {
					f.manual(t, "node/removed", f.miss)
				} else {
					clustertrusttest.WritePeerPin(t, f.b.clusterDir, "replacement")
					f.b.mesh.Refresh()
					replacement := f.good
					replacement.HostUUID = "replacement"
					replacement = ownedManualStatus(t, f.b, replacement)
					f.manual(t, "node/updated", replacement)
					if !f.b.hasDecisionInventory("replacement") {
						t.Fatal("replacement identity was not admitted")
					}
				}
				f.expect(t, "after explicit departure", "failed", "failed")
			})
		})
	}
}

func TestManualWorkloadLossEventsDuringWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupManualLoss(t)
		f.manual(t, "node/updated", f.miss)
		time.Sleep(10 * time.Second)
		f.remote(t, "unproven-active", "running")
		if _, ok := f.b.workloads.Get("peer", "unproven-active"); ok {
			t.Error("remote active claim against known unproven peer was accepted")
		}
		f.local(t, "already-routed", "running", "workload:started")
		if got, ok := f.b.workloads.Get("self", "already-routed"); !ok || got.State != "running" || got.ScheduledOn != "peer" {
			t.Errorf("local proxy report lost during grace: %+v", got)
		}
		f.remote(t, "remote", "completed")
		f.local(t, "local", "completed", "workload:completed")
		f.expect(t, "terminal events during grace", "completed", "completed")
		time.Sleep(20 * time.Second)
		synctest.Wait()
		f.expect(t, "real endings after deadline", "completed", "completed")
		if got, ok := f.b.workloads.Get("self", "already-routed"); !ok || got.State != "failed" {
			t.Errorf("newly tracked workload missed by expiry: %+v", got)
		}
	})
}

func TestManualWorkloadLossWorkerRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupManualLoss(t)
		f.manual(t, "node/updated", f.miss)
		time.Sleep(10 * time.Second)
		f.b.clearManualNodesState()
		f.manual(t, "node/discovered", f.miss)
		f.expect(t, "replacement worker has not proved peer yet", "running", "running")
		time.Sleep(20 * time.Second)
		synctest.Wait()
		f.expect(t, "original deadline after restart", "failed", "failed")
	})
}

func TestManualWorkloadLossShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupManualLoss(t)
		f.manual(t, "node/updated", f.miss)
		f.b.stopManualWorkloadLoss()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		f.expect(t, "after broker stops", "running", "running")
	})
}

func TestManualWorkloadLossScannerRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupManualLoss(t)
		f.manual(t, "node/updated", f.miss)
		time.Sleep(10 * time.Second)
		sp := f.scanner()
		node := verifiedDirectoryForTest(f.b)
		params := mustManualLossJSON(t, noderec.NodeEvent{Node: node})
		sp.handleNotify(noderec.NotifyNodeDiscovered, params)
		if !f.b.hasDecisionInventory("peer") {
			t.Fatal("scanner proof not accepted")
		}
		// Isolate cancellation of the old manual deadline from the scanner's
		// independently immediate node-loss sweep (not wired in this fixture).
		sp.handleNotify(noderec.NotifyNodeRemoved, params)
		if f.b.hasDecisionInventory("peer") {
			t.Fatal("scanner proof still present at the old deadline")
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		f.expect(t, "scanner cancelled old manual deadline", "running", "running")
	})
}

func (f *manualLossFixture) scanner() *scannerProcess {
	return &scannerProcess{store: f.b.store, relayDir: f.b.relayDir, authorize: f.b.authorizedDirectoryNode, onNodeProven: f.b.cancelManualWorkloadLosses}
}

func TestManualWorkloadLossRecoversAfterOneMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupManualLoss(t)
		f.manual(t, "node/updated", f.miss)
		if f.b.hasDecisionInventory("peer") || len(f.b.relayDir.Snapshot(noderec.ServiceOllama)) != 0 || len(f.b.telemetry.Snapshot(time.Now())) != 0 {
			t.Fatal("first miss did not remove decision inventory, route and telemetry")
		}
		f.expect(t, "first miss", "running", "running")
		time.Sleep(10 * time.Second)
		f.manual(t, "node/updated", f.good)
		f.expect(t, "good probe alone", "running", "running")
		time.Sleep(20 * time.Second)
		f.remote(t, "remote", "running") // peer's next authoritative heartbeat
		f.expect(t, "peer heartbeat", "running", "running")
		f.local(t, "local", "completed", "workload:completed")
		f.remote(t, "remote", "completed")
		f.expect(t, "real endings", "completed", "completed")
		dec := json.NewDecoder(&f.client)
		for _, want := range []string{"running", "running", "completed", "completed"} {
			var msg Message
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			var env struct {
				WorkloadInfo json.RawMessage `json:"workloadInfo"`
			}
			if err := json.Unmarshal(msg.Params, &env); err != nil {
				t.Fatal(err)
			}
			got, ok := workloadstore.ParseIncoming(env.WorkloadInfo)
			if msg.Method != "workloads:upsert" || !ok || got.State != want {
				t.Errorf("client event for %s: %s %q, want workloads:upsert %q", got.ID, msg.Method, got.State, want)
			}
		}
		if dec.More() {
			t.Error("client received extra workload notifications")
		}
	})
}
