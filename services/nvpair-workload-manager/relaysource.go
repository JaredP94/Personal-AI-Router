// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"nvpair-shared/clustertrust"
	"nvpair-shared/noderec"
)

// relayPeers projects one full broker snapshot into broadcast targets. Filter
// self by stable host UUID, not hostname: peers may have the same name.
func relayPeers(nodes []noderec.DirectoryNode, selfUUID string) []PeerNode {
	peers := make([]PeerNode, 0, len(nodes))
	for _, node := range nodes {
		if node.HostUUID == selfUUID {
			continue
		}
		if peer, ok := directoryToPeerNode(node); ok {
			peers = append(peers, peer)
		}
	}
	return peers
}

// directoryToPeerNode projects a relay DirectoryNode onto a PeerNode for the wl
// service, returning false when the node doesn't advertise wl or has no dialable
// address. ID is the stable hostUuid — peerSet.Replace keys the broadcast set by
// PeerNode.ID, so two peers sharing a hostname must key on distinct UUIDs or
// they'd collapse into one and one would silently miss every broadcast.
// Host stays the hostname (display / dial fallback); the peer is
// dialed by its ip=/Addresses, not its ID. cluster-uuid= is reconstructed into
// TXT so the broadcaster's mTLS pin lookup is unchanged.
func directoryToPeerNode(n noderec.DirectoryNode) (PeerNode, bool) {
	svc, ok := n.Services[noderec.ServiceWorkload]
	addresses := n.CandidateIPs()
	if !ok || len(addresses) == 0 {
		return PeerNode{}, false
	}
	txt := n.AddressTXT()
	if n.ClusterUUID != "" {
		txt = append(txt, clustertrust.ClusterUUIDTXTKey+"="+n.ClusterUUID)
	}
	return PeerNode{
		ID:        n.HostUUID,
		Host:      n.Name,
		Addresses: addresses,
		Port:      svc.Port,
		TXT:       txt,
	}, true
}
