// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	"nvpair-shared/dirwatch"
	"nvpair-shared/enginenative"
	"nvpair-shared/errors"
	"nvpair-shared/jsonrpc"
	"nvpair-shared/nodeid"
	"nvpair-shared/noderec"
	"nvpair-shared/pollcadence"
	"nvpair-shared/workerhealth"
)

// Version is stamped at build time via -ldflags "-X main.Version=...".
// See versions.json at the repo root for the source of truth.
var Version = "dev"

const (
	probeInterval         = 10 * time.Second
	probeTimeout          = 3 * time.Second
	telemetryProbeTimeout = 1500 * time.Millisecond

	// engineNativeRefreshInterval is the cadence of the engine's own view of
	// a manual node. The engine's counters move slowly, and every reading is
	// a fresh observation, so reading the view on every probe would
	// re-announce the node on every probe. The cadence is the one the
	// node-scanner uses for a discovered node's view, so both sources of a
	// node record carry a view at the same rate.
	engineNativeRefreshInterval = 60 * time.Second

	// engineNativeResponseLimit caps how much of the engine-native answer is
	// read. The answer is the engine's own counters, so it is small; the cap
	// is a bound on what a remote can make this process read, not a
	// statement about the expected size.
	engineNativeResponseLimit = 1 << 20

	// nodeInfoResponseLimit, modelsResponseLimit and probeErrorResponseLimit
	// cap what a manual node's answers can make this process parse. A value
	// that extends past its cap follows the probe's existing failure path.
	nodeInfoResponseLimit   = 1 << 20
	modelsResponseLimit     = 16 << 20
	probeErrorResponseLimit = 64 << 10

	// probeFailThreshold is the number of CONSECUTIVE probes (at
	// probeInterval = 10s, so 30 s of unreachability) where neither
	// Ollama nor node-info answered before we surface the node as
	// "probe failed" through the errors pipeline. This surfaces an error;
	// it does not evict, so it is deliberately shorter than the ~60 s
	// shared/discovery waits before dropping an mDNS node.
	//
	// One-shot emit: the report fires only on the transition INTO
	// the failed state, so re-emitting on every probe-while-failed
	// would defeat ack-until-reemit. A subsequent successful probe
	// resets the counter; the next failure cycle is its own event.
	probeFailThreshold = 3

	telemetryRefreshInterval = 2 * time.Second
	telemetryRefreshJitter   = 250 * time.Millisecond
)

type NodeTelemetryNotification struct {
	PeerRecordID      string `json:"peerRecordId,omitempty"`
	ID                string `json:"id"`
	HostUUID          string `json:"hostUuid,omitempty"`
	GPUUtilizationPct uint32 `json:"gpuUtilizationPct"`
	TelemetryValid    bool   `json:"telemetryValid"`
	MSSince           int64  `json:"msSince"`
	SampleSeq         uint64 `json:"sampleSeq,omitempty"`
}

func telemetryIntervalForNode(nodeKey string) time.Duration {
	if nodeKey == "" {
		return telemetryRefreshInterval
	}
	hash := uint32(2166136261)
	for i := 0; i < len(nodeKey); i++ {
		hash ^= uint32(nodeKey[i])
		hash *= 16777619
	}
	windowMillis := int64(2*telemetryRefreshJitter/time.Millisecond) + 1
	offsetMillis := int64(hash%uint32(windowMillis)) - windowMillis/2
	return telemetryRefreshInterval + time.Duration(offsetMillis)*time.Millisecond
}

type MemoryKind = noderec.MemoryKind

type GPUInfo struct {
	Name               string     `json:"name"`
	MemoryKind         MemoryKind `json:"memory_kind"`
	VRAMBytes          *uint64    `json:"vram_bytes,omitempty"`
	VRAMUsedBytes      *uint64    `json:"vram_used_bytes,omitempty"`
	SharedBytes        *uint64    `json:"shared_bytes,omitempty"`
	SharedUsedBytes    *uint64    `json:"shared_used_bytes,omitempty"`
	UtilizationPercent *uint32    `json:"utilization_percent,omitempty"`
}

// UnmarshalJSON uses the directory contract's mixed-version normalization.
func (g *GPUInfo) UnmarshalJSON(data []byte) error {
	var decoded noderec.GPUInfo
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*g = GPUInfo(decoded)
	return nil
}

// CPUInfo and MemoryInfo mirror the top-level objects nvpair-node-info
// now emits. Pointer-optional so manually-added nodes that aren't
// actually running nvpair-node-info (Ollama-only routing targets) don't
// falsely surface as having an unknown CPU + zero memory — the whole
// object stays absent until we see one in a real response.
type CPUInfo struct {
	Name               string `json:"name,omitempty"`
	Cores              uint32 `json:"cores,omitempty"`
	UtilizationPercent uint32 `json:"utilization_percent,omitempty"`
}

type MemoryInfo struct {
	TotalBytes uint64 `json:"total_bytes,omitempty"`
	UsedBytes  uint64 `json:"used_bytes,omitempty"`
}

type NodeInfoResponse struct {
	PeerMetadata   *noderec.PeerMetadataParams `json:"peerMetadata,omitempty"`
	PeerRecordID   string                      `json:"-"`
	GPUs           []GPUInfo                   `json:"GPUs"`
	CPU            *CPUInfo                    `json:"cpu,omitempty"`
	Memory         *MemoryInfo                 `json:"memory,omitempty"`
	TelemetryValid bool                        `json:"telemetryValid"`
	MSSince        int64                       `json:"msSince"`
	SampleSeq      uint64                      `json:"sampleSeq,omitempty"`
	// HostUUID is the remote node's stable per-host identity, reported by
	// node-info. We surface it so a manual node is tracked by the same permanent
	// identity as the rest of the fleet — including deduping with the same
	// machine if it's also discovered over mDNS. Empty when the remote
	// predates this field or isn't a NVPAIR node-info server.
	HostUUID string `json:"hostUuid,omitempty"`
	// ClusterUUID is the cluster principal this node currently holds.
	ClusterUUID *string `json:"clusterUuid,omitempty"`
}

// ManualEntry stores user intent, not endpoint-derived classification. Missing
// historical kind conservatively means pair. TLSPort overrides the pinned mTLS
// node-info port (default 14318); MTLS is retained as operator display metadata.
type ManualEntry struct {
	Kind    string `json:"kind"`
	Address string `json:"address"`
	Name    string `json:"name"`
	TLSPort int    `json:"tls_port,omitempty"`
	MTLS    bool   `json:"mtls,omitempty"`
}

// ManualNodeStatus mirrors a manual entry plus the latest probe
// outcome. TLSEnabled is the entry-level configuration echoed to
// the UI so the node card can render a lock icon without having to
// cross-reference the entries list. NodeInfoPort reflects whichever
// port we actually reached (TLS port if TLS is configured, plain
// 14318 otherwise) so existing UI that displays the port stays
// correct.
type ManualNodeStatus struct {
	Kind                 string                      `json:"kind"`
	FromCluster          bool                        `json:"from_cluster,omitempty"`
	IdentityVerification string                      `json:"identityVerification,omitempty"`
	PeerRecordID         string                      `json:"peerRecordId,omitempty"`
	PeerMetadata         *noderec.PeerMetadataParams `json:"peerMetadata,omitempty"`
	ID                   string                      `json:"id"`
	Name                 string                      `json:"name,omitempty"`
	Address              string                      `json:"address"`
	OllamaUp             bool                        `json:"ollama_up"`
	OllamaPort           int                         `json:"ollama_port"`
	OllamaModels         []string                    `json:"ollama_models,omitempty"`
	// LM Studio is probed on its default OpenAI-API port the same way Ollama
	// is on 11434, so a manually-added node running LM Studio can be bridged
	// into lmstudio-proxy by a supervising broker.
	LMStudioUp     bool        `json:"lmstudio_up"`
	LMStudioPort   int         `json:"lmstudio_port"`
	LMStudioModels []string    `json:"lmstudio_models,omitempty"`
	OMLXUp         bool        `json:"omlx_up,omitempty"`
	LlamaCPPUp     bool        `json:"llamacpp_up,omitempty"`
	OMLXPort       int         `json:"omlx_port,omitempty"`
	LlamaCPPPort   int         `json:"llamacpp_port,omitempty"`
	OMLXModels     []string    `json:"omlx_models,omitempty"`
	LlamaCPPModels []string    `json:"llamacpp_models,omitempty"`
	NodeInfoUp     bool        `json:"node_info_up"`
	NodeInfoPort   int         `json:"node_info_port"`
	TLSEnabled     bool        `json:"tls_enabled,omitempty"`
	MTLSRequired   bool        `json:"mtls_required,omitempty"`
	GPUs           []GPUInfo   `json:"gpus,omitempty"`
	CPU            *CPUInfo    `json:"cpu,omitempty"`
	Memory         *MemoryInfo `json:"memory,omitempty"`
	TelemetryValid bool        `json:"telemetryValid"`
	MSSince        int64       `json:"msSince"`
	SampleSeq      uint64      `json:"sampleSeq,omitempty"`
	// HostUUID is the remote's stable per-host identity from node-info, so a
	// manual node carries the same permanent identity the rest of the system
	// keys on. Empty when node-info didn't report one.
	HostUUID string `json:"hostUuid,omitempty"`
	// ClusterUUID is the remote node's cluster principal.
	ClusterUUID            string                               `json:"clusterUuid,omitempty"`
	Models                 []string                             `json:"models,omitempty"`
	ModelsByEngine         map[string][]string                  `json:"modelsByEngine,omitempty"`
	LoadedByEngine         map[string][]string                  `json:"loadedByEngine,omitempty"`
	DownloadedByEngine     map[string][]noderec.DownloadedModel `json:"downloadedByEngine,omitempty"`
	DownloadErrorsByEngine map[string]string                    `json:"downloadErrorsByEngine,omitempty"`
	// EngineNative is the remote engine's own report of itself: the
	// counters, the rates and the active models the node's engine-manager
	// publishes at GET /v1/engine-stats. It is read over the same transport
	// as the model list above, because it is the same kind of data: a peer's
	// engine counters are cluster data, read over cluster mTLS pinned to the
	// principal the node advertises.
	//
	// Absent when the node publishes no view: an engine with no admin API,
	// an engine that could not be reached, or a node whose engine-manager
	// does not serve the surface. A node with no view is a normal state, not
	// a fault — and a node whose view could not be re-read keeps the view it
	// had (the last-good rule the node-scanner follows too).
	EngineNative *enginenative.Stats `json:"engineNative,omitempty"`
}

type ReadyParams struct {
	Version string `json:"version"`
}

type trackedNode struct {
	entry       ManualEntry
	status      ManualNodeStatus
	fromCluster bool

	// consecutiveFails counts back-to-back probes where neither
	// service answered (OllamaUp && NodeInfoUp both false). Reset
	// to 0 on any probe where at least one service responded.
	// Used to gate probe-failed errors:report emits at
	// probeFailThreshold so a single transient failure doesn't
	// generate UI noise.
	consecutiveFails int

	// lastEngineNativeAt is when this node's engine view was last read, so
	// the view is read on its own slower cadence (engineNativeRefreshInterval)
	// rather than on every probe.
	lastEngineNativeAt time.Time

	// engineNative is the last view of this node's engine that was read
	// successfully. It lives here, not only on the status, so a probe that
	// overlaps another one cannot drop a reading the other took: the last
	// good view is the node's, whatever the probes interleave.
	engineNative *enginenative.Stats

	cancelTelemetry context.CancelFunc
}

type clusterMemberEntry struct {
	ID        string `json:"id"`
	NodeUUID  string `json:"nodeUuid"`
	Name      string `json:"name"`
	IPAddress string `json:"ipAddress"`
	State     string `json:"state"`
}

type Manager struct {
	codec  *Codec
	ctx    context.Context
	cancel context.CancelFunc

	// client is the plain-HTTP probe client (Ollama on :11434 and
	// nvpair-node-info's HTTP listener). tlsClient is used only when
	// the entry sets TLSPort > 0; if the operator hasn't given us
	// any TLS material via flags, tlsClient still works because
	// the default *http.Client respects the system trust store
	// (which covers public CAs and any roots an enterprise has
	// installed). client_test.go reaches in and replaces the
	// transports on both for unit tests, so they're plain
	// *http.Client values rather than something more elaborate.
	client    *http.Client
	tlsClient *http.Client

	telemetryClient       *http.Client
	telemetryTLSClient    *http.Client
	telemetryPeerPool     *clustertrust.PeerClientPool
	telemetryAnyClient    *http.Client
	telemetryAnyTransport *http.Transport
	telemetryAnySelfDER   []byte

	// mesh is non-nil when this node is clustered (--cluster-dir): a TLS manual
	// node is probed over cluster mTLS (presenting our leaf, accepting any
	// currently-pinned server cert) since a clustered peer's node-info is
	// pin-gated and serves no plaintext listener.
	mesh              *clustertrust.Mesh
	inventoryPoolOnce sync.Once
	inventoryPool     *clustertrust.PeerClientPool

	// emPort is the port a remote node's engine-manager surface is probed on.
	// It is engineManagerPort in production; a test points it at an ephemeral
	// port so the probe can be exercised without binding the fixed one.
	emPort int

	clusterDir            string
	probeIntervalOverride time.Duration
	lastMembersMtime      time.Time
	lastMembersInfo       os.FileInfo

	now func() time.Time

	telemetryInterval func(nodeKey string) time.Duration

	// schedulingDemand is whether the broker has told us a scheduling consumer is
	// waiting on fresh telemetry. Every outbound node-info GET carries it as
	// X-NVPAIR-Poll: with demand the read renews the target's scheduling lease,
	// without it the read peeks as background and the target keeps its idle
	// cadence. False until the broker says otherwise, so a worker that has just
	// (re)spawned never pins a peer to a faster cadence on its own.
	schedulingDemand pollcadence.Demand

	mu    sync.RWMutex
	nodes map[string]*trackedNode
}

func (m *Manager) clockNow() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *Manager) getTelemetryIntervals(nodeKey string) (time.Duration, time.Duration) {
	if m.telemetryInterval != nil {
		d := m.telemetryInterval(nodeKey)
		return d, d
	}
	return telemetryIntervalForNode(nodeKey), pollcadence.IdleInterval
}

func (m *Manager) getTelemetryClient() *http.Client {
	if m.telemetryClient != nil {
		return m.telemetryClient
	}
	return m.client
}

func (m *Manager) getTelemetryTLSClient() *http.Client {
	if m.telemetryTLSClient != nil {
		return m.telemetryTLSClient
	}
	return m.tlsClient
}

func (m *Manager) getTelemetryTLSConfigAnyClient() *http.Client {
	if m.mesh == nil || !m.mesh.Clustered() {
		return nil
	}
	cfg, ok := m.mesh.ClientTLSConfigAny()
	if !ok || len(cfg.Certificates) == 0 || len(cfg.Certificates[0].Certificate) == 0 {
		return nil
	}
	selfDER := cfg.Certificates[0].Certificate[0]

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.telemetryAnyClient != nil && bytes.Equal(m.telemetryAnySelfDER, selfDER) {
		return m.telemetryAnyClient
	}
	if m.telemetryAnyTransport != nil {
		m.telemetryAnyTransport.CloseIdleConnections()
	}
	tr := telemetryTransport(cfg)
	m.telemetryAnyTransport = tr
	m.telemetryAnyClient = &http.Client{Timeout: telemetryProbeTimeout, Transport: tr}
	m.telemetryAnySelfDER = bytes.Clone(selfDER)
	return m.telemetryAnyClient
}

func (m *Manager) closeIdleTelemetry() {
	m.inventoryPoolOnce.Do(func() { m.inventoryPool = clustertrust.NewPeerClientPool(m.mesh, probeTimeout) })
	m.inventoryPool.CloseIdle()
	m.mu.Lock()
	if m.telemetryAnyTransport != nil {
		m.telemetryAnyTransport.CloseIdleConnections()
	}
	m.mu.Unlock()
	if m.telemetryPeerPool != nil {
		m.telemetryPeerPool.CloseIdle()
	}
	if m.telemetryClient != nil {
		m.telemetryClient.CloseIdleConnections()
	}
	if m.telemetryTLSClient != nil {
		m.telemetryTLSClient.CloseIdleConnections()
	}
}

func NewManager(codec *Codec, tlsOpts tlsClientOptions, mesh *clustertrust.Mesh, clusterDir ...string) (*Manager, error) {
	tlsClient, err := buildTLSClient(tlsOpts, probeTimeout)
	if err != nil {
		return nil, fmt.Errorf("build TLS client: %w", err)
	}
	if tlsClient == nil {
		tlsClient = &http.Client{Timeout: probeTimeout, Transport: noKeepAliveTransport()}
	}
	telemTLSClient, err := buildTelemetryTLSClient(tlsOpts, telemetryProbeTimeout)
	if err != nil {
		return nil, fmt.Errorf("build telemetry TLS client: %w", err)
	}
	if telemTLSClient == nil {
		telemTLSClient = &http.Client{Timeout: telemetryProbeTimeout, Transport: telemetryTransport(&tls.Config{MinVersion: tls.VersionTLS12})}
	}
	var peerPool *clustertrust.PeerClientPool
	if mesh != nil {
		peerPool = clustertrust.NewPeerClientPool(mesh, telemetryProbeTimeout)
	}
	var cDir string
	if len(clusterDir) > 0 {
		cDir = clusterDir[0]
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		codec:  codec,
		ctx:    ctx,
		cancel: cancel,
		mesh:   mesh,
		emPort: engineManagerPort,
		now:    time.Now,
		client: &http.Client{
			Timeout:   probeTimeout,
			Transport: noKeepAliveTransport(),
		},
		tlsClient:          tlsClient,
		telemetryClient:    &http.Client{Timeout: telemetryProbeTimeout, Transport: telemetryTransport(nil)},
		telemetryTLSClient: telemTLSClient,
		telemetryPeerPool:  peerPool,
		clusterDir:         cDir,
		nodes:              make(map[string]*trackedNode),
	}, nil
}

// noKeepAliveTransport returns a probe transport with idle-connection reuse
// disabled. Probes run every probeInterval, so the cost of a fresh dial is
// negligible, and it guarantees each probe re-resolves the entry's address —
// otherwise a hostname entry could keep reusing a pooled connection to the
// peer's old IP after a sleep/wake or DHCP change instead of picking up the
// new one.
func noKeepAliveTransport() *http.Transport {
	return &http.Transport{DisableKeepAlives: true}
}

func telemetryTransport(tlsCfg *tls.Config) *http.Transport {
	return &http.Transport{
		TLSClientConfig:     tlsCfg,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     90 * time.Second,
	}
}

func (m *Manager) Run(ctx context.Context) error {
	go func() {
		select {
		case <-ctx.Done():
			m.cancel()
		case <-m.ctx.Done():
		}
	}()
	defer func() {
		m.cancel()
		m.closeIdleTelemetry()
	}()

	if err := m.codec.Notify("ready", ReadyParams{Version: Version}); err != nil {
		return fmt.Errorf("failed to send ready notification: %w", err)
	}

	m.syncClusterMembers()
	go m.probeLoop(m.ctx)

	return m.readLoop(m.ctx)
}

func (m *Manager) probeEvery() time.Duration {
	if m.probeIntervalOverride > 0 {
		return m.probeIntervalOverride
	}
	return probeInterval
}

func (m *Manager) probeLoop(ctx context.Context) {
	var clusterEvents <-chan struct{}
	if m.clusterDir != "" {
		clusterEvents, _ = dirwatch.Watch(ctx, m.clusterDir)
		// Catch any replacement between Run's initial snapshot and watch setup.
		m.syncClusterMembers()
	}
	m.probeLoopWithEvents(ctx, clusterEvents)
}

func (m *Manager) probeLoopWithEvents(ctx context.Context, clusterEvents <-chan struct{}) {
	ticker := time.NewTicker(m.probeEvery())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-clusterEvents:
			if !ok {
				clusterEvents = nil
				continue
			}
			m.syncClusterMembersWithForce(true)
		case <-ticker.C:
			m.syncClusterMembers()
			m.probeAll(ctx)
		}
	}
}

func (m *Manager) syncClusterMembers() {
	m.syncClusterMembersWithForce(false)
}

func (m *Manager) syncClusterMembersWithForce(force bool) {
	if m.clusterDir == "" {
		return
	}
	membersPath := filepath.Join(m.clusterDir, "members.json")
	if !force {
		fi, err := os.Stat(membersPath)
		if err != nil {
			return
		}
		m.mu.Lock()
		last := m.lastMembersInfo
		unchanged := last != nil && os.SameFile(last, fi) && fi.ModTime().Equal(last.ModTime()) && fi.Size() == last.Size()
		m.mu.Unlock()
		if unchanged {
			return
		}
	}

	// Take the stamp and the bytes from the same file, even across a rename.
	f, err := os.Open(membersPath)
	if err != nil {
		return
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return
	}
	data, err := io.ReadAll(f)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return
	}
	var members []clusterMemberEntry
	if err := json.Unmarshal(data, &members); err != nil {
		slog.Warn("syncClusterMembers: failed to unmarshal members.json", "err", err)
		return
	}

	var selfUUID string
	if data, err := os.ReadFile(filepath.Join(m.clusterDir, "identity.json")); err == nil {
		var idFile struct {
			NodeUUID string `json:"node_uuid"`
		}
		if err := json.Unmarshal(data, &idFile); err == nil && idFile.NodeUUID != "" {
			selfUUID = idFile.NodeUUID
		}
	}
	if selfUUID == "" && m.mesh != nil {
		selfUUID = m.mesh.NodeUUID()
	}
	if selfUUID == "" {
		selfUUID = nodeid.Resolve(filepath.Dir(m.clusterDir))
	}

	activeMembers := make(map[string]clusterMemberEntry)
	for _, member := range members {
		if member.State != "member" {
			continue
		}
		if member.NodeUUID != "" && member.NodeUUID == selfUUID {
			continue
		}
		ip := strings.TrimSpace(member.IPAddress)
		if ip == "" || ip == "127.0.0.1" || ip == "::1" || ip == "localhost" {
			continue
		}
		activeMembers[member.NodeUUID] = member
	}

	m.mu.Lock()
	m.lastMembersInfo = fi
	m.lastMembersMtime = fi.ModTime()
	var toProbe []*trackedNode
	var toRemove []string

	for id, tn := range m.nodes {
		if !tn.fromCluster {
			continue
		}
		found := false
		for _, member := range activeMembers {
			// A cluster seed follows the member's reached endpoint. A saved
			// entry is never rebuilt here, so its operator-selected address wins.
			if tn.entry.Address == member.IPAddress &&
				(tn.status.HostUUID == "" || tn.status.HostUUID == member.NodeUUID) {
				found = true
				break
			}
		}
		if !found {
			toRemove = append(toRemove, id)
		}
	}

	for _, id := range toRemove {
		if tn, ok := m.nodes[id]; ok && tn.cancelTelemetry != nil {
			tn.cancelTelemetry()
		}
		delete(m.nodes, id)
	}

	for _, member := range activeMembers {
		var existing *trackedNode
		for _, tn := range m.nodes {
			if tn.entry.Kind == "engine" {
				continue
			}
			if (tn.status.HostUUID != "" && tn.status.HostUUID == member.NodeUUID) ||
				tn.entry.Address == member.IPAddress {
				existing = tn
				break
			}
		}

		if existing != nil {
			if existing.status.HostUUID == "" {
				existing.status.HostUUID = member.NodeUUID
			}
			continue
		}

		entry := ManualEntry{
			Kind:    "pair",
			Address: member.IPAddress,
			Name:    member.Name,
		}
		id := nodeID(entry)
		if _, occupied := m.nodes[id]; occupied {
			continue
		}
		status := ManualNodeStatus{
			Kind:                 "pair",
			FromCluster:          true,
			IdentityVerification: "unverified",
			ID:                   id,
			Name:                 entry.Name,
			Address:              entry.Address,
			HostUUID:             member.NodeUUID,
			ClusterUUID:          member.NodeUUID,
			OllamaPort:           11434,
			NodeInfoPort:         14318,
		}
		tn := &trackedNode{
			entry:       entry,
			status:      status,
			fromCluster: true,
		}
		m.nodes[id] = tn
		m.startTelemetryLoopLocked(id, tn)
		toProbe = append(toProbe, tn)
	}

	for _, id := range toRemove {
		m.codec.Notify("node/removed", ManualNodeStatus{ID: id})
		_ = m.codec.Notify("errors:clear", errors.ClearParams{ID: probeFailedID(id)})
	}

	m.mu.Unlock()
	for _, tracked := range toProbe {
		go func(tn *trackedNode) {
			m.probeNode(tn.entry)
			m.mu.Lock()
			defer m.mu.Unlock()
			if current := m.nodes[nodeID(tn.entry)]; current == tn {
				m.codec.Notify("node/discovered", tn.status)
			}
		}(tracked)
	}
}

func (m *Manager) probeAll(ctx context.Context) {
	m.mu.RLock()
	entries := make([]ManualEntry, 0, len(m.nodes))
	for _, tn := range m.nodes {
		entries = append(entries, tn.entry)
	}
	m.mu.RUnlock()

	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		m.probeNode(entry)
	}
}

func (m *Manager) probeNode(entry ManualEntry) {
	addr := entry.Address
	id := nodeID(entry)

	m.mu.RLock()
	tracked, exists := m.nodes[id]
	if !exists || tracked.entry != entry {
		m.mu.RUnlock()
		return
	}
	prior := tracked.status
	fromCluster := tracked.fromCluster
	m.mu.RUnlock()
	// Use the request start as the age anchor so transport time cannot make a
	// remotely sampled observation look fresher than it is.
	nodeInfoReceived := m.clockNow()
	var info NodeInfoResponse
	nodeInfoPort := 14318
	if entry.TLSPort > 0 {
		nodeInfoPort = entry.TLSPort
	}
	nodeInfoUp := false
	clusterUUID := ""
	emPort := 0
	if entry.Kind != "engine" {
		info, nodeInfoPort, nodeInfoUp = m.authenticatedNodeInfo(m.ctx, entry, prior.ClusterUUID)
	}
	if nodeInfoUp {
		clusterUUID = *info.ClusterUUID
		emPort = info.PeerMetadata.Services[noderec.ServiceEngineManager]
	}
	emUp, emRes, engineNative := m.probePeerEngineManager(m.ctx, addr, clusterUUID, info.PeerRecordID, emPort, m.engineNativeDue(id))

	finalModels := emRes.Models
	finalModelsByEngine := emRes.ModelsByEngine
	finalLoadedByEngine := emRes.LoadedByEngine

	// Only an explicit engine choice enables the labelled manual bypass.
	// PAIR intent never depends on endpoint availability, including after replay.
	canProbePlaintextEngines := entry.Kind == "engine"

	var (
		ollamaUp, lmStudioUp, omlxUp, llamacppUp                 bool
		ollamaModels, lmStudioModels, omlxModels, llamacppModels []string
	)
	if emUp {
		if finalModelsByEngine != nil {
			if olModels, ok := finalModelsByEngine["ollama"]; ok {
				ollamaUp = true
				ollamaModels = olModels
			}
			if lmModels, ok := finalModelsByEngine["lmstudio"]; ok {
				lmStudioUp = true
				lmStudioModels = lmModels
			}
			if omModels, ok := finalModelsByEngine["omlx"]; ok {
				omlxUp = true
				omlxModels = omModels
			}
			if lcModels, ok := finalModelsByEngine["llamacpp"]; ok {
				llamacppUp = true
				llamacppModels = lcModels
			}
		}
		if canProbePlaintextEngines {
			if !ollamaUp {
				ollamaUp, ollamaModels = m.probeOllama(addr, 11434)
			}
			if !lmStudioUp {
				lmStudioUp, lmStudioModels = m.probeLMStudio(addr, lmStudioPort)
			}
			if !omlxUp {
				omlxUp, omlxModels = m.probeOMLX(addr, omlxPort)
			}
			if !llamacppUp {
				llamacppUp, llamacppModels = m.probeLlamaCPP(addr, llamacppPort)
			}
		}
		if ollamaUp && (finalModelsByEngine == nil || finalModelsByEngine["ollama"] == nil) && len(ollamaModels) > 0 {
			if finalModelsByEngine == nil {
				finalModelsByEngine = make(map[string][]string)
			}
			finalModelsByEngine["ollama"] = ollamaModels
			finalModels = mergeModels(finalModels, ollamaModels)
		}
		if lmStudioUp && (finalModelsByEngine == nil || finalModelsByEngine["lmstudio"] == nil) && len(lmStudioModels) > 0 {
			if finalModelsByEngine == nil {
				finalModelsByEngine = make(map[string][]string)
			}
			finalModelsByEngine["lmstudio"] = lmStudioModels
			finalModels = mergeModels(finalModels, lmStudioModels)
		}
		if omlxUp && (finalModelsByEngine == nil || finalModelsByEngine["omlx"] == nil) && len(omlxModels) > 0 {
			if finalModelsByEngine == nil {
				finalModelsByEngine = make(map[string][]string)
			}
			finalModelsByEngine["omlx"] = omlxModels
			finalModels = mergeModels(finalModels, omlxModels)
		}
		if llamacppUp && (finalModelsByEngine == nil || finalModelsByEngine["llamacpp"] == nil) && len(llamacppModels) > 0 {
			if finalModelsByEngine == nil {
				finalModelsByEngine = make(map[string][]string)
			}
			finalModelsByEngine["llamacpp"] = llamacppModels
			finalModels = mergeModels(finalModels, llamacppModels)
		}
	} else {
		if canProbePlaintextEngines {
			ollamaUp, ollamaModels = m.probeOllama(addr, 11434)
			lmStudioUp, lmStudioModels = m.probeLMStudio(addr, lmStudioPort)
			omlxUp, omlxModels = m.probeOMLX(addr, omlxPort)
			llamacppUp, llamacppModels = m.probeLlamaCPP(addr, llamacppPort)
		}
		finalModels = mergeModels(ollamaModels, lmStudioModels, omlxModels, llamacppModels)
		finalModelsByEngine = make(map[string][]string)
		if len(ollamaModels) > 0 {
			finalModelsByEngine["ollama"] = ollamaModels
		}
		if len(lmStudioModels) > 0 {
			finalModelsByEngine["lmstudio"] = lmStudioModels
		}
		if len(omlxModels) > 0 {
			finalModelsByEngine["omlx"] = omlxModels
		}
		if len(llamacppModels) > 0 {
			finalModelsByEngine["llamacpp"] = llamacppModels
		}
		if len(finalModelsByEngine) == 0 {
			finalModelsByEngine = nil
		}
	}

	var msSince int64
	if info.TelemetryValid {
		age := info.MSSince
		if age < 0 {
			age = 0
		}
		elapsed := m.clockNow().Sub(nodeInfoReceived).Milliseconds()
		if elapsed < 0 {
			elapsed = 0
		}
		if age > 0 && elapsed > math.MaxInt64-age {
			msSince = math.MaxInt64
		} else {
			msSince = age + elapsed
		}
		if msSince < info.MSSince {
			msSince = info.MSSince
		}
	}

	verification := "unverified"
	if entry.Kind == "engine" {
		verification = "manual"
	}
	if nodeInfoUp {
		verification = "verified"
	}
	newStatus := ManualNodeStatus{
		Kind:                   entry.Kind,
		FromCluster:            fromCluster,
		IdentityVerification:   verification,
		PeerRecordID:           info.PeerRecordID,
		PeerMetadata:           info.PeerMetadata,
		ID:                     id,
		Name:                   entry.Name,
		Address:                addr,
		OllamaUp:               ollamaUp,
		OllamaPort:             11434,
		OllamaModels:           ollamaModels,
		LMStudioUp:             lmStudioUp,
		LMStudioPort:           lmStudioPort,
		LMStudioModels:         lmStudioModels,
		OMLXUp:                 omlxUp,
		LlamaCPPUp:             llamacppUp,
		OMLXPort:               omlxPort,
		LlamaCPPPort:           llamacppPort,
		OMLXModels:             omlxModels,
		LlamaCPPModels:         llamacppModels,
		NodeInfoUp:             nodeInfoUp,
		NodeInfoPort:           nodeInfoPort,
		TLSEnabled:             entry.TLSPort > 0,
		MTLSRequired:           entry.TLSPort > 0 && entry.MTLS,
		GPUs:                   info.GPUs,
		CPU:                    info.CPU,
		Memory:                 info.Memory,
		TelemetryValid:         info.TelemetryValid,
		MSSince:                msSince,
		SampleSeq:              info.SampleSeq,
		HostUUID:               info.HostUUID,
		ClusterUUID:            clusterUUID,
		Models:                 finalModels,
		ModelsByEngine:         finalModelsByEngine,
		LoadedByEngine:         finalLoadedByEngine,
		DownloadedByEngine:     emRes.DownloadedByEngine,
		DownloadErrorsByEngine: emRes.DownloadErrorsByEngine,
		EngineNative:           engineNative,
	}

	if nodeInfoUp {
		newStatus.OllamaPort = info.PeerMetadata.Services[noderec.ServiceOllama]
		newStatus.LMStudioPort = info.PeerMetadata.Services[noderec.ServiceLMStudio]
		newStatus.OMLXPort = info.PeerMetadata.Services[noderec.ServiceOMLX]
		newStatus.LlamaCPPPort = info.PeerMetadata.Services[noderec.ServiceLlamaCPP]
		newStatus.OllamaUp = newStatus.OllamaUp && newStatus.OllamaPort > 0
		newStatus.LMStudioUp = newStatus.LMStudioUp && newStatus.LMStudioPort > 0
		newStatus.OMLXUp = newStatus.OMLXUp && newStatus.OMLXPort > 0
		newStatus.LlamaCPPUp = newStatus.LlamaCPPUp && newStatus.LlamaCPPPort > 0
	}
	reachable := newStatus.OllamaUp || newStatus.LMStudioUp || newStatus.OMLXUp || newStatus.LlamaCPPUp || newStatus.NodeInfoUp || emUp

	m.mu.Lock()
	tn, exists := m.nodes[id]
	if !exists || tn != tracked || tn.entry != entry {
		m.mu.Unlock()
		return
	}
	if newStatus.PeerRecordID != "" {
		m.mesh.Refresh()
		if newStatus.PeerRecordID != m.mesh.PeerRecordID(newStatus.ClusterUUID) {
			m.mu.Unlock()
			return
		}
	}

	// State commit and publication form one transaction with replacement and
	// removal. An older engine observation must never overtake a new PAIR preview.
	defer m.mu.Unlock()
	prev := tn.status
	prevFails := tn.consecutiveFails
	// A probe that did not prove the peer's identity returns no HostUUID, and
	// that clears the last one: an identity counts only while it is proven. The
	// broker then keys the node by a preview id made from its manual id, until a
	// probe over pinned mTLS proves the identity again.
	if newStatus.PeerRecordID != prev.PeerRecordID {
		tn.engineNative = nil
	}
	// A node with no view keeps the one it had: the last-good rule the
	// node-scanner's engine-native sweep follows too. A node that never
	// produced a view has none, and a node whose engine publishes no admin
	// API gains no view. The view is kept on the tracked node rather than
	// only on the status, so a probe that overlaps another one cannot drop a
	// reading the other took.
	if newStatus.EngineNative != nil {
		tn.engineNative = newStatus.EngineNative
	}
	newStatus.EngineNative = tn.engineNative
	// PeerMetadata (including app) is the current probe's snapshot, not
	// last-good data. Never restore it from the prior status.

	tn.status = newStatus
	if reachable {
		tn.consecutiveFails = 0
	} else {
		tn.consecutiveFails++
	}
	curFails := tn.consecutiveFails

	changed := prev.IdentityVerification != newStatus.IdentityVerification || prev.PeerRecordID != newStatus.PeerRecordID ||
		!reflect.DeepEqual(prev.PeerMetadata, newStatus.PeerMetadata) ||
		prev.OllamaPort != newStatus.OllamaPort || prev.LMStudioPort != newStatus.LMStudioPort ||
		prev.OllamaUp != newStatus.OllamaUp ||
		prev.LMStudioUp != newStatus.LMStudioUp ||
		prev.OMLXUp != newStatus.OMLXUp ||
		prev.LlamaCPPUp != newStatus.LlamaCPPUp ||
		prev.OMLXPort != newStatus.OMLXPort ||
		prev.LlamaCPPPort != newStatus.LlamaCPPPort ||
		prev.NodeInfoUp != newStatus.NodeInfoUp ||
		prev.HostUUID != newStatus.HostUUID ||
		prev.ClusterUUID != newStatus.ClusterUUID ||
		!sliceEqual(prev.OllamaModels, newStatus.OllamaModels) ||
		!sliceEqual(prev.LMStudioModels, newStatus.LMStudioModels) ||
		!sliceEqual(prev.OMLXModels, newStatus.OMLXModels) ||
		!sliceEqual(prev.LlamaCPPModels, newStatus.LlamaCPPModels) ||
		!sliceEqual(prev.Models, newStatus.Models) ||
		!mapsEqual(prev.ModelsByEngine, newStatus.ModelsByEngine) ||
		!mapsEqual(prev.LoadedByEngine, newStatus.LoadedByEngine) ||
		!reflect.DeepEqual(prev.DownloadedByEngine, newStatus.DownloadedByEngine) ||
		!reflect.DeepEqual(prev.DownloadErrorsByEngine, newStatus.DownloadErrorsByEngine) ||
		!gpusEqual(prev.GPUs, newStatus.GPUs) ||
		!cpuEqual(prev.CPU, newStatus.CPU) ||
		!memoryEqual(prev.Memory, newStatus.Memory) ||
		prev.TelemetryValid != newStatus.TelemetryValid ||
		prev.SampleSeq != newStatus.SampleSeq ||
		!enginenative.SameView(prev.EngineNative, newStatus.EngineNative)

	if changed {
		slog.Info("manual node state changed",
			"node_id", id, "addr", addr,
			"ollama_up", newStatus.OllamaUp, "node_info_up", newStatus.NodeInfoUp,
			"models", len(newStatus.Models), "gpus", len(newStatus.GPUs))
		m.codec.Notify("node/updated", newStatus)
	} else {
		slog.Debug("manual node probe stable",
			"node_id", id, "addr", addr,
			"ollama_up", newStatus.OllamaUp, "node_info_up", newStatus.NodeInfoUp)
	}

	// Surface the consecutive-failure transition through the errors
	// pipeline. The supervising broker (dispatchSubprocessErrorsNotif)
	// reads these off our stdio and forwards to nvpair-errors. NodeID
	// and Timestamp are intentionally left empty/zero — the broker
	// stamps both with the canonical local-node-id and wall clock.
	//
	// Report fires exactly once per failure episode (on the probe
	// where the counter first hits the threshold). A recovery (one
	// reachable probe after having been above threshold) emits
	// errors:clear; further successful probes are no-ops.
	switch {
	case !reachable && prevFails < probeFailThreshold && curFails == probeFailThreshold:
		subject := fmt.Sprintf("Manual node %q", id)
		if fromCluster {
			subject = fmt.Sprintf("Cluster roster address %q for %q", addr, id)
		}
		msg := fmt.Sprintf("%s has not responded to probes for %d consecutive cycles (%s)", subject, probeFailThreshold, probeFailThreshold*probeInterval)
		// Only a saved IP entry needs operator action after renumbering.
		// Hostnames re-resolve, and roster seeds follow the cluster roster.
		if !fromCluster && net.ParseIP(addr) != nil {
			msg += ". This node was added by IP address, so if the device was reassigned a new IP it will not recover automatically — re-add it with the current address, or add it by hostname so it can be re-resolved."
		}
		if err := m.codec.Notify("errors:report", errors.ServiceError{
			ID:       probeFailedID(id),
			Message:  msg,
			Severity: "warning",
			Action:   "none",
		}); err != nil {
			log.Printf("failed to send errors:report for %s: %v", id, err)
		}
	case reachable && prevFails >= probeFailThreshold:
		if err := m.codec.Notify("errors:clear", errors.ClearParams{
			ID: probeFailedID(id),
		}); err != nil {
			log.Printf("failed to send errors:clear for %s: %v", id, err)
		}
	}
}

// probeFailedID is the canonical ServiceError id for a manual node
// whose consecutive-failure counter has crossed the threshold. Single
// function so the report and clear can never drift (the dispatcher
// matches by literal string).
func probeFailedID(nodeID string) string {
	return "manual-nodes:probe-failed:" + nodeID
}

const (
	lmStudioPort      = 1234
	omlxPort          = 1236
	llamacppPort      = 8082
	engineManagerPort = 14322
)

type engineManagerModels struct {
	Models                 []string                             `json:"models"`
	ModelsByEngine         map[string][]string                  `json:"modelsByEngine"`
	LoadedByEngine         map[string][]string                  `json:"loadedByEngine"`
	DownloadedByEngine     map[string][]noderec.DownloadedModel `json:"downloadedByEngine,omitempty"`
	DownloadErrorsByEngine map[string]string                    `json:"downloadErrorsByEngine,omitempty"`
}

// engineNativeDue reports whether this node's engine view is due for a fresh
// reading, and claims the reading when it is.
//
// The claim is what keeps the view on its own cadence: a probe that does not
// read the view leaves the node with the view it already had, so the node's
// record changes only when the reading itself moves.
func (m *Manager) engineNativeDue(id string) bool {
	now := m.clockNow()
	m.mu.Lock()
	defer m.mu.Unlock()
	tn, ok := m.nodes[id]
	if !ok {
		return false
	}
	if now.Sub(tn.lastEngineNativeAt) < engineNativeRefreshInterval {
		return false
	}
	tn.lastEngineNativeAt = now
	return true
}

// probeLMStudio checks LM Studio's OpenAI-compatible server on addr:port. A
// single GET /v1/models doubles as the liveness check and the model list (the
// response is {"data":[{"id":"..."}],...}). Returns whether it is up and the
// model ids it serves.
func (m *Manager) probeLMStudio(addr string, port int) (bool, []string) {
	url := "http://" + net.JoinHostPort(addr, strconv.Itoa(port)) + "/v1/models"
	start := time.Now()
	resp, err := m.client.Get(url)
	if err != nil {
		slog.Debug("manual probe lmstudio failed",
			"addr", addr, "port", port, "duration_ms", time.Since(start).Milliseconds(), "err", err)
		return false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Debug("manual probe lmstudio non-OK",
			"addr", addr, "port", port, "status", resp.StatusCode,
			"duration_ms", time.Since(start).Milliseconds())
		return false, nil
	}
	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, modelsResponseLimit)).Decode(&result); err != nil {
		// Reachable, but the model list didn't parse — still report it up.
		slog.Debug("manual probe lmstudio up (models parse failed)",
			"addr", addr, "port", port, "err", err)
		return true, nil
	}
	models := make([]string, 0, len(result.Data))
	for _, d := range result.Data {
		if d.ID != "" {
			models = append(models, d.ID)
		}
	}
	slog.Debug("manual probe lmstudio up",
		"addr", addr, "port", port, "models", len(models),
		"duration_ms", time.Since(start).Milliseconds())
	return true, models
}

func (m *Manager) probeLlamaCPP(addr string, port int) (bool, []string) {
	url := "http://" + net.JoinHostPort(addr, strconv.Itoa(port)) + "/v1/models"
	start := time.Now()
	resp, err := m.client.Get(url)
	if err != nil {
		slog.Debug("manual probe llama.cpp failed",
			"addr", addr, "port", port, "duration_ms", time.Since(start).Milliseconds(), "err", err)
		return false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Debug("manual probe llama.cpp non-OK",
			"addr", addr, "port", port, "status", resp.StatusCode,
			"duration_ms", time.Since(start).Milliseconds())
		return false, nil
	}
	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, modelsResponseLimit)).Decode(&result); err != nil {
		// Reachable, but the model list didn't parse — still report it up.
		slog.Debug("manual probe llama.cpp up (models parse failed)",
			"addr", addr, "port", port, "err", err)
		return true, nil
	}
	models := make([]string, 0, len(result.Data))
	for _, d := range result.Data {
		if d.ID != "" {
			models = append(models, d.ID)
		}
	}
	slog.Debug("manual probe llama.cpp up",
		"addr", addr, "port", port, "models", len(models),
		"duration_ms", time.Since(start).Milliseconds())
	return true, models
}

// probeOMLX checks oMLX's OpenAI-compatible server on addr:port. A single
// GET /v1/models doubles as the liveness check and the model list.
// If the target is an omlx-proxy rejecting plaintext from non-loopback,
// it returns 403 Forbidden with "loopback-only", identifying the service.
func (m *Manager) probeOMLX(addr string, port int) (bool, []string) {
	url := "http://" + net.JoinHostPort(addr, strconv.Itoa(port)) + "/v1/models"
	start := time.Now()
	resp, err := m.client.Get(url)
	if err != nil {
		slog.Debug("manual probe omlx failed",
			"addr", addr, "port", port, "duration_ms", time.Since(start).Milliseconds(), "err", err)
		return false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		var errResp struct {
			Code string `json:"code"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, probeErrorResponseLimit)).Decode(&errResp); err == nil && errResp.Code == "loopback-only" {
			slog.Debug("manual probe omlx proxy identified via loopback-only 403", "addr", addr, "port", port)
			return true, nil
		}
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		slog.Debug("manual probe omlx non-OK",
			"addr", addr, "port", port, "status", resp.StatusCode,
			"duration_ms", time.Since(start).Milliseconds())
		return false, nil
	}
	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, modelsResponseLimit)).Decode(&result); err != nil {
		slog.Debug("manual probe omlx up (models parse failed)",
			"addr", addr, "port", port, "err", err)
		return true, nil
	}
	models := make([]string, 0, len(result.Data))
	for _, d := range result.Data {
		if d.ID != "" {
			models = append(models, d.ID)
		}
	}
	slog.Debug("manual probe omlx up",
		"addr", addr, "port", port, "models", len(models),
		"duration_ms", time.Since(start).Milliseconds())
	return true, models
}

func (m *Manager) probeOllama(addr string, port int) (bool, []string) {
	url := "http://" + net.JoinHostPort(addr, strconv.Itoa(port)) + "/"
	start := time.Now()
	resp, err := m.client.Get(url)
	if err != nil {
		slog.Debug("manual probe ollama failed",
			"addr", addr, "port", port, "duration_ms", time.Since(start).Milliseconds(), "err", err)
		return false, nil
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Debug("manual probe ollama non-OK",
			"addr", addr, "port", port, "status", resp.StatusCode,
			"duration_ms", time.Since(start).Milliseconds())
		return false, nil
	}

	models := m.fetchOllamaModels(addr, port)
	slog.Debug("manual probe ollama up",
		"addr", addr, "port", port, "models", len(models),
		"duration_ms", time.Since(start).Milliseconds())
	return true, models
}

func (m *Manager) fetchOllamaModels(addr string, port int) []string {
	url := "http://" + net.JoinHostPort(addr, strconv.Itoa(port)) + "/api/tags"
	resp, err := m.client.Get(url)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var result struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, modelsResponseLimit)).Decode(&result); err != nil {
		return nil
	}
	names := make([]string, 0, len(result.Models))
	for _, m := range result.Models {
		names = append(names, m.Name)
	}
	return names
}

// Poll intents for the X-NVPAIR-Poll header. There is no shared constant for
// these: they are node-info's inbound vocabulary, and a consumer that renames one
// only breaks sampling silently.
const (
	pollIntentScheduling = "scheduling"
	pollIntentBackground = "background"
)

// pollIntent is the header value for the next node-info GET. The two-second
// telemetry cadence is ours to keep; the header decides the target's, and a
// scheduling lease renewed with nothing scheduled kept every manual peer sampling
// at five seconds instead of idling.
func (m *Manager) pollIntent() string {
	if m.schedulingDemand.Load() {
		return pollIntentScheduling
	}
	return pollIntentBackground
}

// setSchedulingDemand records the broker's scheduling-demand decision.
func (m *Manager) setSchedulingDemand(active bool) {
	m.schedulingDemand.Store(active)
}

func (m *Manager) probeNodeInfo(client *http.Client, scheme, addr string, port int) (bool, NodeInfoResponse) {
	return m.probeNodeInfoWithPoll(m.ctx, client, scheme, addr, port, m.pollIntent())
}

func (m *Manager) probeNodeInfoWithPoll(ctx context.Context, client *http.Client, scheme, addr string, port int, poll string) (bool, NodeInfoResponse) {
	url := scheme + "://" + net.JoinHostPort(addr, strconv.Itoa(port)) + "/v1/node-info"
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, NodeInfoResponse{}
	}
	req.Header.Set("X-NVPAIR-Poll", poll)
	resp, err := client.Do(req)
	if err != nil {
		slog.Debug("manual probe node-info failed",
			"addr", addr, "port", port, "scheme", scheme,
			"duration_ms", time.Since(start).Milliseconds(), "err", err)
		return false, NodeInfoResponse{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Debug("manual probe node-info non-OK",
			"addr", addr, "port", port, "scheme", scheme, "status", resp.StatusCode,
			"duration_ms", time.Since(start).Milliseconds())
		return false, NodeInfoResponse{}
	}

	var result NodeInfoResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, nodeInfoResponseLimit)).Decode(&result); err != nil {
		slog.Debug("manual probe node-info decode failed",
			"addr", addr, "port", port, "scheme", scheme, "err", err,
			"duration_ms", time.Since(start).Milliseconds())
		return false, NodeInfoResponse{}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, probeErrorResponseLimit))
	slog.Debug("manual probe node-info up",
		"addr", addr, "port", port, "scheme", scheme, "gpus", len(result.GPUs),
		"has_cpu", result.CPU != nil, "has_memory", result.Memory != nil,
		"duration_ms", time.Since(start).Milliseconds())
	return true, result
}

func (m *Manager) startTelemetryLoopLocked(id string, tn *trackedNode) {
	if tn.cancelTelemetry != nil {
		tn.cancelTelemetry()
	}
	base := m.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(base)
	tn.cancelTelemetry = cancel
	interval, idle := m.getTelemetryIntervals(id)
	entry := tn.entry
	go m.runTelemetryLoop(ctx, id, entry, interval, idle)
}

func (m *Manager) runTelemetryLoop(ctx context.Context, id string, entry ManualEntry, interval, idle time.Duration) {
	var inFlight atomic.Bool
	m.schedulingDemand.Run(ctx, interval, idle, func() {
		if !inFlight.CompareAndSwap(false, true) {
			return
		}
		go func() { defer inFlight.Store(false); m.probeNodeTelemetry(ctx, id, entry) }()
	})
}

func (m *Manager) probeNodeTelemetry(ctx context.Context, id string, entry ManualEntry) {
	ctx, cancel := context.WithTimeout(ctx, telemetryProbeTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	m.mu.RLock()
	tn, exists := m.nodes[id]
	if !exists {
		m.mu.RUnlock()
		return
	}
	tracked := tn
	trackedEntry := tn.entry
	prior := tn.status
	m.mu.RUnlock()
	if entry.Kind == "engine" || trackedEntry != entry || prior.PeerRecordID == "" {
		return
	}
	nodeInfoReceived := m.clockNow()
	info, _, nodeInfoUp := m.authenticatedNodeInfo(ctx, entry, prior.ClusterUUID)

	if !nodeInfoUp || ctx.Err() != nil {
		return
	}

	m.mu.Lock()
	tn, exists = m.nodes[id]
	m.mesh.Refresh()
	if !exists || tn != tracked || tn.entry != entry || tn.status.PeerRecordID != info.PeerRecordID || prior.PeerRecordID != info.PeerRecordID || info.PeerRecordID != m.mesh.PeerRecordID(prior.ClusterUUID) {
		m.mu.Unlock()
		return
	}
	defer m.mu.Unlock()
	hostUUID := info.HostUUID

	var msSince int64
	if info.TelemetryValid {
		age := info.MSSince
		if age < 0 {
			age = 0
		}
		elapsed := m.clockNow().Sub(nodeInfoReceived).Milliseconds()
		if elapsed < 0 {
			elapsed = 0
		}
		if age > 0 && elapsed > math.MaxInt64-age {
			msSince = math.MaxInt64
		} else {
			msSince = age + elapsed
		}
		if msSince < info.MSSince {
			msSince = info.MSSince
		}
	}

	var utilization uint32
	for i := range info.GPUs {
		if reading := info.GPUs[i].UtilizationPercent; reading != nil && *reading > utilization {
			utilization = *reading
		}
	}

	_ = m.codec.Notify("node/telemetry", NodeTelemetryNotification{
		PeerRecordID:      info.PeerRecordID,
		ID:                id,
		HostUUID:          hostUUID,
		GPUUtilizationPct: utilization,
		TelemetryValid:    info.TelemetryValid,
		MSSince:           msSince,
		SampleSeq:         info.SampleSeq,
	})
}

func (m *Manager) addNode(entry ManualEntry) ManualNodeStatus {
	if entry.Kind == "" {
		entry.Kind = "pair"
	}
	id := nodeID(entry)

	nodeInfoPort := 14318
	if entry.TLSPort > 0 {
		nodeInfoPort = entry.TLSPort
	}
	verification := "unverified"
	if entry.Kind == "engine" {
		verification = "manual"
	}
	status := ManualNodeStatus{
		Kind:                 entry.Kind,
		IdentityVerification: verification,
		ID:                   id,
		Name:                 entry.Name,
		Address:              entry.Address,
		OllamaPort:           11434,
		NodeInfoPort:         nodeInfoPort,
		TLSEnabled:           entry.TLSPort > 0,
		MTLSRequired:         entry.TLSPort > 0 && entry.MTLS,
	}

	var supersededClusterIDs []string
	m.mu.Lock()
	for existingID, tn := range m.nodes {
		if existingID == id || !tn.fromCluster || entry.Kind == "engine" {
			continue
		}
		if tn.entry.Address == entry.Address {
			if status.HostUUID == "" && tn.status.HostUUID != "" {
				status.HostUUID = tn.status.HostUUID
			}
			if status.ClusterUUID == "" && tn.status.ClusterUUID != "" {
				status.ClusterUUID = tn.status.ClusterUUID
			}
			if tn.cancelTelemetry != nil {
				tn.cancelTelemetry()
			}
			delete(m.nodes, existingID)
			supersededClusterIDs = append(supersededClusterIDs, existingID)
		}
	}
	existing, replacing := m.nodes[id]
	if replacing && existing.cancelTelemetry != nil {
		existing.cancelTelemetry()
	}
	tn := &trackedNode{entry: entry, status: status}
	m.nodes[id] = tn
	m.startTelemetryLoopLocked(id, tn)
	if replacing {
		// Withdraw the old route now, before the replacement's network probe.
		m.codec.Notify("node/updated", status)
	}

	for _, oldID := range supersededClusterIDs {
		m.codec.Notify("node/removed", ManualNodeStatus{ID: oldID})
		_ = m.codec.Notify("errors:clear", errors.ClearParams{ID: probeFailedID(oldID)})
	}

	m.mu.Unlock()
	go func() {
		m.probeNode(entry)
		m.mu.Lock()
		defer m.mu.Unlock()
		if current := m.nodes[id]; current == tn {
			m.codec.Notify("node/discovered", tn.status)
		}
	}()

	return status
}

func (m *Manager) removeNode(id string) bool {
	m.mu.Lock()
	tn, exists := m.nodes[id]
	if exists {
		if tn.cancelTelemetry != nil {
			tn.cancelTelemetry()
		}
		delete(m.nodes, id)
		m.lastMembersInfo = nil
		m.lastMembersMtime = time.Time{}
		m.codec.Notify("node/removed", ManualNodeStatus{ID: id})
		// Defensive clear: if this node had a probe-failed entry it
		// would outlive the node itself otherwise — the UI would
		// show an error for an id the user no longer has in their
		// list. nvpair-errors treats the clear as a no-op when the id
		// is absent, so this is safe to fire unconditionally.
		if err := m.codec.Notify("errors:clear", errors.ClearParams{
			ID: probeFailedID(id),
		}); err != nil {
			log.Printf("failed to send errors:clear on remove for %s: %v", id, err)
		}
	}
	m.mu.Unlock()
	if exists {
		m.syncClusterMembers()
	}
	return exists
}

func (m *Manager) listNodes() []ManualNodeStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]ManualNodeStatus, 0, len(m.nodes))
	for _, tn := range m.nodes {
		result = append(result, tn.status)
	}
	return result
}

func (m *Manager) readLoop(ctx context.Context) error {
	for {
		msg, err := m.codec.Read()
		if err != nil {
			if err == io.EOF || ctx.Err() != nil {
				return nil
			}
			var de *jsonrpc.DecodeError
			if stderrors.As(err, &de) {
				continue
			}
			log.Printf("JSON-RPC read error (terminal): %v", err)
			return err
		}
		m.handleMessage(msg)
		if ctx.Err() != nil {
			return nil
		}
	}
}

func (m *Manager) handleMessage(msg *Message) {
	if msg.Method == applog.SetLevelMethod {
		resolved, err := applog.HandleSetLevelParams(msg.Params)
		if msg.IsRequest() {
			if err != nil {
				m.codec.RespondError(msg.ID, -32602, err.Error())
				return
			}
			m.codec.Respond(msg.ID, map[string]string{"level": resolved})
		}
		if err != nil {
			slog.Warn("log/set-level rejected", "err", err)
		} else {
			slog.Info("log level changed", "level", resolved)
		}
		return
	}

	// The broker's scheduling-demand decision is a notification: there is nothing
	// to answer, and the value is state it re-sends on every respawn.
	if msg.Method == noderec.MethodSetSchedulingDemand {
		var params noderec.SchedulingDemandParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			if msg.IsRequest() {
				m.codec.RespondError(msg.ID, -32602, err.Error())
			}
			return
		}
		m.setSchedulingDemand(params.Active)
		if msg.IsRequest() {
			_ = m.codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
		return
	}

	if !msg.IsRequest() {
		if msg.IsNotification() {
			log.Printf("ignoring incoming notification: %s", msg.Method)
		}
		return
	}

	switch msg.Method {
	case workerhealth.Method:
		if err := m.codec.Respond(msg.ID, workerhealth.OK()); err != nil {
			slog.Error("failed to respond to worker/health", "err", err)
		}

	case "node/add":
		var entry ManualEntry
		if err := json.Unmarshal(msg.Params, &entry); err != nil {
			m.codec.RespondError(msg.ID, -32602, "invalid params: expected {\"address\": \"...\"}")
			return
		}
		if err := validateManualEntry(&entry); err != nil {
			m.codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		status := m.addNode(entry)
		if err := m.codec.Respond(msg.ID, status); err != nil {
			log.Printf("failed to respond to node/add: %v", err)
		}
		log.Printf("manual node added: %s (%s)", status.ID, entry.Address)

	case "node/remove":
		var params struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			m.codec.RespondError(msg.ID, -32602, "invalid params: expected {\"id\": \"...\"}")
			return
		}
		removed := m.removeNode(params.ID)
		if err := m.codec.Respond(msg.ID, map[string]bool{"removed": removed}); err != nil {
			log.Printf("failed to respond to node/remove: %v", err)
		}
		if removed {
			log.Printf("manual node removed: %s", params.ID)
		}

	case "nodes/list":
		nodes := m.listNodes()
		if err := m.codec.Respond(msg.ID, map[string][]ManualNodeStatus{"nodes": nodes}); err != nil {
			log.Printf("failed to respond to nodes/list: %v", err)
		}

	case "shutdown":
		if err := m.codec.Respond(msg.ID, nil); err != nil {
			log.Printf("failed to respond to shutdown: %v", err)
		}
		log.Println("shutdown requested via JSON-RPC")
		m.cancel()

	default:
		if err := m.codec.RespondError(msg.ID, -32601, fmt.Sprintf("method not found: %s", msg.Method)); err != nil {
			log.Printf("failed to send error response: %v", err)
		}
	}
}

func nodeID(entry ManualEntry) string {
	if entry.Name != "" {
		return entry.Name
	}
	return "manual:" + entry.Address
}

func sliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func gpusEqual(a, b []GPUInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !noderec.GPUInfo(a[i]).Equal(noderec.GPUInfo(b[i])) {
			return false
		}
	}
	return true
}

// cpuEqual and memoryEqual are nil-aware equality helpers for the new
// pointer-optional fields. Both sides being nil is equal (the node
// doesn't report that subsystem); exactly one being nil is a real
// change (the node started or stopped reporting it, e.g. an OS-level
// upgrade of nvpair-node-info); both non-nil compares the underlying
// struct by value. This mirrors what sliceEqual / gpusEqual do for
// their respective fields — any change, including a utilization tick
// moving from 41% to 42%, fires a node/updated event so downstream
// consumers can refresh their view.
func cpuEqual(a, b *CPUInfo) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func memoryEqual(a, b *MemoryInfo) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func mergeModels(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, m := range l {
			if m != "" && !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	return out
}

func mapsEqual(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !sliceEqual(va, vb) {
			return false
		}
	}
	return true
}
