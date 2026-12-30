// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"nvpair-shared/clustertrusttest"
	"nvpair-shared/noderec"
	"nvpair-ui-broker/relay"
)

func TestAppInfoDesktopUnreported(t *testing.T) {
	const peer = "peer"
	for _, origin := range []string{"scanner-peer", "manual-peer", "local", "scanner-preview", "manual-preview", "manual-engine"} {
		t.Run(origin, func(t *testing.T) {
			b := newManualTestBroker(t, peer)
			var client, scheduler syncBuffer
			b.codec = NewCodec(writeOnlyReadWriter{&client})
			b.subscribed = true
			schedulerCodec := NewCodec(writeOnlyReadWriter{&scheduler})
			b.setScheduler(&rpcWorker{peer: NewPeer(schedulerCodec)})
			b.store.SetOnChange(b.emitNodesChanged)
			var relayPayloads [][]noderec.DirectoryNode
			b.relayDir.Subscribe(&relay.Subscriber{Send: func(nodes []noderec.DirectoryNode) {
				relayPayloads = append(relayPayloads, nodes)
			}})
			scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode}
			var verification string
			switch origin {
			case "scanner-peer":
				feedScannerApp(t, scanner, scannerAppFixture(b, peer), nil)
				verification = "verified"
			case "manual-peer":
				b.upsertManualNode(manualStatus(t, b, origin, "127.0.0.2", peer))
				verification = "verified"
			case "local":
				feedScannerApp(t, scanner, noderec.DirectoryNode{HostUUID: b.nodeID, Name: origin, IdentityVerification: "local"}, nil)
				verification = "local"
			case "scanner-preview":
				preview := scannerAppFixture(b, peer)
				preview.PeerRecordID = "stale-proof"
				feedScannerApp(t, scanner, preview, nil)
				verification = "unverified"
			case "manual-preview":
				b.upsertManualNode(manualNodeStatus{ID: origin, Address: "127.0.0.2", Kind: "pair", IdentityVerification: "unverified"})
				verification = "unverified"
			case "manual-engine":
				b.upsertManualNode(manualNodeStatus{ID: origin, Address: "127.0.0.2", Kind: "engine", IdentityVerification: "manual"})
				verification = "manual"
			}
			requestAppInfoSnapshot(b)
			flushAppInfoTestCodec(t, b.codec)
			frames := client.Frames()
			if len(frames) != 2 {
				t.Fatalf("want a notification and a snapshot, got %d frames", len(frames))
			}
			for i, frame := range frames {
				nodes := appInfoFrameNodes(t, frame, i == 0)
				if len(nodes) != 1 || nodes[0].IdentityVerification != verification || nodes[0].App != nil {
					t.Fatalf("unexpected discovery rows: %+v", nodes)
				}
				assertAppUnreportedWire(t, frame, verification == "verified")
			}
			if verification != "verified" {
				return
			}
			flushAppInfoTestCodec(t, schedulerCodec)
			if frames := scheduler.Frames(); len(frames) != 1 {
				t.Fatalf("want a scheduler frame, got %d", len(frames))
			} else {
				assertAppUnreportedWire(t, frames[0], false)
			}
			if len(relayPayloads) != 1 || len(relayPayloads[0]) != 1 || relayPayloads[0][0].HostUUID != peer {
				t.Fatalf("want the peer's relay update, got %+v", relayPayloads)
			}
			wire, err := json.Marshal(relayPayloads[0])
			if err != nil {
				t.Fatal(err)
			}
			assertAppUnreportedWire(t, string(wire), false)
		})
	}
}

func assertAppUnreportedWire(t *testing.T, frame string, want bool) {
	t.Helper()
	field := `"appUnreported":`
	if (!want && strings.Contains(frame, field)) || (want && !strings.Contains(frame, field+"true")) {
		t.Errorf("want appUnreported present and true=%v in frame %s", want, frame)
	}
}

func TestAppInfoDesktopPinWithdrawal(t *testing.T) {
	t.Run("reported", func(t *testing.T) {
		testAppInfoPinWithdrawal(t, &noderec.AppInfo{Version: "1.5.0"})
	})
	t.Run("unreported", func(t *testing.T) {
		testAppInfoPinWithdrawal(t, nil)
	})
}

func testAppInfoPinWithdrawal(t *testing.T, app *noderec.AppInfo) {
	t.Helper()
	const peer = "peer"
	b := inventoryTestBroker(t)
	var client syncBuffer
	b.codec = NewCodec(writeOnlyReadWriter{&client})
	b.subscribed = true
	manual := manualStatus(t, b, "manual-peer", "127.0.0.2", peer)
	if app != nil {
		manual.PeerMetadata.App = &noderec.AppInfo{Version: "1.4.0"}
	}
	b.upsertManualNode(manual)
	scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode}
	feedScannerApp(t, scanner, scannerAppFixture(b, peer), app)
	requestAppInfoSnapshot(b)
	flushAppInfoTestCodec(t, b.codec)
	before := client.Frames()
	if len(before) != 1 {
		t.Fatalf("want a snapshot before withdrawal, got %d frames", len(before))
	}
	nodes := appInfoFrameNodes(t, before[0], false)
	if len(nodes) != 1 || nodes[0].ID != "scanner-peer" || (nodes[0].App == nil) != (app == nil) || (app != nil && *nodes[0].App != *app) {
		t.Fatalf("unexpected discovery before withdrawal: %+v", nodes)
	}
	assertAppUnreportedWire(t, before[0], app == nil)
	client.Reset()
	b.store.SetOnChange(b.emitNodesChanged)

	clustertrusttest.RemovePeerPin(t, b.clusterDir, peer)
	requestAppInfoSnapshot(b) // No inventory reconciliation yet.
	b.withdrawUnauthorizedInventory()
	flushAppInfoTestCodec(t, b.codec)
	frames := client.Frames()
	if len(frames) != 3 {
		t.Fatalf("want a get and both withdrawal notifications, got %d frames", len(frames))
	}
	for i, frame := range frames {
		assertAppUnreportedWire(t, frame, false)
		nodes := appInfoFrameNodes(t, frame, i != 0)
		if i == 2 {
			if len(nodes) != 0 {
				t.Errorf("final withdrawal still has inventory: %+v", nodes)
			}
			continue
		}
		wantID := "scanner-peer"
		if i == 1 {
			wantID = manual.ID
		}
		if len(nodes) != 1 || nodes[0].ID != wantID || nodes[0].HostUUID != peer || nodes[0].IdentityVerification != "verified" || !nodes[0].Trusted {
			t.Fatalf("frame %d did not preserve the selected row: %+v", i, nodes)
		}
		if nodes[0].App != nil {
			t.Errorf("frame %d exposed revoked app version %q", i, nodes[0].App.Version)
		}
	}
}

func TestAppInfoDesktopManualMiss(t *testing.T) {
	for _, survivor := range []string{"none", "alias", "scanner", "scanner without record"} {
		for name, reported := range map[string]bool{"reported": true, "unreported": false} {
			t.Run(survivor+"/"+name, func(t *testing.T) {
				testAppInfoManualMiss(t, survivor, reported)
			})
		}
	}
}

func testAppInfoManualMiss(t *testing.T, survivor string, reported bool) {
	t.Helper()
	const peer = "peer"
	b := newManualTestBroker(t, peer)
	var client syncBuffer
	b.codec = NewCodec(writeOnlyReadWriter{&client})
	b.subscribed = true
	winner := manualStatus(t, b, "a", "127.0.0.2", peer)
	if reported {
		winner.PeerMetadata.App = &noderec.AppInfo{Version: "1.4.0"}
	}
	b.upsertManualNode(winner)
	before := winner.PeerMetadata.App
	var firstApp, finalApp *noderec.AppInfo
	// A chosen scanner row keeps its own signal throughout.
	intermediateSignal := false
	switch survivor {
	case "alias":
		alias := manualStatus(t, b, "b", "127.0.0.3", peer)
		if reported {
			finalApp = &noderec.AppInfo{Version: "1.5.0"}
			alias.PeerMetadata.App = finalApp
		}
		b.upsertManualNode(alias)
	case "scanner", "scanner without record":
		var app *noderec.AppInfo
		if survivor == "scanner" {
			app = &noderec.AppInfo{Version: "1.5.0"}
		}
		scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode}
		feedScannerApp(t, scanner, scannerAppFixture(b, peer), app)
		before, firstApp, finalApp = app, app, app
		intermediateSignal = app == nil
	}
	assertAppDiscovery(t, b, &client, before, true, false)

	hooks := 0
	b.store.SetOnChange(func() {
		b.emitNodesChanged()
		if hooks == 0 {
			requestAppInfoSnapshot(b)
		}
		hooks++
	})
	b.upsertManualNode(manualNodeStatus{ID: winner.ID, Address: winner.Address, Kind: "pair", IdentityVerification: "unverified"})
	requestAppInfoSnapshot(b)
	flushAppInfoTestCodec(t, b.codec)
	frames := client.Frames()
	// One preview publication and one removal/reprojection; no App-only event.
	if hooks != 2 || len(frames) != hooks+2 {
		t.Fatalf("got %d hooks and %d frames, want two hooks plus two get responses", hooks, len(frames))
	}
	for i := range 2 {
		nodes := appInfoFrameNodes(t, frames[i], i == 0)
		if len(nodes) != 2 {
			t.Fatalf("frame %d: want preview and old row, got %+v", i, nodes)
		}
		assertManualMissApp(t, nodes, peer, firstApp, true)
		assertMissSignal(t, i, nodes, peer, intermediateSignal)
	}
	for i := 2; i < len(frames); i++ {
		nodes := appInfoFrameNodes(t, frames[i], i == 2)
		assertManualMissApp(t, nodes, peer, finalApp, survivor != "none")
		assertMissSignal(t, i, nodes, peer, survivor != "none" && finalApp == nil)
	}
}

func assertMissSignal(t *testing.T, frame int, nodes []AvailableNode, peer string, want bool) {
	t.Helper()
	for _, n := range nodes {
		if wantRow := want && n.HostUUID == peer; n.AppUnreported != wantRow {
			t.Errorf("frame %d: row %q appUnreported=%v, want %v", frame, n.ID, n.AppUnreported, wantRow)
		}
	}
}

// The slot keeps the smallest alias, so another alias leaving it reprojects an
// identical payload; dropping the retiring mark must still be published.
func TestAppInfoDesktopRetiringEqualSurvivor(t *testing.T) {
	const peer = "peer"
	b := newManualTestBroker(t, peer)
	var client syncBuffer
	b.codec = NewCodec(writeOnlyReadWriter{&client})
	b.subscribed = true
	b.upsertManualNode(manualStatus(t, b, "a", "127.0.0.2", peer))
	leaver := manualStatus(t, b, "b", "127.0.0.3", peer)
	b.upsertManualNode(leaver)
	b.store.SetOnChange(b.emitNodesChanged)
	b.upsertManualNode(manualNodeStatus{ID: leaver.ID, Address: leaver.Address, Kind: "pair", IdentityVerification: "unverified"})
	flushAppInfoTestCodec(t, b.codec)
	frames := client.Frames()
	if len(frames) != 2 {
		t.Fatalf("want the preview and one reprojection notification, got %d frames", len(frames))
	}
	for i, frame := range frames {
		nodes := appInfoFrameNodes(t, frame, true)
		if !slices.ContainsFunc(nodes, func(n AvailableNode) bool { return n.HostUUID == peer }) {
			t.Fatalf("frame %d: no peer row; nodes=%+v", i, nodes)
		}
		assertMissSignal(t, i, nodes, peer, i == 1)
	}
}

func TestAppInfoManualSelfAlias(t *testing.T) {
	b := newManualTestBroker(t)
	var client syncBuffer
	b.codec = NewCodec(writeOnlyReadWriter{&client})
	b.subscribed = true
	b.store.SetOnChange(b.emitNodesChanged)
	scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode}
	local := noderec.DirectoryNode{HostUUID: b.nodeID, Name: "local", IdentityVerification: "local", Trusted: true}
	feedScannerApp(t, scanner, local, nil)
	flushAppInfoTestCodec(t, b.codec)
	client.Reset()
	manual := manualStatus(t, b, "self-alias", "127.0.0.1", b.nodeID)
	manual.PeerMetadata.App = &noderec.AppInfo{Version: "1.4.0"}
	if n := b.manualToDirectoryNode(manual, b.nodeID); !n.ServicePeer() || n.App != nil {
		t.Errorf("manual self directory should keep proof without App: %+v", n)
	}
	enriched := manualToEnriched(manual)
	b.annotateManualTrust(&enriched, manual)
	if !enriched.Trusted || enriched.App != nil {
		t.Errorf("manual self enrichment should keep proof without App: %+v", enriched)
	}
	b.upsertManualNode(manual)
	flushAppInfoTestCodec(t, b.codec)
	client.Reset()
	scanner.handleNotify(noderec.NotifyNodeRemoved, mustManualLossJSON(t, noderec.NodeEvent{Node: local}))
	// This exercises both the verified alias notification and its get projection.
	requestAppInfoSnapshot(b)
	flushAppInfoTestCodec(t, b.codec)
	frames := client.Frames()
	if len(frames) != 2 {
		t.Fatalf("want a self alias notification and snapshot, got %d frames", len(frames))
	}
	for i, frame := range frames {
		nodes := appInfoFrameNodes(t, frame, i == 0)
		if len(nodes) != 1 || nodes[0].HostUUID != b.nodeID || nodes[0].IdentityVerification != "verified" || nodes[0].App != nil {
			t.Fatalf("unexpected self alias rows: %+v", nodes)
		}
		assertAppUnreportedWire(t, frame, false)
	}
	client.Reset()

	// Independently exercise the desktop boundary for a verified self record.
	enriched.App = manual.PeerMetadata.App
	b.store.Upsert(enriched, sourceManual)
	flushAppInfoTestCodec(t, b.codec)
	client.Reset()
	assertAppDiscovery(t, b, &client, nil, true, false)
}

func requestAppInfoSnapshot(b *Broker) {
	id := json.RawMessage(`1`)
	b.handleMessage(&Message{Method: "discovery:get-nodes", ID: &id})
}

func appInfoFrameNodes(t *testing.T, frame string, notify bool) []AvailableNode {
	t.Helper()
	var msg Message
	if err := json.Unmarshal([]byte(frame), &msg); err != nil {
		t.Fatal(err)
	}
	if notify {
		var nodes []AvailableNode
		if err := json.Unmarshal(msg.Params, &nodes); err != nil || msg.Method != "discovery:nodes-changed" {
			t.Fatalf("expected discovery:nodes-changed: %s (%v)", frame, err)
		}
		return nodes
	}
	var result GetNodesResult
	if err := json.Unmarshal(msg.Result, &result); err != nil || msg.ID == nil || string(*msg.ID) != "1" || msg.Error != nil {
		t.Fatalf("expected discovery:get-nodes response: %s (%v)", frame, err)
	}
	return result.Nodes
}

func assertManualMissApp(t *testing.T, nodes []AvailableNode, peer string, app *noderec.AppInfo, present bool) {
	t.Helper()
	preview, foundPeer := false, false
	for _, n := range nodes {
		if n.HostUUID == peer {
			foundPeer = true
			if !n.Trusted || n.IdentityVerification != "verified" || (n.App == nil) != (app == nil) || (app != nil && n.App != nil && *n.App != *app) {
				t.Errorf("peer row has an incorrect app record (has app=%v, want app=%v, verified=%q, trusted=%v)", n.App != nil, app != nil, n.IdentityVerification, n.Trusted)
			}
		} else if n.ID == "a" && n.IdentityVerification == "unverified" && !n.Trusted && n.App == nil {
			preview = true
		}
	}
	if !preview || foundPeer != present {
		t.Errorf("preview=%v peer=%v, want preview and peer=%v; nodes=%+v", preview, foundPeer, present, nodes)
	}
}
