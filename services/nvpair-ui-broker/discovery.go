// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"reflect"
	"slices"
	"sort"
	"sync"
	"time"

	"nvpair-shared/applog"
	"nvpair-shared/enginenative"
	"nvpair-shared/netpick"
	"nvpair-shared/noderec"

	"nvpair-ui-broker/relay"
)

// pushRegisterTimeout bounds a relayed registration call to the daemon.
const pushRegisterTimeout = 5 * time.Second

// GPUInfo, CPUInfo, MemoryInfo mirror the node-info enrichment shape emitted by
// nvpair-node-scanner; single-sourced in nvpair-shared/noderec so the broker, the
// daemon, and clients share one shape (the wire stays byte-identical).
type (
	GPUInfo    = noderec.GPUInfo
	CPUInfo    = noderec.CPUInfo
	MemoryInfo = noderec.MemoryInfo
)

type EnrichedNode struct {
	PeerRecordID         string `json:"peerRecordId,omitempty"`
	IdentityVerification string `json:"identityVerification,omitempty"`
	ClusterUUID          string `json:"-"`
	ManualEngine         bool   `json:"-"`
	ID                   string `json:"id"`
	// HostUUID is the node's stable per-host identity (the daemon's uuid= TXT).
	// It's the discovery-store key, so a PC rename — which changes the hostname
	// (ID) but not the UUID — updates the existing entry in place instead of
	// leaving a ghost under the old name. It stays off the wire; the
	// client-facing id/name remain the hostname. Empty for manual nodes, which
	// fall back to keying by their own ID.
	HostUUID  string      `json:"-"`
	Host      string      `json:"host"`
	Port      int         `json:"port"`
	Addresses []string    `json:"addresses"`
	TXT       []string    `json:"txt"`
	GPUs      []GPUInfo   `json:"gpus"`
	CPU       *CPUInfo    `json:"cpu,omitempty"`
	Memory    *MemoryInfo `json:"memory,omitempty"`
	// Trusted carries the cluster-pin annotation from the daemon
	// directory through to the client AvailableNode. Absent on the legacy
	// node/* feed (defaults false).
	Trusted bool `json:"trusted,omitempty"`
	// Clustered reports whether the node advertises a cluster-uuid (it belongs to
	// some cluster), independent of whether we are paired with it (Trusted). Lets
	// a client suppress an invite that would be rejected by an already-clustered
	// peer. Absent on the legacy node/* feed (defaults false).
	Clustered bool `json:"clustered,omitempty"`
	// Models is the node's model list, enriched by the daemon from the peer's
	// engine-manager /v1/models endpoint (models-http).
	Models []string `json:"models,omitempty"`
	// ModelsByEngine attributes Models to the engine serving each model, keyed by
	// engine-manager engine name (e.g. "ollama", "lmstudio"). Additive alongside
	// the flat Models union; carried through to AvailableNode for per-engine
	// consumers.
	ModelsByEngine map[string][]string `json:"modelsByEngine,omitempty"`
	// LoadedByEngine names the models currently resident in memory per engine
	// (normally a subset of ModelsByEngine), enriched by the daemon from the
	// peer's engine-manager /v1/models loadedByEngine field. Carried through to
	// AvailableNode so a remote node's cards can reflect loaded state.
	LoadedByEngine         map[string][]string                  `json:"loadedByEngine,omitempty"`
	DownloadedByEngine     map[string][]noderec.DownloadedModel `json:"downloadedByEngine,omitempty"`
	DownloadErrorsByEngine map[string]string                    `json:"downloadErrorsByEngine,omitempty"`
	// EngineNative is the engine's own report of itself: the counters, the
	// rates and the models it lists as active, as the engine published them.
	// Enriched by the daemon from the node's engine-manager
	// /v1/engine-stats. Carried through to AvailableNode so a consumer can
	// show the engine's own account of its work.
	//
	// It is the engine's own numbers, which include traffic PAIR did not
	// route, so a consumer must present it beside PAIR's own numbers and
	// never merged into them. Absent means the engine reported no view: it
	// publishes no admin API, or it could not be reached.
	EngineNative *enginenative.Stats `json:"engineNative,omitempty"`
	App          *noderec.AppInfo    `json:"app,omitempty"`
}

// directoryToEnriched projects the promoted daemon's DirectoryNode onto the
// broker's EnrichedNode so the client-facing store (which already merges manual
// nodes and serves discovery:get-nodes) can be fed by the new pipeline. ID is
// the mDNS instance name (hostname), matching the legacy node/* key so the two
// feeds dedup during the migration; Port is the node-info port.
//
// The node's whole ranked address list travels through, both as Addresses and as
// the ip= / ips= TXT the netpick projection reads, so its own order survives to
// every consumer. Reducing it to one address here would discard the ranking the
// node derived from evidence only it can observe, and leave a consumer whose
// chosen address happens to be a link it cannot reach with nothing else to try.
func directoryToEnriched(n noderec.DirectoryNode) EnrichedNode {
	addrs := n.CandidateIPs()
	txt := n.AddressTXT()
	if n.HostUUID != "" {
		txt = append(txt, "uuid="+n.HostUUID)
	}
	port := 0
	if ni, ok := n.Services[noderec.ServiceNodeInfo]; ok {
		port = ni.Port
	}
	return EnrichedNode{
		ID:                     n.Name,
		HostUUID:               n.HostUUID,
		Host:                   n.Name,
		Port:                   port,
		Addresses:              addrs,
		TXT:                    txt,
		GPUs:                   n.GPUs,
		CPU:                    n.CPU,
		Memory:                 n.Memory,
		Trusted:                n.Trusted,
		PeerRecordID:           n.PeerRecordID,
		IdentityVerification:   n.IdentityVerification,
		ClusterUUID:            n.ClusterUUID,
		Clustered:              n.Clustered(),
		App:                    n.App,
		Models:                 n.Models,
		ModelsByEngine:         n.ModelsByEngine,
		LoadedByEngine:         n.LoadedByEngine,
		DownloadedByEngine:     n.DownloadedByEngine,
		DownloadErrorsByEngine: n.DownloadErrorsByEngine,
		EngineNative:           n.EngineNative,
	}
}

// storeKey is the discovery-store key for a node: its stable host UUID. Every
// node carries one by the time it reaches the store — a real UUID for mDNS and
// manual nodes alike (manual nodes learn theirs from the peer's node-info),
// computed at each ingestion boundary — so keying is uniform and a hostname
// change never duplicates or splits an entry. No id fallback: an empty
// key is rejected by Upsert rather than silently keyed by name.
func (n EnrichedNode) storeKey() string {
	return (noderec.DirectoryNode{HostUUID: n.HostUUID, PeerRecordID: n.PeerRecordID, IdentityVerification: n.IdentityVerification}).RecordKey()
}

// nodeSource identifies which feed contributed a store record. The same node
// (one hostUuid) can be claimed by both the scanner (mDNS) and a manual entry
// once the manual node learns its real UUID, so the store tracks per-source
// ownership and only forgets a record when no source claims it — a manual
// remove (or a manual-nodes crash) must not evict a still-live scanner node.
type nodeSource int

const (
	sourceScanner nodeSource = iota
	sourceManual
)

// storedNode is the broker's in-memory record per discovered node, keyed by
// hostUuid. It keeps each contributing source's last full EnrichedNode payload
// (including GPU / CPU / memory the wire doesn't expose) so a record can be
// re-projected from the surviving source when the other is removed. lastSeen is
// bumped on every discovered/updated event, giving clients a freshness signal.
type storedNode struct {
	scanner *EnrichedNode
	manual  *EnrichedNode
	// manualRetiring marks a manual slot whose alias has moved off this key.
	manualRetiring bool
	lastSeen       time.Time
}

// projected returns the EnrichedNode a consumer sees. When both sources claim
// the node the scanner (mDNS) view wins — it's the authoritative discovery
// record and carries trusted/clusterUuid and per-engine models — falling back
// to the manual probe when only that source is present.
//
// When both sources are present, manual addresses (e.g. Tailscale or static IPs)
// are merged into the scanner node's address list as fallback candidates behind
// the scanner's own ranked candidates.
func (sn storedNode) projected() EnrichedNode {
	chosen := sn.chosen()
	if chosen == nil {
		return EnrichedNode{}
	}
	res := *chosen
	if sn.scanner == nil || sn.manual == nil || len(sn.manual.Addresses) == 0 {
		return res
	}
	seen := make(map[string]bool, len(res.Addresses)+len(sn.manual.Addresses))
	for _, a := range res.Addresses {
		seen[a] = true
	}
	merged := append([]string(nil), res.Addresses...)
	for _, a := range sn.manual.Addresses {
		if !seen[a] && a != "" {
			seen[a] = true
			merged = append(merged, a)
		}
	}
	res.Addresses = merged
	return res
}

func (sn storedNode) chosen() *EnrichedNode {
	if sn.scanner != nil {
		return sn.scanner
	}
	return sn.manual
}

// retiringChosen reports whether the row a consumer sees is a retiring slot.
func (sn storedNode) retiringChosen() bool { return sn.scanner == nil && sn.manualRetiring }

// claimed reports whether any source still owns this record.
func (sn storedNode) claimed() bool { return sn.scanner != nil || sn.manual != nil }

// setSource records (source == nil clears) one source's payload.
func (sn *storedNode) setSource(source nodeSource, n *EnrichedNode) {
	switch source {
	case sourceScanner:
		sn.scanner = n
	case sourceManual:
		sn.manual = n
		sn.manualRetiring = false
	}
}

// hasSource reports whether the given source currently claims this record.
func (sn storedNode) hasSource(source nodeSource) bool {
	switch source {
	case sourceScanner:
		return sn.scanner != nil
	case sourceManual:
		return sn.manual != nil
	}
	return false
}

// discoveryStore is the broker's live view of network-discovered nodes.
// It's the single source of truth that "discovery:get-nodes" reads from.
// All mutations come from the scanner-event reader goroutine; reads come
// from RPC handlers, so the lock is sized for a low-contention r/w mix.
//
// onChange, when non-nil, is invoked after every Upsert and Remove
// AFTER the write lock has been released. It's the broker's hook for
// emitting discovery:nodes-changed notifications. Holding the callback
// off the lock means a caller is free to snapshot inside it without
// deadlocking. The store does not guarantee that two rapid mutations
// produce two separate callback invocations in strict happens-before
// order with the lock — but since the only writer in practice is the
// single-threaded scanner-event reader, that ordering already holds at
// the call site.
type discoveryStore struct {
	mu       sync.RWMutex
	nodes    map[string]storedNode
	onChange func()
}

func newDiscoveryStore() *discoveryStore {
	return &discoveryStore{nodes: make(map[string]storedNode)}
}

// SetOnChange installs (or removes, with nil) the post-mutation hook.
// Setting it after a sequence of mutations is the broker's way of
// silencing the notification stream during startup: by attaching the
// hook only after "app:ready" has been flushed we avoid emitting a
// discovery:nodes-changed before app:ready.
func (s *discoveryStore) SetOnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

// Upsert records one source's view of a node (node/discovered or node/updated).
// The record is keyed by hostUuid and merges the source's payload with any
// other source already claiming that key. The client snapshot is always the
// latest full picture, not a diff stream.
func (s *discoveryStore) Upsert(n EnrichedNode, source nodeSource) {
	key := n.storeKey()
	if key == "" {
		slog.Warn("ignoring node payload with empty id")
		return
	}
	cp := n
	s.mu.Lock()
	sn := s.nodes[key]
	hadPrior := sn.claimed()
	prevProjected := sn.projected()
	wasRetiring := sn.retiringChosen()
	sn.setSource(source, &cp)
	sn.lastSeen = time.Now()
	s.nodes[key] = sn
	newProjected := sn.projected()
	changed := !hadPrior || wasRetiring && source == sourceManual ||
		!enrichedNodeEqual(prevProjected, newProjected)
	cb := s.onChange
	s.mu.Unlock()
	if cb != nil && changed {
		cb()
	}
}

// clearManualApp retires an alias's display data before the new key is
// published, and marks the slot so its missing App is not reported. Leave both
// claims and lastSeen intact; the preview upsert and
// subsequent release or reprojection own the change notifications.
func (s *discoveryStore) clearManualApp(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sn := s.nodes[key]
	if sn.manual == nil {
		return
	}
	manual := *sn.manual
	manual.App = nil
	sn.manual = &manual
	sn.manualRetiring = true
	s.nodes[key] = sn
}

// Remove drops one source's claim on a node and reports whether that removed the
// FINAL claim — i.e. the node is now truly gone from the directory. The record
// is deleted only when no source claims it anymore; while another source still
// owns it (e.g. the scanner sees a node a removed manual alias also pointed at)
// the record stays, re-projects from the survivor, and Remove returns false — so
// removing a manual node, or a manual-nodes crash, never evicts a live mDNS node
// AND never reports a still-present node as lost. Returns false when
// the key is empty or this source didn't own the record.
func (s *discoveryStore) Remove(key string, source nodeSource) bool {
	if key == "" {
		return false
	}
	s.mu.Lock()
	sn, existed := s.nodes[key]
	if !existed || !sn.hasSource(source) {
		s.mu.Unlock()
		slog.Debug("remove for a node this source doesn't own", "key", key)
		return false
	}
	prevProjected := sn.projected()
	sn.setSource(source, nil)
	gone := !sn.claimed()
	var changed bool
	if gone {
		delete(s.nodes, key)
		changed = true
	} else {
		sn.lastSeen = time.Now()
		s.nodes[key] = sn
		newProjected := sn.projected()
		changed = !enrichedNodeEqual(prevProjected, newProjected)
	}
	cb := s.onChange
	s.mu.Unlock()
	if cb != nil && changed {
		cb()
	}
	return gone
}

func enrichedNodeEqual(a, b EnrichedNode) bool {
	if a.ID != b.ID || a.HostUUID != b.HostUUID || a.Host != b.Host || a.Port != b.Port ||
		a.PeerRecordID != b.PeerRecordID || a.IdentityVerification != b.IdentityVerification || a.ManualEngine != b.ManualEngine || a.Trusted != b.Trusted || a.Clustered != b.Clustered {
		return false
	}
	if !slices.Equal(a.Addresses, b.Addresses) || !slices.Equal(a.TXT, b.TXT) || !slices.Equal(a.Models, b.Models) {
		return false
	}
	if !slices.EqualFunc(a.GPUs, b.GPUs, GPUInfo.Equal) {
		return false
	}
	if (a.CPU == nil) != (b.CPU == nil) || (a.CPU != nil && *a.CPU != *b.CPU) {
		return false
	}
	if (a.Memory == nil) != (b.Memory == nil) || (a.Memory != nil && *a.Memory != *b.Memory) {
		return false
	}
	if len(a.ModelsByEngine) != len(b.ModelsByEngine) {
		return false
	}
	for k, va := range a.ModelsByEngine {
		vb, ok := b.ModelsByEngine[k]
		if !ok || !slices.Equal(va, vb) {
			return false
		}
	}
	if !reflect.DeepEqual(a.DownloadedByEngine, b.DownloadedByEngine) || !reflect.DeepEqual(a.DownloadErrorsByEngine, b.DownloadErrorsByEngine) {
		return false
	}
	if len(a.LoadedByEngine) != len(b.LoadedByEngine) {
		return false
	}
	for k, va := range a.LoadedByEngine {
		vb, ok := b.LoadedByEngine[k]
		if !ok || !slices.Equal(va, vb) {
			return false
		}
	}
	// The engine's own view is compared as a reading: the same engine
	// numbers observed at the same moment. A fresher reading is not the
	// same as the one it replaces, because the stamp is what tells a
	// consumer how old the reading is.
	if !enginenative.SameView(a.EngineNative, b.EngineNative) {
		return false
	}
	return reflect.DeepEqual(a.App, b.App)
}

// Snapshot returns the narrow stored view, sorted by ID. Use desktopNodes
// instead when sending rows to a client, so App is rechecked against trust.
func (s *discoveryStore) Snapshot() []AvailableNode {
	return s.snapshotAvailable(nil)
}

func (s *discoveryStore) snapshotAvailable(currentAppSource func(*EnrichedNode) bool) []AvailableNode {
	s.mu.RLock()
	records := make([]storedNode, 0, len(s.nodes))
	for _, sn := range s.nodes {
		records = append(records, sn)
	}
	s.mu.RUnlock()

	out := make([]AvailableNode, 0, len(records))
	for _, sn := range records {
		node := sn.toAvailable()
		if currentAppSource != nil {
			if currentAppSource(sn.chosen()) {
				node.AppUnreported = node.App == nil && !sn.retiringChosen()
			} else {
				node.App = nil
			}
		}
		out = append(out, node)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// desktopNodes is the shared get/notify projection. A cached verified label is
// not proof that the chosen source is still authorized. Check after taking
// the store snapshot and never borrow App from the other source. Only a
// currently authorized remote source can report that its App record is missing.
func (b *Broker) desktopNodes() []AvailableNode {
	return b.store.snapshotAvailable(b.verifiedPeer)
}

// verifiedPeer reports whether a row is a paired node on a source that is
// still authorized, the only kind whose App record is believed.
func (b *Broker) verifiedPeer(n *EnrichedNode) bool {
	return n.HostUUID != "" && n.HostUUID != b.nodeID && n.IdentityVerification == "verified" &&
		!n.ManualEngine && b.decisionInventory(*n)
}

// toAvailable projects a storedNode onto the wire format. Name currently mirrors
// ID (the mDNS instance name is already human-readable for our use case); lastSeen
// is emitted as Unix seconds to match the external schema's "number of seconds"
// expectation.
//
// Addresses are carried through as a ranked list with the canonical one first,
// rather than collapsed to a single preferred IP. The node ranked them from
// evidence no observer has, and a client that must connect needs somewhere to go
// when the first address turns out to be a link only one other machine can reach.
func (sn storedNode) toAvailable() AvailableNode {
	n := sn.projected()
	candidates := netpick.Candidates(n.TXT, n.Addresses)
	var primary string
	if len(candidates) > 0 {
		primary = candidates[0]
	}
	// A lone address says nothing IPAddress does not; omitting it keeps the
	// payload honest about which nodes are actually multi-homed.
	if len(candidates) < 2 {
		candidates = nil
	}
	hostUUID := n.HostUUID
	if n.IdentityVerification == "manual" {
		hostUUID = n.storeKey()
	}
	return AvailableNode{
		PeerRecordID:           n.PeerRecordID,
		IdentityVerification:   n.IdentityVerification,
		ID:                     n.ID,
		Name:                   n.ID,
		HostUUID:               hostUUID,
		IPAddress:              primary,
		IPAddresses:            candidates,
		Port:                   n.Port,
		LastSeen:               sn.lastSeen.Unix(),
		Trusted:                n.Trusted,
		Clustered:              n.Clustered,
		App:                    n.App,
		Models:                 n.Models,
		ModelsByEngine:         n.ModelsByEngine,
		LoadedByEngine:         n.LoadedByEngine,
		DownloadedByEngine:     n.DownloadedByEngine,
		DownloadErrorsByEngine: n.DownloadErrorsByEngine,
		EngineNative:           n.EngineNative,
	}
}

// scannerProcess is the broker's handle on its child nvpair-node-scanner. It speaks
// bidirectional newline-delimited JSON-RPC over stdio on the shared jsonrpc.Peer
// (id-correlation + read pump), so the broker can Call the scanner and push
// notifications down to it — the foundation for relaying discovery:register /
// subscribe to the promoted daemon and reading its acks — while
// the scanner's node/* notifications are routed into the discovery store.
type scannerProcess struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	peer     *Peer
	store    *discoveryStore
	relayDir *relay.Directory
	// onNodeLost, when non-nil, is invoked the moment the daemon evicts a node's
	// FINAL directory claim (it's truly gone, not just dropped by one of two
	// sources) — the broker's hook for marking workloads pinned to a departed
	// node as failed. It's called with the node's stable HostUUID (the identity
	// workloads are keyed by) plus its display name (for the error
	// message). Kept distinct from the store's own onChange (which is id-less)
	// because the sweep needs to know *which* node departed.
	onNodeLost         func(uuid, name string)
	onNodeProven       func(uuid string)
	onTelemetry        func(noderec.NodeTelemetry)
	onTelemetryRemoved func(hostUUID string)
	authorize          func(noderec.DirectoryNode) bool
	accept             func() bool
	notifyMu           sync.Mutex
	// activity queues peer liveness reports for the scanner. It exists so the
	// proxy-reader goroutine that receives them never waits on the scanner's
	// pipe: reports arrive while inference is streaming, and a wedged scanner
	// must not be able to stall the reader that also carries workload events.
	activity chan nodeActivityReport
	done     chan struct{}
}

// nodeActivityReport is a queued liveness report. It carries the observation
// time rather than an age so the age on the wire is measured when the frame is
// actually written, and therefore includes however long the report sat here.
type nodeActivityReport struct {
	hostUUID   string
	observedAt time.Time
}

// activityQueueDepth bounds the queued liveness reports. Each proxy coalesces to
// one report per node every couple of seconds, so this holds several seconds of
// a large cluster's worth. Past it, reports are dropped rather than buffered:
// the signal is a hint that something was alive recently, so a fresher report is
// always a better use of the slot than a backlog of stale ones.
const activityQueueDepth = 64

// SetLogLevel forwards an already-validated log level as a log/set-level
// notification through the peer's codec.
func (s *scannerProcess) SetLogLevel(level string) error {
	return s.peer.Notify(applog.SetLevelMethod, applog.SetLevelParams{Level: level})
}

// Done implements supervisedHandle: the returned channel closes once the
// scanner process has exited (cmd.Wait returned).
func (s *scannerProcess) Done() <-chan struct{} { return s.done }

func (s *scannerProcess) PID() int { return s.cmd.Process.Pid }

func (s *scannerProcess) Health(ctx context.Context) error { return healthCall(ctx, s.peer) }

// startScanner spawns nvpair-node-scanner with the given binary path, forwards
// the broker's current log level via --log-level, hides the console
// window on Windows, and launches a goroutine to consume the scanner's
// stdout into the supplied store. Scanner stderr is plumbed to the
// broker's stderr unmodified so its [nvpair-node-scanner] applog prefix
// flows through to whoever is reading the broker's stderr.
func startScanner(
	binaryPath, logLevel string,
	store *discoveryStore,
	relayDir *relay.Directory,
	onNodeLost func(uuid, name string),
	onNodeProven func(uuid string),
	onTelemetry func(noderec.NodeTelemetry),
	onTelemetryRemoved func(hostUUID string),
	authorize func(noderec.DirectoryNode) bool,
	accept func() bool,
	extraArgs ...string,
) (*scannerProcess, error) {
	cmd := exec.Command(binaryPath, append([]string{"--log-level", logLevel}, extraArgs...)...)
	configureSubprocess(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stderr = stderrOut

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start %s: %w", binaryPath, err)
	}

	sp := &scannerProcess{
		cmd:                cmd,
		stdin:              stdin,
		peer:               NewPeer(NewCodec(readWriter{stdout, stdin})),
		store:              store,
		relayDir:           relayDir,
		onNodeLost:         onNodeLost,
		onNodeProven:       onNodeProven,
		onTelemetry:        onTelemetry,
		onTelemetryRemoved: onTelemetryRemoved,
		authorize:          authorize,
		accept:             accept,
		activity:           make(chan nodeActivityReport, activityQueueDepth),
		done:               make(chan struct{}),
	}

	go func() {
		defer stdin.Close() // read pump termination severs the owned control pipe
		sp.peer.Serve(nil, sp.handleNotify)
	}()
	go sp.drainNodeActivity()
	go func() {
		_ = cmd.Wait()
		sp.peer.Close()
		close(sp.done)
	}()

	return sp, nil
}

// Stop signals the scanner to exit (by closing its stdin, which the scanner
// observes as EOF) and waits for it to exit, escalating if it does not — see
// waitForStdinClose. Safe to call multiple times.
func (s *scannerProcess) Stop() {
	flushWorkerWrites("scanner", s.peer)
	waitForStdinClose("scanner", s.cmd, s.stdin, s.done)
}

// pushRegister relays a service registration down to the daemon (an id-bearing
// request the daemon acks); failures are logged, not fatal.
func (s *scannerProcess) pushRegister(p noderec.RegisterParams) {
	params, err := json.Marshal(p)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pushRegisterTimeout)
	defer cancel()
	if _, rpcErr, err := s.peer.Call(ctx, noderec.MethodRegister, params); err != nil {
		slog.Warn("relay register to daemon failed", "service", p.Service, "err", err)
	} else if rpcErr != nil {
		slog.Warn("daemon rejected register", "service", p.Service, "code", rpcErr.Code, "msg", rpcErr.Message)
	}
}

// reloadIdentity asks the daemon to re-resolve and re-advertise this node's
// identity. The broker calls it once cluster-manager is up so the scanner's
// advertised uuid= converges on the cluster principal (the scanner spawns first
// and mints its own node-id before cluster-manager writes identity.json).
func (s *scannerProcess) reloadIdentity() {
	ctx, cancel := context.WithTimeout(context.Background(), pushRegisterTimeout)
	defer cancel()
	if _, rpcErr, err := s.peer.Call(ctx, noderec.MethodReloadIdentity, nil); err != nil {
		slog.Warn("relay reload-identity to daemon failed", "err", err)
	} else if rpcErr != nil {
		slog.Warn("daemon rejected reload-identity", "code", rpcErr.Code, "msg", rpcErr.Message)
	}
}

// reloadTrust tells the daemon this node's cluster pin set changed, so it
// re-derives the trusted annotation on every node in its directory. The daemon
// otherwise only answers that question when a peer's mDNS record moves, and a
// peer that was already advertising when this node joined never moves again.
func (s *scannerProcess) reloadTrust() {
	ctx, cancel := context.WithTimeout(context.Background(), pushRegisterTimeout)
	defer cancel()
	if _, rpcErr, err := s.peer.Call(ctx, noderec.MethodReloadTrust, nil); err != nil {
		slog.Warn("relay reload-trust to daemon failed", "err", err)
	} else if rpcErr != nil {
		slog.Warn("daemon rejected reload-trust", "code", rpcErr.Code, "msg", rpcErr.Message)
	}
}

// setSchedulingDemand tells the daemon whether its node-info polls should renew
// the scheduling lease on each target. A notification rather than a request: the
// daemon only records it, and the value is re-sent on every respawn.
func (s *scannerProcess) setSchedulingDemand(active bool) error {
	return s.peer.Notify(noderec.MethodSetSchedulingDemand, noderec.SchedulingDemandParams{Active: active})
}

// pushObservedAddresses relays the local addresses peers have reached this node
// on down to the daemon, which ranks a peer-proven address above one it inferred
// from local link state alone.
func (s *scannerProcess) pushObservedAddresses(addrs []string) {
	params, err := json.Marshal(noderec.ObservedAddressesParams{Addresses: addrs})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pushRegisterTimeout)
	defer cancel()
	if _, rpcErr, err := s.peer.Call(ctx, noderec.MethodSetObservedAddresses, params); err != nil {
		slog.Debug("relay observed addresses to daemon failed", "err", err)
	} else if rpcErr != nil {
		slog.Debug("daemon rejected observed addresses", "code", rpcErr.Code, "msg", rpcErr.Message)
	}
}

// reportNodeActivity queues a peer's liveness report for the scanner, which
// counts it as proof the peer is alive and skips the liveness probe that would
// otherwise evict it.
//
// This never blocks and never waits for a reply. Reports arrive once per node
// per couple of seconds for as long as inference is streaming, so anything that
// waited here would be paid on the goroutine reading the proxy's pipe — the same
// one carrying workload events. A dropped report costs nothing: it only means
// the scanner falls back to probing a node that is very likely to answer.
func (s *scannerProcess) reportNodeActivity(hostUUID string, observedAt time.Time) {
	select {
	case s.activity <- nodeActivityReport{hostUUID: hostUUID, observedAt: observedAt}:
	default:
		slog.Debug("dropped a node activity report; the scanner relay is backed up", "host_uuid", hostUUID)
	}
}

// drainNodeActivity forwards queued liveness reports to the daemon until the
// scanner exits.
//
// They go as notifications, not requests. The daemon has nothing to say back —
// it records the report and returns — so an id-bearing call would buy a pending
// entry and a blocked goroutine per report in exchange for an ack nobody reads.
func (s *scannerProcess) drainNodeActivity() {
	for {
		select {
		case <-s.done:
			return
		case report := <-s.activity:
			// Aged at send time, not enqueue time, so any wait in the queue is
			// included: the daemon measures freshness against this number.
			if err := s.peer.Notify(noderec.MethodNodeActivity, noderec.NodeActivityParams{
				HostUUID: report.hostUUID,
				MSSince:  time.Since(report.observedAt).Milliseconds(),
			}); err != nil {
				slog.Debug("relay node activity to daemon failed", "host_uuid", report.hostUUID, "err", err)
			}
		}
	}
}

// pushUnregister relays a service removal down to the daemon.
func (s *scannerProcess) pushUnregister(svc noderec.ServiceKey) {
	params, err := json.Marshal(noderec.UnregisterParams{Service: svc})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pushRegisterTimeout)
	defer cancel()
	if _, _, err := s.peer.Call(ctx, noderec.MethodUnregister, params); err != nil {
		slog.Warn("relay unregister to daemon failed", "service", svc, "err", err)
	}
}

// decodeScannerNode keeps an ill-typed display field from invalidating the
// worker's core inventory. Authorization and value validation follow decoding.
func decodeScannerNode(params json.RawMessage) (noderec.DirectoryNode, error) {
	var wire struct {
		Node struct {
			noderec.DirectoryNode
			App json.RawMessage `json:"app"`
		} `json:"node"`
	}
	if err := json.Unmarshal(params, &wire); err != nil {
		return noderec.DirectoryNode{}, err
	}
	node := wire.Node.DirectoryNode
	if len(wire.Node.App) > 0 {
		var app noderec.AppInfo
		if json.Unmarshal(wire.Node.App, &app) == nil {
			node.App = &app
		}
	}
	return node, nil
}

// handleNotify routes the scanner's notifications, running on the peer's
// read-pump goroutine. Post-cutover the scanner speaks only the promoted
// daemon's discovery:node-* stream (the legacy node/* stream is gone); those
// events fold into both the client-facing store and the relay directory. ready
// is logged. Responses to broker-issued Calls are demuxed by the peer itself and
// never reach here; any other notification is ignored.
func (s *scannerProcess) handleNotify(method string, params json.RawMessage) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	if s.accept != nil && !s.accept() {
		return
	}
	switch method {
	case noderec.NotifyNodeDiscovered, noderec.NotifyNodeUpdated, noderec.NotifyNodeRemoved:
		node, err := decodeScannerNode(params)
		if err != nil {
			slog.Warn("daemon emitted invalid node event", "method", method, "err", err)
			return
		}
		authorized := s.authorize != nil && s.authorize(node)
		if s.authorize != nil && !authorized {
			if s.store != nil {
				s.store.mu.RLock()
				prior := s.store.nodes[node.RecordKey()].scanner
				s.store.mu.RUnlock()
				if prior != nil && s.authorize(noderec.DirectoryNode{HostUUID: prior.HostUUID, ClusterUUID: prior.ClusterUUID, Trusted: prior.Trusted, PeerRecordID: prior.PeerRecordID, IdentityVerification: prior.IdentityVerification}) {
					return
				}
			}
			node.Trusted = false
			if method != noderec.NotifyNodeRemoved {
				node.PeerRecordID = noderec.PreviewRecordID(node.Name, node.HostUUID)
				node.IdentityVerification = "unverified"
			}
			node.Models, node.ModelsByEngine, node.LoadedByEngine = nil, nil, nil
			node.DownloadedByEngine = nil
			node.DownloadErrorsByEngine = nil
			node.EngineNative = nil
		}
		if !authorized || node.IdentityVerification != "verified" {
			node.App = nil
		} else {
			node.App = noderec.ValidAppInfo(node.App)
		}
		enriched := directoryToEnriched(node)
		if s.store != nil && method != noderec.NotifyNodeRemoved && node.ServicePeer() {
			s.store.mu.RLock()
			prior := s.store.nodes[node.HostUUID].scanner
			s.store.mu.RUnlock()
			if prior != nil && prior.PeerRecordID != node.PeerRecordID && s.onTelemetryRemoved != nil {
				s.onTelemetryRemoved(node.HostUUID)
			}
		}
		// Fold into the relay directory (internal subscribers: proxies, mesh
		// services) and the client-facing store (discovery:get-nodes /
		// nodes-changed, merging manual nodes), carrying the trusted annotation.
		if s.relayDir != nil {
			s.relayDir.ApplySource(relay.SourceScanner, method, node)
		}
		if method == noderec.NotifyNodeRemoved && node.IdentityVerification != "unverified" && node.IdentityVerification != "manual" && s.onTelemetryRemoved != nil {
			s.onTelemetryRemoved(node.HostUUID)
		}
		if s.store != nil {
			if method == noderec.NotifyNodeRemoved {
				// Drop the scanner's claim by the same UUID key Upsert used. Only
				// when that was the FINAL claim (no co-located manual alias
				// survives) is the node really gone — its proxy will never emit a
				// terminal for the workloads it was running, so hand THAT
				// departure to the broker to mark them failed and clear the stale
				// "in progress" lines. A node still held by a manual claim is
				// present, so we must not fail its jobs. Identify the departed
				// node by HostUUID, the value workloads are stamped/keyed with,
				// not the display hostname.
				gone := s.store.Remove(enriched.storeKey(), sourceScanner)
				if (gone || (node.ServicePeer() && s.authorize != nil)) && s.onNodeLost != nil {
					s.onNodeLost(node.HostUUID, node.Name)
				}
			} else {
				s.store.Upsert(enriched, sourceScanner)
				if s.onNodeProven != nil && s.authorize != nil && node.ServicePeer() {
					s.onNodeProven(node.HostUUID)
				}
			}
		}
	case noderec.NotifyNodeTelemetry:
		var telemetry noderec.NodeTelemetry
		if err := json.Unmarshal(params, &telemetry); err != nil {
			slog.Warn("daemon emitted invalid node telemetry", "err", err)
			return
		}
		if telemetry.HostUUID == "" {
			slog.Warn("daemon emitted node telemetry without hostUuid")
			return
		}
		if s.onTelemetry != nil {
			s.onTelemetry(telemetry)
		}
	case "ready":
		slog.Info("scanner reported ready", "params", string(params))
	}
}

// writeSetLevelFrame and writeClusterIdentityFrame used to live here as inline
// frame literals with no epoch/seq. Both pushes are notifications on the stdio
// envelope, so they now go through the per-child jsonrpc Codec each handle owns
// — see nodeInfoProcess.SetLogLevel / SetClusterIdentity and
// workloadManagerProcess.SetLogLevel. The scanner was already on Codec.Notify
// via its Peer.
