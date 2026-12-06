// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// peersync.go is the outbound half of cross-node error sync: it turns the
// DiscoveryEvents reconciled from the broker's relay snapshots into a live peer
// set and pushes this node's local-origin snapshot to those peers over cluster
// mTLS.
//
// Push (not pull) is the chosen model: a node sends its full
// local-origin list to every peer whenever that list changes, when a
// new peer appears, and on a heartbeat until that peer acknowledges an
// empty snapshot. Nonempty snapshots always get a heartbeat. The receiver treats
// each push as authoritative for the sender's nodeId (see
// Manager.ReconcilePeer), so the full-snapshot payload makes report,
// clear, and initial-sync collapse into one idempotent, self-healing
// operation — a dropped POST is repaired by the next trigger.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"nvpair-shared/clustertrust"
	"nvpair-shared/errors"
	"nvpair-shared/netpick"
	"nvpair-shared/reach"
)

const (
	// heartbeatInterval is the retry and nonempty snapshot cadence.
	heartbeatInterval = 30 * time.Second
	pushTimeout       = 3 * time.Second
	// maxDrainBytes bounds how much of a peer's response body we read purely to
	// make its connection reusable. The ingest endpoint answers 204 or a short
	// error string, so every legitimate body drains in full.
	maxDrainBytes = 8 << 10
)

// peerTarget is a discovered peer's push destination: every host:port it
// published, in its own ranked order, plus its cluster principal (uuid), which
// selects the pinned mTLS client. Only peers this node holds a pin for are ever
// stored, so an entry here is by construction a confirmed cluster member.
//
// Every address rather than the best one, because a multi-homed peer's canonical
// address can be a direct-connect link only its cabled neighbour can reach; the
// address actually used is confirmed at push time (see reach).
type peerTarget struct {
	candidates []string // "host:port", the peer's own order
	uuid       string   // peer cluster uuid
	// The pooled client that received a 2xx for our last empty push. A new
	// pin or local leaf gets a new client and therefore requires a fresh sync.
	emptyAck *http.Client
}

type PeerSync struct {
	mgr         *Manager
	localNodeID string

	// mesh is this node's live cluster state. Peer-sync is cluster mTLS only: a
	// per-peer pinned client, or no push at all.
	mesh *clustertrust.Mesh

	// clients holds one long-lived client per pinned peer. Building one per push
	// would pay a full mTLS handshake every heartbeat and leak the socket
	// afterwards, so a long-running node accumulates dead connections to every
	// peer it has ever synced with.
	clients *clustertrust.PeerClientPool

	// addrs remembers which of a peer's published addresses answered, so a
	// heartbeat that repeats every 30 seconds does not re-confirm an address that
	// is already working, and a peer whose canonical address is unreachable from
	// here stops costing a push timeout per round.
	addrs *reach.Chooser

	// Run owns the map and joins each push round before processing another
	// event. Within a round, each pusher updates only its own target.
	peers map[string]*peerTarget // nodeId -> push destination

	// trigger coalesces local-change notifications: the Manager's
	// onLocalChange callback does a non-blocking send, and the Run loop
	// drains it into a single pushAll. A buffered-size-1 channel means
	// a burst of reports collapses to one push.
	trigger chan struct{}
}

func NewPeerSync(mgr *Manager, mesh *clustertrust.Mesh) *PeerSync {
	return &PeerSync{
		mgr:         mgr,
		localNodeID: mgr.LocalNodeID(),
		mesh:        mesh,
		clients:     clustertrust.NewPeerClientPool(mesh, pushTimeout),
		addrs:       reach.NewChooser(),
		peers:       make(map[string]*peerTarget),
		trigger:     make(chan struct{}, 1),
	}
}

// TriggerPush is the Manager.onLocalChange hook. Non-blocking: if a
// push is already pending, this is a no-op (the pending push will carry
// the latest snapshot anyway).
func (ps *PeerSync) TriggerPush() {
	select {
	case ps.trigger <- struct{}{}:
	default:
	}
}

// Run consumes discovery events and drives pushes until ctx is
// cancelled (at which point discovery closes the events channel).
func (ps *PeerSync) Run(ctx context.Context, events <-chan DiscoveryEvent) {
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	defer ps.clients.CloseIdle()

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			ps.handleEvent(ctx, ev)
		case <-ps.trigger:
			ps.pushAll(ctx, false)
		case <-heartbeat.C:
			ps.pushAll(ctx, true)
		}
	}
}

// handleEvent maps a discovery event onto the peer set. Our own
// advertisement shows up in discovery too, so self (nodeId ==
// localNodeID) is ignored entirely.
func (ps *PeerSync) handleEvent(ctx context.Context, ev DiscoveryEvent) {
	if ev.Node.ID == ps.localNodeID {
		return
	}

	switch ev.Type {
	case "discovered", "updated":
		uuid := clustertrust.ClusterUUIDFromTXT(ev.Node.TXT)
		// Cluster gate: only sync with a peer this node holds a pin for (a paired
		// cluster member). An unpinned or unknown peer is dropped — we could
		// neither verify it nor build a client for it. Refresh first so a cluster
		// joined, or a peer paired, after startup is recognized without a restart.
		//
		// Unconditional, like the ingress gate: HasPin is false for every peer
		// while this node belongs to no cluster, so an unclustered node keeps an
		// empty peer set and pushes nothing rather than falling back to plaintext.
		ps.mesh.Refresh()
		if !ps.mesh.HasPin(uuid) {
			delete(ps.peers, ev.Node.ID)
			slog.Debug("errors peer is not a pinned cluster member; not syncing",
				"nodeId", ev.Node.ID, "uuid", uuid)
			return
		}
		candidates := peerHostPorts(ev.Node)
		if len(candidates) == 0 {
			slog.Warn("peer has no reachable address", "nodeId", ev.Node.ID)
			return
		}
		target := &peerTarget{candidates: candidates, uuid: uuid}
		ps.peers[ev.Node.ID] = target
		slog.Info("errors peer discovered", "nodeId", ev.Node.ID, "addresses", candidates, "event", ev.Type)
		// Cold-start sync: immediately hand the new peer our current
		// state so it doesn't have to wait for our next local change.
		ps.pushSnapshot(ctx, map[string]*peerTarget{ev.Node.ID: target}, false)

	case "removed":
		delete(ps.peers, ev.Node.ID)
		slog.Info("errors peer removed", "nodeId", ev.Node.ID)
		// The departed node's errors are no longer current; drop them
		// from the merged view so a node that goes offline stops
		// haunting everyone's list.
		ps.mgr.EvictNode(ev.Node.ID)
	}
}

// pushAll fans out the current snapshot to every known peer. Each push
// runs in its own goroutine so one slow peer can't stall the others.
func (ps *PeerSync) pushAll(ctx context.Context, periodic bool) {
	// Re-derive membership and pins so a cluster joined or left, and a
	// newly-paired (or unpinned) peer, are reflected before we fan out this round,
	// then retire pooled clients those fresh pins no longer cover.
	ps.mesh.Refresh()
	ps.clients.DropUnpinned()
	ps.pushSnapshot(ctx, ps.peers, periodic)
}

func (ps *PeerSync) pushSnapshot(ctx context.Context, targets map[string]*peerTarget, periodic bool) {
	if len(targets) == 0 {
		return
	}

	snapshot := ps.mgr.LocalSnapshot()
	empty := len(snapshot) == 0
	body, err := json.Marshal(errors.SyncEnvelope{NodeID: ps.localNodeID, Errors: snapshot})
	if err != nil {
		slog.Warn("push: marshal snapshot failed", "err", err)
		return
	}

	var wg sync.WaitGroup
	for id, t := range targets {
		client, ok := ps.clients.Client(t.uuid)
		if !ok {
			t.emptyAck = nil
			slog.Debug("push: peer not pinned; skipping", "nodeId", id, "uuid", t.uuid)
			continue
		}
		if periodic && empty && t.emptyAck == client {
			continue
		}
		// Even a failed POST may have changed the receiver's state. Only a
		// new successful clear can re-establish this acknowledgment.
		t.emptyAck = nil
		wg.Go(func() {
			if ps.post(ctx, id, t, client, body) && empty {
				t.emptyAck = client
			}
		})
	}
	wg.Wait()
}

// post reports whether the peer acknowledged this authoritative snapshot.
func (ps *PeerSync) post(ctx context.Context, nodeID string, target *peerTarget, client *http.Client, body []byte) bool {
	// Error sync is periodic background work, so confirm the address before
	// spending this round's push on it.
	hostport := ps.addrs.ChooseWithin(ctx, nodeID, target.candidates)
	if hostport == "" {
		slog.Warn("push: peer has no reachable address", "nodeId", nodeID)
		return false
	}
	url := "https://" + hostport + "/v1/errors"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		slog.Warn("push: build request failed", "nodeId", nodeID, "url", url, "err", err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		// The transport failed against this address, which is what retires it: the
		// next push confirms the peer's list again and can move to an address that
		// works. A response — including a non-2xx — means the address is fine and
		// the peer is answering, so it is left alone.
		ps.addrs.Forget(nodeID)
		slog.Warn("push failed", "nodeId", nodeID, "url", url, "err", err)
		return false
	}
	// Drain before closing: an unread body cannot return its connection to the
	// idle pool, so the next push would re-handshake. Bounded — this endpoint
	// answers 204 or a short error string, so a peer streaming more than that
	// forfeits its connection rather than our bandwidth.
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.Warn("push non-2xx", "nodeId", nodeID, "url", url, "status", resp.StatusCode)
		return false
	}
	slog.Debug("push ok", "nodeId", nodeID, "url", url, "status", resp.StatusCode)
	return true
}

// peerHostPorts builds every "host:port" worth pushing to for a discovered node,
// in the peer's own ranked order — its ip=/ips= list first, then anything else
// discovery resolved for it, then its hostname when it published no address at
// all. Empty when the node has nowhere to be reached.
//
// Every address, because which of them this host can reach is not something the
// peer can know: it ranks from its own vantage point, and a link only its cabled
// neighbour can use looks as good from there as the LAN. Collapsing the list here
// is what left error sync retrying one unreachable address every heartbeat.
func peerHostPorts(node RawNode) []string {
	if node.Port == 0 {
		return nil
	}
	hosts := netpick.Candidates(node.TXT, node.Addresses)
	if len(hosts) == 0 && node.Host != "" {
		hosts = []string{node.Host}
	}
	out := make([]string, 0, len(hosts))
	for _, host := range hosts {
		out = append(out, net.JoinHostPort(host, strconv.Itoa(node.Port)))
	}
	return out
}
