// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"testing"

	"nvpair-shared/clustertrusttest"
	"nvpair-shared/noderec"
)

func TestAppInfoDesktopPinWithdrawal(t *testing.T) {
	const peer = "peer"
	b := inventoryTestBroker(t)
	var client syncBuffer
	b.codec = NewCodec(writeOnlyReadWriter{&client})
	b.subscribed = true
	manual := manualStatus(t, b, "manual-peer", "127.0.0.2", peer)
	manual.PeerMetadata.App = &noderec.AppInfo{Version: "1.4.0"}
	b.upsertManualNode(manual)
	scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode}
	app := &noderec.AppInfo{Version: "1.5.0"}
	feedScannerApp(t, scanner, scannerAppFixture(b, peer), app)
	assertAppDiscovery(t, b, &client, app, true, false)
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
	for _, survivor := range []string{"none", "alias", "scanner"} {
		t.Run(survivor, func(t *testing.T) {
			const peer = "peer"
			b := newManualTestBroker(t, peer)
			var client syncBuffer
			b.codec = NewCodec(writeOnlyReadWriter{&client})
			b.subscribed = true
			winner := manualStatus(t, b, "a", "127.0.0.2", peer)
			winner.PeerMetadata.App = &noderec.AppInfo{Version: "1.4.0"}
			b.upsertManualNode(winner)
			survivingApp := noderec.AppInfo{Version: "1.5.0"}
			var firstApp, finalApp *noderec.AppInfo
			switch survivor {
			case "alias":
				alias := manualStatus(t, b, "b", "127.0.0.3", peer)
				alias.PeerMetadata.App = &survivingApp
				b.upsertManualNode(alias)
				finalApp = &survivingApp
			case "scanner":
				scanner := &scannerProcess{store: b.store, relayDir: b.relayDir, authorize: b.authorizedDirectoryNode}
				feedScannerApp(t, scanner, scannerAppFixture(b, peer), &survivingApp)
				firstApp, finalApp = &survivingApp, &survivingApp
			}
			before := winner.PeerMetadata.App
			if survivor == "scanner" {
				before = &survivingApp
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
			}
			assertManualMissApp(t, appInfoFrameNodes(t, frames[len(frames)-1], false), peer, finalApp, survivor != "none")
		})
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
	assertAppDiscovery(t, b, &client, nil, true, true)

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
