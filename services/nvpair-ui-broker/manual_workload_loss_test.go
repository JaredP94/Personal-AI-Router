// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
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

func TestManualWorkloadLossTrustRefreshAliases(t *testing.T) {
	for _, outcome := range []string{"recovery", "deadline", "trust-ends"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupManualLoss(t)
				// The display alias only has node-info; the other alias supplies the engine route.
				a, b := f.good, f.good
				meta := *a.PeerMetadata
				meta.Services = map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: a.NodeInfoPort}
				a.PeerMetadata, a.OllamaUp, a.OllamaPort = &meta, false, 0
				b.ID, b.Address = "b", "192.0.2.3"
				f.manual(t, "node/updated", a)
				f.manual(t, "node/discovered", b)
				f.b.refreshManualNodesTrust()
				for _, want := range []manualNodeStatus{a, b} {
					if !reflect.DeepEqual(f.b.manualNodeStatuses[want.ID].status, want) {
						t.Errorf("trust refresh changed cached status for %s", want.ID)
					}
				}
				routes := f.b.relayDir.Snapshot(noderec.ServiceOllama)
				if len(routes) != 1 || routes[0].Name != a.ID || routes[0].IP != b.Address {
					t.Fatalf("refresh changed the projected display identity or engine route: %+v", routes)
				}
				if outcome == "trust-ends" {
					clustertrusttest.RemovePeerPin(t, f.b.clusterDir, "peer")
					f.b.refreshManualNodesTrust()
					for _, id := range []string{a.ID, b.ID} {
						if f.b.manualNodeKeys[id] == "peer" || f.b.manualNodeStatuses[id].status.PeerRecordID != "" {
							t.Errorf("alias %s retained the retired peer proof", id)
						}
					}
					if f.b.hasDecisionInventory("peer") || len(f.b.relayDir.Snapshot(noderec.ServiceOllama)) != 0 {
						t.Error("trust refresh did not withdraw the peer")
					}
					f.expect(t, "when trust ends", "failed", "failed")
					return
				}
				missB := f.miss
				missB.ID, missB.Address = b.ID, b.Address
				f.manual(t, "node/updated", missB)
				f.expect(t, "after the engine alias misses", "running", "running")
				f.manual(t, "node/updated", f.miss)
				f.expect(t, "after the last alias misses at its unchanged address", "running", "running")
				if f.b.hasDecisionInventory("peer") || len(f.b.relayDir.Snapshot(noderec.ServiceOllama)) != 0 {
					t.Error("last miss did not withdraw proof and route")
				}
				time.Sleep(30*time.Second - time.Nanosecond)
				synctest.Wait()
				f.expect(t, "just before the deadline", "running", "running")
				if outcome == "recovery" {
					f.manual(t, "node/updated", b)
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				if outcome == "recovery" {
					f.expect(t, "past the cancelled deadline", "running", "running")
				} else {
					f.expect(t, "at the deadline", "failed", "failed")
				}
			})
		})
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
		if _, ok := f.b.workloads.Get("peer", "unproven-active"); !ok {
			t.Error("relayed origin report for a locally undiscovered participant was rejected")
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

func TestManualWorkloadLossReviewSourceHandoff(t *testing.T) {
	for _, order := range []string{"scanner-first", "manual-first", "scanner-survives", "scanner-arrives"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupManualLoss(t)
				sp := f.scanner()
				sp.onNodeLost = f.b.onScannerNodeLost
				node := verifiedDirectoryForTest(f.b)
				node.IP = "192.0.2.3" // different addresses make source removal observable
				params := mustManualLossJSON(t, noderec.NodeEvent{Node: node})
				if order != "scanner-arrives" {
					sp.handleNotify(noderec.NotifyNodeDiscovered, params)
				}
				removeScanner := func() { sp.handleNotify(noderec.NotifyNodeRemoved, params) }
				switch order {
				case "scanner-first":
					f.b.beforeManualClaimRemoval = removeScanner
				case "manual-first":
					f.b.store.SetOnChange(func() {
						f.b.store.mu.RLock()
						sources := f.b.store.nodes["peer"]
						f.b.store.mu.RUnlock()
						if sources.manual == nil && sources.scanner != nil {
							f.b.store.SetOnChange(nil)
							removeScanner()
						}
					})
				case "scanner-arrives":
					f.b.beforeManualClaimRemoval = func() { sp.handleNotify(noderec.NotifyNodeDiscovered, params) }
				}
				f.manual(t, "node/updated", f.miss)
				f.expect(t, "after manual miss", "running", "running")
				if order == "scanner-arrives" || order == "scanner-survives" {
					if !f.b.hasDecisionInventory("peer") {
						t.Fatal("live scanner proof was lost")
					}
					removeScanner()
					f.expect(t, "subsequent scanner eviction is immediate", "failed", "failed")
					return
				}
				if f.b.hasDecisionInventory("peer") {
					t.Fatal("both claims should be gone")
				}
				time.Sleep(manualWorkloadLossGrace)
				synctest.Wait()
				f.expect(t, "neither source survived the handoff", "failed", "failed")
			})
		})
	}
}

func TestManualWorkloadLossReviewTrustWithdrawal(t *testing.T) {
	for _, change := range []string{"pin-before-miss", "pin-during-miss", "remote-removal", "cluster-leave", "new-proof-survives"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupManualLoss(t)
				if change == "pin-before-miss" {
					clustertrusttest.WritePeerPin(t, f.b.clusterDir, "peer")
					f.manual(t, "node/updated", f.miss)
					f.expect(t, "already invalid before the miss", "failed", "failed")
					return
				}
				f.manual(t, "node/updated", f.miss)
				method, params := "cluster:trust-changed", json.RawMessage(`{}`)
				switch change {
				case "pin-during-miss", "new-proof-survives":
					clustertrusttest.WritePeerPin(t, f.b.clusterDir, "peer")
					f.manual(t, "node/updated", f.good) // report still carries the retired pin
					if f.b.hasDecisionInventory("peer") {
						t.Fatal("stale proof reentered decision inventory")
					}
					if change == "new-proof-survives" {
						sp := f.scanner()
						// Reconcile trust as if the proof callback has not yet run.
						sp.onNodeProven = nil
						sp.handleNotify(noderec.NotifyNodeDiscovered, mustManualLossJSON(t, noderec.NodeEvent{Node: verifiedDirectoryForTest(f.b)}))
						if !f.b.hasDecisionInventory("peer") {
							t.Fatal("replacement proof did not enter decision inventory")
						}
					}
				case "remote-removal":
					clustertrusttest.RemovePeerPin(t, f.b.clusterDir, "peer")
				case "cluster-leave":
					if err := os.WriteFile(filepath.Join(f.b.clusterDir, "admission.json"), []byte(`{"counter":2,"activated":2,"retired":true}`), 0o600); err != nil {
						t.Fatal(err)
					}
					method = "cluster:identity-changed"
				}
				f.b.forwardClusterManagerNotification(method, params)
				if change == "new-proof-survives" {
					f.expect(t, "current inventory survives the retired binding", "running", "running")
					return
				}
				f.expect(t, "explicit trust withdrawal during grace", "failed", "failed")
				f.remote(t, "relayed-after-revocation", "running")
				if _, ok := f.b.workloads.Get("peer", "relayed-after-revocation"); !ok {
					t.Error("former binding denied admission after the wait ended")
				}
			})
		})
	}
}

func TestManualWorkloadLossReviewWithdrawnRecovery(t *testing.T) {
	for _, source := range []nodeSource{sourceManual, sourceScanner} {
		t.Run(map[nodeSource]string{sourceManual: "manual", sourceScanner: "scanner"}[source], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupManualLoss(t)
				f.manual(t, "node/updated", f.miss)
				// Model an inventory withdrawal between publication and its recovery callback.
				f.b.store.SetOnChange(func() {
					if f.b.hasDecisionInventory("peer") {
						f.b.store.SetOnChange(nil)
						f.b.store.Remove("peer", source)
					}
				})
				if source == sourceManual {
					f.manual(t, "node/updated", f.good)
				} else {
					f.scanner().handleNotify(noderec.NotifyNodeDiscovered, mustManualLossJSON(t, noderec.NodeEvent{Node: verifiedDirectoryForTest(f.b)}))
				}
				if f.b.hasDecisionInventory("peer") {
					t.Fatal("recovery proof survived withdrawal")
				}
				time.Sleep(manualWorkloadLossGrace)
				synctest.Wait()
				f.expect(t, "withdrawn proof cannot cancel grace", "failed", "failed")
			})
		})
	}
}

func TestManualWorkloadLossAppOnlyRecoveryRestartsGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupManualLoss(t)
		f.manual(t, "node/updated", f.miss)
		f.b.store.SetOnChange(func() {
			if f.b.hasDecisionInventory("peer") {
				f.b.store.SetOnChange(nil)
				f.b.store.Remove("peer", sourceManual)
			}
		})
		f.manual(t, "node/updated", f.good)
		if f.b.hasDecisionInventory("peer") {
			t.Fatal("first recovery survived withdrawal")
		}
		time.Sleep(10 * time.Second)
		updated := f.good
		meta := *updated.PeerMetadata
		meta.App = &noderec.AppInfo{Version: "1.4.0"}
		updated.PeerMetadata = &meta
		f.manual(t, "node/updated", updated)
		if !f.b.hasDecisionInventory("peer") {
			t.Fatal("app-only recovery did not restore decision inventory")
		}
		f.manual(t, "node/updated", f.miss)
		if f.b.hasDecisionInventory("peer") {
			t.Fatal("second miss left decision inventory")
		}
		time.Sleep(manualWorkloadLossGrace - 10*time.Second)
		synctest.Wait()
		f.expect(t, "at the superseded deadline", "running", "running")
		time.Sleep(10*time.Second - time.Nanosecond)
		synctest.Wait()
		f.expect(t, "just before the new deadline", "running", "running")
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		f.expect(t, "at the new deadline", "failed", "failed")
	})
}

func TestManualWorkloadLossReviewAddressReplacement(t *testing.T) {
	for _, timing := range []string{"before-miss", "during-miss", "after-worker-restart", "same-hostname"} {
		t.Run(timing, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupManualLoss(t)
				if timing == "same-hostname" {
					// The worker reports the configured hostname even when its dial resolves
					// to a different IP; neither proof metadata nor a miss replaces it.
					f.good.Address, f.miss.Address = "lab.example", "lab.example"
					f.manual(t, "node/updated", f.good)
					f.manual(t, "node/updated", f.miss)
					f.expect(t, "same configured hostname", "running", "running")
					return
				}
				if timing != "before-miss" {
					f.manual(t, "node/updated", f.miss)
					if timing == "after-worker-restart" {
						f.b.clearManualNodesState()
					}
				}
				replacement := f.miss
				replacement.Address = "192.0.2.9"
				f.manual(t, "node/updated", replacement)
				f.expect(t, "configured endpoint replaced", "failed", "failed")
				time.Sleep(manualWorkloadLossGrace)
				synctest.Wait()
				in := storeIncoming("third-party-job", "third-party", "ollama", "run", "running", "peer")
				f.b.forwardWorkloadManagerNotification("workloads:upsert", mustManualLossJSON(t, map[string]json.RawMessage{"workloadInfo": in.Info}))
				if _, ok := f.b.workloads.Get("third-party", "third-party-job"); !ok {
					t.Error("replacement preview denied a third party's report about its executor")
				}
			})
		})
	}
}

// Run a transition while the first failure is emitting: the sweep has selected
// both jobs but cannot apply its second inference until the first one returns.
func TestManualWorkloadLossReviewExpiryGuardsEachJob(t *testing.T) {
	for _, event := range []string{"proof", "proof-before-callback", "new-wait", "new-sighting"} {
		t.Run(event, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupManualLoss(t)
				reached, resume := make(chan struct{}), make(chan struct{})
				f.b.codec = NewCodec(&manualLossWriter{beforeFirstWrite: func() {
					close(reached)
					<-resume
				}})
				f.manual(t, "node/updated", f.miss)
				time.Sleep(manualWorkloadLossGrace)
				synctest.Wait()
				select {
				case <-reached:
				default:
					close(resume)
					t.Fatal("expiry never began emitting failures")
				}
				first, _ := f.b.workloads.Get("self", "local")
				secondOrigin, secondID, executor := "self", "local", "peer"
				if first.State == "failed" {
					secondOrigin, secondID, executor = "peer", "remote", "self"
				}
				switch event {
				case "proof":
					f.manual(t, "node/updated", f.good)
				case "proof-before-callback":
					f.b.store.Upsert(directoryToEnriched(verifiedDirectoryForTest(f.b)), sourceScanner)
				case "new-wait":
					f.manual(t, "node/updated", f.good)
					f.manual(t, "node/updated", f.miss)
				case "new-sighting":
					// Deliver a sighting while the first inference is still emitting.
					in := storeIncoming(secondID, secondOrigin, "ollama", "run", "running", executor)
					f.b.workloads.Apply(in) // identical reassertions also refresh LastSeen
				}
				close(resume)
				synctest.Wait()
				if job, ok := f.b.workloads.Get(secondOrigin, secondID); !ok || job.State != "running" {
					t.Errorf("queued inference overwrote a live job after %s: %q", event, job.State)
				}
			})
		})
	}
}

type manualLossWriter struct {
	bytes.Buffer
	beforeFirstWrite func()
}

func (w *manualLossWriter) Write(p []byte) (int, error) {
	if hook := w.beforeFirstWrite; hook != nil {
		w.beforeFirstWrite = nil
		hook()
	}
	return w.Buffer.Write(p)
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
