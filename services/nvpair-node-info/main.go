// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	"nvpair-shared/listen"
	"nvpair-shared/nodeid"
	"nvpair-shared/noderec"
	"nvpair-shared/splitlisten"
)

type GPUInfo struct {
	Name               string     `json:"name"`
	MemoryKind         MemoryKind `json:"memory_kind"`
	VRAMBytes          *uint64    `json:"vram_bytes,omitempty"`
	VRAMUsedBytes      *uint64    `json:"vram_used_bytes,omitempty"`
	SharedBytes        *uint64    `json:"shared_bytes,omitempty"`
	SharedUsedBytes    *uint64    `json:"shared_used_bytes,omitempty"`
	UtilizationPercent *uint32    `json:"utilization_percent,omitempty"`

	// statsKey is the opaque per-adapter identifier used to join this
	// static GPUInfo against statsCollector.Snapshot() results. Its
	// form is platform-specific: on Windows it's the PDH instance-name
	// form of the adapter's LUID (e.g. "luid_0x00000000_0x000054f0_phys_0");
	// on Linux it's the NVIDIA GPU UUID reported by nvidia-smi; on macOS it's
	// the IORegistry entry ID. Empty on hosts with no dynamic GPU source.
	// Unexported + json:"-" so it never travels over the wire.
	statsKey string `json:"-"`

	// usesSystemMemoryUsage is set by Linux static detection when nvidia-smi
	// cannot report GPU memory usage. Response assembly then maps the
	// independently collected system-memory usage onto VRAMUsedBytes.
	usesSystemMemoryUsage bool `json:"-"`
}

// CPUInfo is the node-level CPU readout. Name and Cores are filled once
// at startup from ghw; UtilizationPercent is refreshed every collector tick
// from PDH on Windows, /proc/stat on Linux, or Mach through gopsutil on macOS.
// Every field is omitempty so a value we couldn't read drops from JSON rather
// than appearing as a misleading literal zero — the one exception is
// UtilizationPercent on a CPU that really is idle, which renders the same as
// "unknown". That ambiguity is benign because it's visually identical to the
// user either way.
type CPUInfo struct {
	Name               string `json:"name,omitempty"`
	Cores              uint32 `json:"cores,omitempty"`
	UtilizationPercent uint32 `json:"utilization_percent,omitempty"`
}

// MemoryInfo is the node-level physical-RAM readout. TotalBytes is reported by
// ghw at startup except on macOS, where gopsutil supplies both total and used
// memory through Mach. Windows used memory comes from GlobalMemoryStatusEx and
// Linux used memory comes from /proc/meminfo.
type MemoryInfo struct {
	TotalBytes uint64 `json:"total_bytes,omitempty"`
	UsedBytes  uint64 `json:"used_bytes,omitempty"`
}

type NodeInfoResponse struct {
	IdentityVerification string                      `json:"identityVerification,omitempty"`
	PeerMetadata         *noderec.PeerMetadataParams `json:"peerMetadata,omitempty"`
	GPUs                 []GPUInfo                   `json:"GPUs"`
	CPU                  *CPUInfo                    `json:"cpu,omitempty"`
	Memory               *MemoryInfo                 `json:"memory,omitempty"`
	Sensors              *SensorInfo                 `json:"sensors,omitempty"`
	TelemetryValid       bool                        `json:"telemetryValid"`
	MSSince              int64                       `json:"msSince"`
	SampleSeq            uint64                      `json:"sampleSeq,omitempty"`
	// HostUUID is this node's stable identity. Public copies are claims; service
	// consumers require a matching pinned certificate and owned service metadata.
	HostUUID string `json:"hostUuid,omitempty"`
	// ClusterUUID is the cluster principal this node currently holds, empty when
	// it belongs to no cluster, and absent when this node does not (yet) know. It
	// is the mDNS-independent way for a peer to learn this node's membership:
	// membership otherwise travels only as the cluster-uuid= TXT key on this
	// host's mDNS record, so a peer that stops receiving that record keeps its
	// last observed value forever — and a peer still carrying a departed node's
	// principal suppresses the invite that would bring it back.
	//
	// A pointer with omitempty, so all three states are distinct on the wire:
	// absent means unknown, present-and-empty means unclustered, present means
	// that principal. A consumer must not read absent as unclustered — that is
	// how a node too old to report the field answers, and also how this node
	// answers before its parent has told it anything. Claiming "no cluster" on no
	// evidence would have a peer clear a correct annotation and offer an invite
	// its target will reject.
	ClusterUUID *string `json:"clusterUuid,omitempty"`
}

// clusterIdentity supports parent-supplied membership only for standalone
// launches without --cluster-dir. Broker-managed launches read the live mesh;
// public copies of either value confer no authority.
type clusterIdentity struct {
	mu   sync.RWMutex
	uuid string
	told bool
}

func (c *clusterIdentity) set(uuid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.uuid = uuid
	c.told = true
}

// get returns the principal and whether one has been pushed at all.
func (c *clusterIdentity) get() (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.uuid, c.told
}

// handleClusterIdentity applies a MethodSetClusterIdentity notification. A
// malformed payload is dropped rather than latching a wrong membership: the
// broker re-pushes on every change, so the next one corrects us.
func handleClusterIdentity(msg applog.StdinMessage, identity *clusterIdentity) {
	if msg.Method != noderec.MethodSetClusterIdentity {
		return
	}
	var params noderec.ClusterIdentityParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		slog.Warn("ignoring malformed cluster identity push", "err", err)
		return
	}
	identity.set(params.ClusterUUID)
	slog.Info("cluster identity updated", "clustered", params.ClusterUUID != "")
}

// handleDemand applies a MethodSetDemand ("stats/set-demand") notification.
func handleDemand(msg applog.StdinMessage, collector *statsCollector) {
	if msg.Method != noderec.MethodSetDemand {
		return
	}
	var params noderec.DemandParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		slog.Warn("ignoring malformed stats/set-demand push", "err", err)
		return
	}
	collector.SetLocalExecution(params.LocalExecution)
	slog.Info("stats demand updated", "localExecution", params.LocalExecution)
}

// detectGPUs lives in gpu_windows.go (DXGI), gpu_linux.go (nvidia-smi with a
// ghw fallback), gpu_darwin.go (IORegistry), and gpu_other.go (ghw fallback).
// detectCPU lives in cpu_detect.go; memory detection is split so macOS can use
// gopsutil where ghw has no implementation. The persistent stats collector that
// supplies dynamic CPU / VRAM / utilization / memory-used numbers lives
// in stats_windows.go / stats_linux.go / stats_darwin.go / stats_other.go.

// buildResponse merges the static identity pulled once at startup with
// the latest dynamic stats snapshot and returns the marshaled
// NodeInfoResponse body. Kept as a free function so unit tests can
// exercise the merge without standing up a collector or HTTP server.
//
// GPUs whose statsKey doesn't appear in snap.GPU (host with no dynamic GPU
// source, counter absent, or a just-plugged-in adapter the collector hasn't
// seen yet) omit their dynamic fields. Measured zero is present. GPUs marked
// usesSystemMemoryUsage use an independently measured system-memory reading,
// even when dynamic nvidia-smi collection is unavailable.
//
// cpuStatic is nil when static CPU introspection failed; memTotal is zero when
// physical-memory introspection failed. Both conditions omit their respective
// top-level object from the JSON entirely.
func buildResponse(gpus []GPUInfo, cpuStatic *CPUInfo, memTotal uint64, snap statsSnapshot, hostUUID string, clusterUUID *string) []byte {
	return buildResponseAt(gpus, cpuStatic, memTotal, snap, hostUUID, clusterUUID, time.Now())
}

func buildResponseAt(gpus []GPUInfo, cpuStatic *CPUInfo, memTotal uint64, snap statsSnapshot, hostUUID string, clusterUUID *string, now time.Time) []byte {
	resp := buildResponseStructAt(gpus, cpuStatic, memTotal, snap, hostUUID, clusterUUID, now)
	body, _ := json.Marshal(resp)
	return body
}

func buildResponseStructAt(gpus []GPUInfo, cpuStatic *CPUInfo, memTotal uint64, snap statsSnapshot, hostUUID string, clusterUUID *string, now time.Time) NodeInfoResponse {
	outGPUs := mergeGPUInventory(gpus, snap.GPUInventory)
	for i := range outGPUs {
		gpu := &outGPUs[i]
		if gpu.MemoryKind == "" {
			gpu.MemoryKind = MemoryUnavailable
		}
		if gpu.usesSystemMemoryUsage && snap.MemUsedValid {
			gpu.VRAMUsedBytes = &snap.MemUsedBytes
		}
		if s, ok := snap.GPU[gpu.statsKey]; ok && gpu.statsKey != "" {
			if gpu.MemoryKind == MemoryShared {
				if s.SharedUsedValid {
					gpu.VRAMUsedBytes = &s.SharedUsed
				}
			} else if gpu.MemoryKind != MemoryUnavailable && !gpu.usesSystemMemoryUsage && s.VRAMUsedValid {
				gpu.VRAMUsedBytes = &s.VRAMUsed
			}
			if gpu.MemoryKind == MemoryDedicated && s.SharedUsedValid {
				gpu.SharedUsedBytes = &s.SharedUsed
			}
			if s.UtilizationValid {
				gpu.UtilizationPercent = &s.UtilizationPct
			}
		}
	}

	telemetryValid, msSince, sampleSeq := telemetryStatus(snap.GPUSampledAt, snap.GPUSampleSeq, now)
	resp := NodeInfoResponse{
		GPUs:           outGPUs,
		TelemetryValid: telemetryValid,
		MSSince:        msSince,
		SampleSeq:      sampleSeq,
		HostUUID:       hostUUID,
		ClusterUUID:    clusterUUID,
	}
	resp.Sensors = snap.Sensors.wire(now)
	if cpuStatic != nil {
		cpu := *cpuStatic
		cpu.UtilizationPercent = snap.CPUUtilPct
		resp.CPU = &cpu
	}
	if memTotal > 0 {
		resp.Memory = &MemoryInfo{
			TotalBytes: memTotal,
			UsedBytes:  snap.MemUsedBytes,
		}
	}
	return resp
}

func telemetryStatus(sampledAt time.Time, seq uint64, now time.Time) (bool, int64, uint64) {
	if sampledAt.IsZero() {
		return false, 0, 0
	}
	age := now.Sub(sampledAt)
	if age < 0 {
		age = 0
	}
	return true, age.Milliseconds(), seq
}

func mergeGPUInventory(static, recovered []GPUInfo) []GPUInfo {
	merged := make([]GPUInfo, len(static))
	copy(merged, static)
	byStatsKey := make(map[string]int, len(merged))
	for i := range merged {
		if merged[i].statsKey != "" {
			byStatsKey[merged[i].statsKey] = i
		}
	}
	for _, gpu := range recovered {
		if gpu.statsKey == "" {
			continue
		}
		if index, ok := byStatsKey[gpu.statsKey]; ok {
			if merged[index].Name == "" {
				merged[index].Name = gpu.Name
			}
			if merged[index].VRAMBytes == nil {
				merged[index].VRAMBytes = gpu.VRAMBytes
			}
			if merged[index].MemoryKind == "" || merged[index].MemoryKind == MemoryUnavailable {
				merged[index].MemoryKind = gpu.MemoryKind
			}
			continue
		}
		byStatsKey[gpu.statsKey] = len(merged)
		merged = append(merged, gpu)
	}
	return merged
}

// nodeInfoHandler keeps plaintext hardware previews public. The TLS personality
// admits only currently pinned cluster clients. A public copy of the same JSON
// is never an identity proof: service consumers independently require pinned
// mTLS, matching identities and current authorization after the read.
func nodeInfoHandler(mesh *clustertrust.Mesh, body func(r *http.Request, verified bool) []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mesh.Refresh()
		verified := false
		if r.TLS != nil && mesh.Clustered() {
			if _, ok := mesh.VerifyClientPin(r); !ok {
				http.Error(w, "forbidden: not a pinned cluster peer", http.StatusForbidden)
				return
			}
			verified = true
		}
		// Verification belongs to this request, not a later membership read.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body(r, verified))
	}
}

func isBackgroundNodeInfoPoll(r *http.Request) bool {
	if r == nil {
		return false
	}
	return parsePollIntent(r.Header.Get("X-NVPAIR-Poll")) == PollIntentBackground
}

func isLoopbackRequest(r *http.Request) bool {
	if r == nil || r.RemoteAddr == "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func effectivePollIntent(r *http.Request, onBattery bool) string {
	if r == nil {
		return PollIntentForeground
	}
	intent := parsePollIntent(r.Header.Get("X-NVPAIR-Poll"))
	if intent == PollIntentForeground && onBattery && !isLoopbackRequest(r) {
		return PollIntentBackground
	}
	return intent
}

// Version is stamped at build time via -ldflags "-X main.Version=...".
// See versions.json at the repo root for the source of truth.
var Version = "dev"

// resolveHostUUID returns the stable per-host UUID node-info reports. An
// explicit --node-id (which the broker passes as its own already-resolved
// b.nodeID) wins verbatim, so node-info reports exactly the identity the rest of
// the fleet keys on — even when the broker runs on a custom --cluster-dir data
// root while node-info is spawned plaintext with no cluster-dir of its own.
// Standalone (no --node-id) it resolves the shared local identity
// itself, preferring the --cluster-dir parent when set.
func resolveHostUUID(nodeID, clusterDir string) string {
	if nodeID != "" {
		return nodeID
	}
	base := ""
	if clusterDir != "" {
		base = filepath.Dir(clusterDir)
	}
	return nodeid.Resolve(base)
}

func main() {
	port := flag.Int("port", 14318, "HTTP port to listen on")
	tlsPort := flag.Int("tls-port", 14319, "HTTPS port to listen on (only used when --cert and --key are set)")
	certPath := flag.String("cert", "", "path to TLS server certificate (PEM); enables HTTPS when set together with --key")
	keyPath := flag.String("key", "", "path to TLS server private key (PEM); enables HTTPS when set together with --cert")
	clientCAPath := flag.String("client-ca", "", "path to PEM bundle of CAs trusted to sign client certificates; enables mTLS when set")
	acceptHTTP := flag.Bool("accept-http", false, "keep the plaintext HTTP listener alive even when TLS is enabled (default: HTTPS-only when --cert is set)")
	clusterDir := flag.String("cluster-dir", "", "cluster config dir (node.crt/node.key + trusted/); enables pinned cluster mTLS inventory alongside public HTTP previews on the primary port")
	nodeID := flag.String("node-id", "", "stable per-host UUID to report on /v1/node-info; when empty it is resolved from the local identity store. The broker passes its own resolved node UUID so both agree even on a custom data root")
	showVersion := flag.Bool("version", false, "print version and exit")
	resolveLevel := applog.RegisterFlag(nil, slog.LevelInfo)
	flag.Parse()

	if *showVersion {
		fmt.Println(Version)
		os.Exit(0)
	}

	applog.Init("nvpair-node-info", resolveLevel())

	// This node's stable per-host UUID (same source as the scanner's uuid= and
	// the cluster principal) so /v1/node-info can report it. A manual node's
	// prober reads it here to key the node by its permanent identity rather than
	// the address it was added under.
	hostUUID := resolveHostUUID(*nodeID, *clusterDir)

	// One primary port carries public display previews and pinned cluster mTLS
	// inventory. Membership changes update the authenticated personality in place;
	// the public preview is not a service authority in any membership state.
	// Without --cluster-dir, standalone BYO TLS and HTTP flags remain available
	// for display clients but cannot establish a verified PAIR peer.
	mesh := clustertrust.Open(*clusterDir)
	clusterGated := *clusterDir != ""

	tlsOpts := tlsOptions{
		CertPath:     *certPath,
		KeyPath:      *keyPath,
		ClientCAPath: *clientCAPath,
	}
	if err := tlsOpts.validate(); err != nil {
		log.Fatalf("invalid TLS configuration: %v", err)
	}

	// httpEnabled: when no cert is configured the only listener the
	// service has *is* HTTP, so the flag is meaningless and we don't
	// pay attention to it. With TLS on, --accept-http opts into
	// keeping the legacy port alive alongside HTTPS for clients that
	// haven't migrated.
	httpEnabled := !tlsOpts.Enabled() || *acceptHTTP
	if clusterGated {
		// The split listener owns *port for both personalities. Public display
		// reads remain available; services authenticate the TLS personality.
		if tlsOpts.Enabled() {
			log.Print("--cluster-dir set: ignoring --cert/--key (cluster mTLS takes precedence)")
		}
		httpEnabled = false
	}

	gpus := detectGPUs()
	log.Printf("detected %d GPU(s)", len(gpus))
	for i, g := range gpus {
		if g.VRAMBytes != nil {
			log.Printf("  GPU %d: %s (%d MiB, %s)", i, g.Name, *g.VRAMBytes/(1024*1024), g.MemoryKind)
		} else {
			log.Printf("  GPU %d: %s", i, g.Name)
		}
	}

	cpu := detectCPU()
	if cpu != nil {
		log.Printf("detected CPU: %s (%d cores)", cpu.Name, cpu.Cores)
	} else {
		log.Print("CPU detection returned no info")
	}

	memTotal := detectMemoryTotal()
	if memTotal > 0 {
		log.Printf("detected memory: %d MiB total", memTotal/(1024*1024))
	} else {
		log.Print("memory total detection returned no info")
	}

	collector := startStatsCollector()
	defer collector.Stop()
	powerMonitor := startPowerSourceMonitor()

	// Membership has one source per deployment: the live mesh with a cluster
	// directory, or the owning parent's explicit value without one.
	identity := &clusterIdentity{}
	clusterPrincipal := func() *string {
		if !clusterGated {
			uuid, told := identity.get()
			if !told {
				return nil
			}
			return &uuid
		}
		principal := ""
		if mesh.Clustered() {
			principal = mesh.NodeUUID()
		}
		return &principal
	}

	metadata := &peerMetadata{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/node-info", nodeInfoHandler(mesh, func(r *http.Request, verified bool) []byte {
		var snap statsSnapshot
		intent := effectivePollIntent(r, powerMonitor.OnBattery())
		switch intent {
		case PollIntentBackground:
			snap = collector.PeekSnapshot()
		case PollIntentScheduling:
			snap = collector.SnapshotScheduling()
		default: // PollIntentForeground
			snap = collector.Snapshot()
		}
		resp := buildResponseStructAt(gpus, cpu, memTotal, snap, hostUUID, clusterPrincipal(), time.Now())
		metadata.decorateResponse(&resp, hostUUID, verified)
		body, _ := json.Marshal(resp)
		return body
	}))

	// Listener layout (set up below depending on flags). Exactly one of the two
	// blocks that own *port runs:
	//   * With --cluster-dir: one cluster-gated listener on *port (default
	//     14318) carrying both personalities behind a first-byte split. Which
	//     callers it admits follows live cluster membership.
	//   * Otherwise: httpServer on *port when httpEnabled, and, with
	//     --cert/--key, tlsServer on *tlsPort (default 14319) — a separate port
	//     so clients can be migrated independently.
	// At least one listener is always running (the flag validation above
	// guarantees we don't end up with none: --accept-http only matters when TLS
	// is on, and the default with no TLS keeps HTTP on).
	var httpServer, tlsServer *http.Server
	// split is the first-byte dispatcher behind the cluster-gated listener; it is
	// closed on shutdown so both sub-listeners unwind.
	var split *splitlisten.Splitter

	// Every listener feeds the same observer: which local address a peer reached
	// is evidence regardless of which personality served the request.
	observer := newAddressObserver()

	if httpEnabled {
		listener, err := listen.TCP(fmt.Sprintf(":%d", *port))
		if err != nil {
			log.Fatalf("failed to listen on port %d: %v", *port, err)
		}
		httpServer = &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
			ConnState:         observer.connState,
		}
		go func() {
			log.Printf("HTTP server listening on :%d", *port)
			if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
				log.Fatalf("HTTP server error: %v", err)
			}
		}()
	}

	// The cluster-gated listener takes over the *primary* node-info port (*port)
	// rather than the separate *tlsPort. That deliberately avoids colliding with
	// nvpair-errors, which the broker also spawns on :14319 — node-info's default
	// --tls-port. The BYO --cert path keeps its own *tlsPort so a plaintext and a
	// TLS listener can coexist there.
	if clusterGated {
		base, err := listen.TCP(fmt.Sprintf(":%d", *port))
		if err != nil {
			log.Fatalf("failed to listen on port %d: %v", *port, err)
		}
		split = splitlisten.New(base)
		tlsServer = &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
			ConnState:         observer.connState,
			IdleTimeout:       clustertrust.PeerListenerIdleTimeout,
		}
		// The cluster leaf is resolved per handshake from the live mesh, so a
		// non-member presents none and the handshake is refused. The plaintext
		// sub-listener carries display-only previews in every membership state.
		serve := func(l net.Listener) {
			if err := tlsServer.Serve(l); err != nil && err != http.ErrServerClosed && err != net.ErrClosed {
				log.Fatalf("node-info server error: %v", err)
			}
		}
		log.Printf("node-info listening on :%d (cluster-gated; clustered=%v)", *port, mesh.Clustered())
		go serve(tls.NewListener(split.TLS(), mesh.ServerTLSConfig()))
		go serve(split.Plain())
	} else if tlsOpts.Enabled() {
		tlsCfg, err := buildTLSConfig(tlsOpts)
		if err != nil {
			log.Fatalf("failed to build TLS config: %v", err)
		}
		mode := "TLS"
		if tlsOpts.MutualAuth() {
			mode = "mTLS"
		}
		listener, err := listen.TCP(fmt.Sprintf(":%d", *tlsPort))
		if err != nil {
			log.Fatalf("failed to listen on TLS port %d: %v", *tlsPort, err)
		}
		tlsServer = &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
			TLSConfig:         tlsCfg,
			ConnState:         observer.connState,
		}
		go func() {
			log.Printf("HTTPS server listening on :%d (%s)", *tlsPort, mode)
			// Cert/key are already in TLSConfig.Certificates, so the empty
			// strings tell ServeTLS to use those rather than re-reading files.
			if err := tlsServer.ServeTLS(listener, "", ""); err != nil && err != http.ErrServerClosed {
				log.Fatalf("HTTPS server error: %v", err)
			}
		}()
	}

	// Discovery consolidation: node-info no longer advertises its own
	// _nvpair-node-info mDNS record. It's discovered through the node-scanner
	// daemon's single _nvpair-node record (the broker registers this node's ni=
	// port) and enriched over plain HTTP at that port. node-info is now a
	// headless inventory server — the identity/address (uuid=/ip=) it used to
	// stamp is carried by the daemon for the whole node.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Keep membership converging on its own when cluster-gated. Every other gate
	// here is refreshed by the request handler, but the TLS personality is chosen
	// during the handshake — which happens BEFORE any handler runs — so without an
	// independent watch a node that joined while this process ran could not present
	// a leaf until some plaintext caller happened to arrive and refresh membership
	// as a side effect. That would make the cluster surface unreachable exactly
	// when it is supposed to take over.
	if clusterGated {
		go mesh.Watch(ctx, nil)
	}

	log.Printf("serving /v1/node-info on port %d (discovered via the node-scanner daemon)", *port)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case sig := <-sigCh:
			log.Printf("received %s, shutting down", sig)
			cancel()
		case <-ctx.Done():
		}
	}()

	// One writer for both directions of stdout traffic: request responses and the
	// observed-address reports below share its lock so their frames never
	// interleave.
	notifier := applog.NewNotifier(os.Stdout)
	go observer.reportLoop(ctx.Done(), notifier)

	go applog.StdinRPC(notifier, func(msg applog.StdinMessage) {
		handleClusterIdentity(msg, identity)
		metadata.handle(msg, hostUUID)
		handleDemand(msg, collector)
	}, func() {
		log.Print("stdin closed, shutting down")
		cancel()
	})

	<-ctx.Done()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutdownCancel()
	if httpServer != nil {
		httpServer.Shutdown(shutdownCtx)
	}
	if tlsServer != nil {
		tlsServer.Shutdown(shutdownCtx)
	}
	if split != nil {
		_ = split.Close()
	}

	log.Print("shutdown complete")
}
