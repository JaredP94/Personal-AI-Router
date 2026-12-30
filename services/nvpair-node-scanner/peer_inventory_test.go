// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"reflect"
	"testing"

	"nvpair-shared/noderec"
)

func TestVerifiedPeerCarriesAppInfo(t *testing.T) {
	const peer = "uuid-peer"
	newFixture := func(t *testing.T) (*daemon, *notifyCapture, NodeInfoResponse) {
		t.Helper()
		d, _, _ := secureInventoryFixture(t, peer)
		capture := &notifyCapture{}
		d.codec = NewCodec(capture)
		info := NodeInfoResponse{PeerRecordID: d.mesh.PeerRecordID(peer), PeerMetadata: &noderec.PeerMetadataParams{
			HostUUID: peer, Name: "paired-peer", Services: map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: 14318, noderec.ServiceOllama: 11434},
		}}
		if info.PeerRecordID == "" {
			t.Fatal("fixture lacks current peer proof")
		}
		return d, capture, info
	}
	assertNode := func(t *testing.T, node noderec.DirectoryNode, want *noderec.AppInfo) {
		t.Helper()
		if !node.ServicePeer() || node.Services[noderec.ServiceOllama].Port != 11434 {
			t.Fatalf("peer is not trusted with its services: %+v", node)
		}
		assertScannerApp(t, node, want)
	}
	first := noderec.AppInfo{Version: "1.4.0", LatestVersion: "1.5.0", UpdateStep: "downloading"}
	changed := first
	changed.UpdateStep = "installing"
	same := changed
	invalid := noderec.AppInfo{Version: "<b>1.4.0</b>"}
	for _, tc := range []struct {
		name               string
		seed               bool
		prior, input, want *noderec.AppInfo
		updates            int
	}{
		{"first", false, nil, &first, &first, 1},
		{"changed", true, &first, &changed, &changed, 1},
		{"same value", true, &changed, &same, &same, 0},
		{"omitted", true, &changed, nil, nil, 1},
		{"resumed", true, nil, &first, &first, 1},
		{"invalid", true, &first, &invalid, nil, 1},
		{"restored", true, &invalid, &first, &first, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, capture, info := newFixture(t)
			if tc.seed {
				prior := noderec.DirectoryNode{HostUUID: peer, ClusterUUID: peer}
				info.PeerMetadata.App = tc.prior
				applyAuthenticatedInfo(&prior, info, "127.0.0.1")
				d.publishVerified(prior, "")
				stored, ok := d.dir.get(peer)
				if !ok {
					t.Fatal("missing seed observation")
				}
				assertNode(t, stored, noderec.ValidAppInfo(tc.prior))
			}
			before := len(capture.nodes(t))
			// Rebuild the authenticated snapshot as the browse path does.
			node := noderec.DirectoryNode{HostUUID: peer, ClusterUUID: peer}
			info.PeerMetadata.App = tc.input
			applyAuthenticatedInfo(&node, info, "127.0.0.1")
			assertNode(t, node, tc.want)
			d.publishVerified(node, "")
			stored, ok := d.dir.get(peer)
			if !ok {
				t.Fatal("missing verified node in directory")
			}
			assertNode(t, stored, tc.want)
			nodes := capture.nodes(t)
			if diff := len(nodes) - before; diff != tc.updates {
				t.Fatalf("published %d updates, want %d", diff, tc.updates)
			}
			if tc.updates > 0 {
				assertNode(t, nodes[before], tc.want)
			}
		})
	}
	// Give withdrawal its own positive control even under a subtest filter.
	t.Run("withdrawn", func(t *testing.T) {
		_, _, info := newFixture(t)
		node := noderec.DirectoryNode{HostUUID: peer, ClusterUUID: peer}
		info.PeerMetadata.App = &first
		applyAuthenticatedInfo(&node, info, "127.0.0.1")
		assertNode(t, node, &first)
		withdrawPeer(&node)
		if node.ServicePeer() || node.IdentityVerification != "unverified" {
			t.Fatalf("withdrawn node is still verified: %+v", node)
		}
		assertScannerApp(t, node, nil)
	})
}

func assertScannerApp(t *testing.T, node noderec.DirectoryNode, want *noderec.AppInfo) {
	t.Helper()
	data, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		App *noderec.AppInfo `json:"app"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(wire.App, want) {
		t.Fatalf("directory app = %+v, want %+v", wire.App, want)
	}
}
