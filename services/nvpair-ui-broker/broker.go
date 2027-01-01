// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	"nvpair-shared/enginenative"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/errors"
	"nvpair-shared/inferencemetrics"
	"nvpair-shared/jsonrpc"
	"nvpair-shared/nodeid"
	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"

	"nvpair-ui-broker/nodemetrics"
	"nvpair-ui-broker/relay"
	"nvpair-ui-broker/workloadstore"
)

// Version is stamped at build time via -ldflags "-X main.Version=...".
// See versions.json at the repo root for the source of truth.
var Version = "dev"

const restoreEnabledEnginesMethod = "engine:restore-enabled"
const prepareEngineShutdownMethod = "engine:prepare-shutdown"

// Acceptance and transfer lifetimes are separate: engine-manager accepts within
// 5s, this relay waits 10s, desktop 15s. Pull: 30m plus CLI stop < 31m < 32m.
const engineCancelRelayTimeout = 10 * time.Second
const enginePullRelayTimeout = 31 * time.Minute

// ReadyParams is the payload of the "app:ready" notification the broker
// emits on every new connection (or once at startup in stdio mode).
// The method name uses the external schema's app: namespace; the
// payload itself remains a single version field.
type ReadyParams struct {
	Version string `json:"version"`
}

// PingResult is the response to the "ping" request. uptime_ms is included
// so callers can sanity-check they're talking to a freshly started broker
// (vs. one that's been running for hours and may be holding stale state
// once we add real state).
type PingResult struct {
	Pong     bool   `json:"pong"`
	Version  string `json:"version"`
	UptimeMS int64  `json:"uptime_ms"`
}

// VersionResult is the response to the "version" request.
type VersionResult struct {
	Version string `json:"version"`
}

// AvailableNode is the per-node wire format used both as the array
// element of the discovery:get-nodes response and as each element of
// the discovery:nodes-changed notification payload. It is intentionally
// narrower than the rich EnrichedNode the broker holds internally —
// only the fields the external schema requires. JSON keys are
// camelCase here because the external consumer's schema demands it;
// the rest of the NVPAIR codebase uses snake_case, so this is the
// deliberate camelCase island at the broker's outer boundary.
type AvailableNode struct {
	PeerRecordID         string `json:"peerRecordId,omitempty"`
	IdentityVerification string `json:"identityVerification,omitempty"`
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	// HostUUID is the node's stable per-host identity (the daemon's uuid= TXT).
	// It is invariant across a PC rename and unique per physical machine, so it
	// is the key clients should dedup/track nodes by; id/name stay the hostname
	// for display. Two machines sharing a hostname are distinct by HostUUID. It
	// is the same value the cluster surface exposes as nodeUuid.
	// Omitted for manual nodes, which carry no UUID and are keyed by id.
	HostUUID  string `json:"hostUuid,omitempty"`
	IPAddress string `json:"ipAddress"`
	// IPAddresses is every address this node published, in its own ranked order
	// with IPAddress first. A multi-homed node has no single address every peer
	// can reach — a direct-connect link is reachable only from the machine on its
	// far end — so a client that must connect walks this list rather than
	// treating IPAddress as the only answer. Omitted when the node published one
	// address, where it would only repeat IPAddress.
	IPAddresses []string `json:"ipAddresses,omitempty"`
	Port        int      `json:"port"`
	LastSeen    int64    `json:"lastSeen"`
	// Trusted is the additive annotation: whether this node is a paired
	// cluster peer (we hold a pin for its cluster-uuid). Populated from the
	// promoted daemon's directory; false for legacy/non-cluster entries.
	Trusted bool `json:"trusted"`
	// Clustered reports whether this node belongs to some cluster (it advertises
	// a cluster-uuid), independent of whether we are paired with it. A client
	// uses it to suppress an invite that an already-clustered peer would reject.
	Clustered bool `json:"clustered,omitempty"`
	// Models is the node's advertised model list, enriched by the daemon from the
	// peer's engine-manager /v1/models endpoint (models-http). Omitted when the
	// node advertises no engines or none are running.
	Models []string `json:"models,omitempty"`
	// ModelsByEngine attributes Models to the engine that serves each model,
	// keyed by engine-manager engine name (e.g. "ollama", "lmstudio"). Additive:
	// Models stays the flat de-duplicated union for consumers that only need the
	// node-level set; this is the per-engine breakdown a consumer needs to show a
	// remote node's models under the correct engine (the UI's engine card).
	// Omitted when no engine reports models.
	ModelsByEngine map[string][]string `json:"modelsByEngine,omitempty"`
	// LoadedByEngine names the models currently resident in memory per engine
	// (normally a subset of ModelsByEngine), enriched by the daemon from the
	// peer's engine-manager /v1/models loadedByEngine field. Lets a per-engine
	// consumer show which of a remote node's models are loaded. Omitted
	// when no engine reports loaded state.
	LoadedByEngine         map[string][]string                  `json:"loadedByEngine,omitempty"`
	DownloadedByEngine     map[string][]noderec.DownloadedModel `json:"downloadedByEngine,omitempty"`
	DownloadErrorsByEngine map[string]string                    `json:"downloadErrorsByEngine,omitempty"`
	// EngineNative is the engine's own report of itself: the counters, the
	// rates and the models it lists as active, as the engine published them.
	// Enriched by the daemon from the node's engine-manager
	// /v1/engine-stats.
	//
	// It is the engine's own account of its work, which includes traffic PAIR
	// did not route, so a consumer must show it separately from PAIR's own
	// numbers and never add the two together. Omitted when the node never
	// produced a view: its engine publishes no admin API, or it could not be
	// reached. A node whose fetch failed keeps the view it had.
	//
	// observedAt is when the reading was taken, and it advances on every
	// sweep: a consumer computes staleness as now - observedAt.
	EngineNative *enginenative.Stats `json:"engineNative,omitempty"`
	// App reports the verified peer's desktop version and update state. It is display only.
	App *noderec.AppInfo `json:"app,omitempty"`
	// AppUnreported is set only for a currently authorized remote peer without App.
	AppUnreported bool `json:"appUnreported,omitempty"`
}

// GetNodesResult is the response to "discovery:get-nodes". Wrapped in an
// object (rather than a bare array) so we can add summary fields later
// without breaking clients. The notification payload uses a bare array
// instead — see emitNodesChanged.
type GetNodesResult struct {
	Nodes []AvailableNode `json:"nodes"`
}

// SubscriptionResult is the ack returned by both "discovery:subscribe"
// and "discovery:unsubscribe". It echoes the resulting subscription
// state so a caller can confirm the broker's view without tracking it
// locally. Both methods are idempotent: re-subscribing or
// re-unsubscribing returns the same state and never errors.
type SubscriptionResult struct {
	Subscribed bool `json:"subscribed"`
}

// ProxyStatusResult is the response to "proxy:get-status". Ready is false
// (and Port 0) until the supervised ollama-proxy has emitted its "ready"
// notification — or always, if no proxy is being supervised. Clients poll
// this to learn where the local proxy is listening, since the proxy is
// optional and comes up asynchronously after app:ready.
type ProxyStatusResult struct {
	Ready bool `json:"ready"`
	Port  int  `json:"port"`
	// Cumulative routing totals for this engine's local proxy, computed by the
	// proxy (nvpair-shared/routingmetrics) and mirrored here. They back
	// metrics:get-routing, so no client accumulates routing counters again.
	Requests          uint64 `json:"requests"`
	CacheAffinityHits uint64 `json:"cache_affinity_hits"`
}

// Broker holds per-session state. A new Broker is constructed for every
// client connection in listen mode so future per-session caches (auth
// tokens, watched-resource cursors, etc.) don't bleed across clients.
type Broker struct {
	downloadMu       sync.Mutex
	downloadSerial   uint64
	downloadInstance *downloadInstance
	downloads        map[string]brokerDownload
	// Applies serialize end to end. The journal lock is released during engine
	// restart so unrelated settings reads remain responsive. Port-op comes
	// first; see portoperation.go for the complete lock/callback discipline.
	portOperations            sync.Map             // engine -> *enginePortOperation; see portoperation.go
	engineRefreshWakes        sync.Map             // loop name -> chan struct{}; notifications never block worker readers
	engineProjectionWorker    *rpcWorker           // guarded by engineConfigMu; queued/delivered projection target
	settingsPublication       *settingsPublication // guarded by engineConfigMu; full snapshots coalesce
	settingsPublishing        bool                 // guarded by engineConfigMu
	settingsApplyWorkDeadline atomic.Int64         // shared by journal reads while Apply owns settingsApplyMu
	settingsApplyMu           sync.Mutex
	engineConfigMu            sync.Mutex
	managedJournalOperations  map[string]*managedJournalOperation // guarded by settingsRelayMu
	engineSettingsEpoch       string
	engineSettings            map[string]*engineSettingsRecord
	engineSettingsGen         map[string]uint64  // per-engine cache change counter, guarded by engineConfigMu
	settingsRecoveryBlocked   map[string]bool    // guarded by engineConfigMu
	settingsManagedBlocked    map[string]bool    // separate from read, configure and bind blocks; guarded by engineConfigMu
	settingsManagedSeen       map[string]bool    // for an initial restore exclusion racing resolution; guarded by engineConfigMu
	managedRecoveryActive     map[string]bool    // guarded by engineConfigMu
	managedHandoffWork        sync.WaitGroup     // recovery work joined after both settings refresh loops exit
	stopping                  <-chan struct{}    // closed at shutdown; set by Serve
	settingsReadBlocked       map[string]bool    // blocked only by a failed read; guarded by engineConfigMu
	savedPortMigrationPending atomic.Uint32      // pending per-engine bits; read within admission without a lock
	savedPortCheckActive      map[string]bool    // guarded by engineConfigMu
	restoreLeftOut            map[string]bool    // left out of the restore at start by a failed read; guarded by engineConfigMu
	testBeforeBackendPush     func(healthy bool) // test barrier between a push decision and the push
	testBeforeManagedHandoff  func(string)       // test barrier before acquiring the port operation
	settingsJournalHook       atomic.Pointer[settingsJournalHook]
	appUpdates                appUpdates
	updateRuns                updateRuns
	settingsRelayMu           sync.Mutex
	settingsCancels           map[string]context.CancelFunc
	settingsUpdates           int // entries of settingsCancels that are update waits
	// settingsChanges counts applies from entry until their deferred work ends.
	settingsChanges          atomic.Int32
	activeSettings           map[string]activeSettingsOperation
	settingsStartGrants      map[string]string // guarded by settingsRelayMu
	ollamaExplicitSettings   atomic.Bool
	lmstudioExplicitSettings atomic.Bool
	omlxExplicitSettings     atomic.Bool
	llamacppExplicitSettings atomic.Bool
	workerStatusMu           sync.Mutex
	workerEntries            []*workerEntry
	workerHealthInterval     time.Duration
	codec                    *Codec
	closeTransport           func() error
	cancel                   context.CancelFunc
	startedAt                time.Time
	// heartbeatInterval is the period runHeartbeat ticks at. Injected so tests
	// can drive the stream without waiting out jsonrpc.HeartbeatInterval;
	// NewBroker defaults it, and heartbeatEvery() falls back again if unset.
	heartbeatInterval time.Duration
	nodeID            string
	scannerPath       string
	nodeInfoPath      string
	proxyPath         string
	lmstudioProxyPath string
	omlxProxyPath     string
	llamacppProxyPath string
	workloadMgrPath   string
	errorsPath        string
	engineMgrPath     string
	manualNodesPath   string
	// manualNodesConfigPath is the durable manual-node list the broker owns.
	manualNodesConfigPath string
	settingsPath          string
	clusterMgrPath        string
	schedulerPath         string
	clusterDir            string
	dockerRunner          dockerRunner
	telemetryConfigMu     sync.Mutex
	telemetryReconcileMu  sync.Mutex
	telemetryDesired      telemetryDesiredConfig
	telemetryGeneration   uint64
	telemetryApplications [4]telemetryApplication
	telemetryMu           sync.Mutex
	telemetryStarting     atomic.Bool
	telemetryCancelStart  context.CancelFunc
	dialTimeout           func(network, address string, timeout time.Duration) (net.Conn, error)
	mesh                  *clustertrust.Mesh
	// Managed-port state is prepared before proxy startup and read by the proxy
	// supervisor/reader goroutines. Ollama commits its pending backend move after
	// its proxy reserves :11434; LM Studio moves through engine-manager first,
	// then releases its gate after the proxy owns :1234 and has its backend.
	managedOllamaFacade  atomic.Bool
	managedOllamaBackend atomic.Int32
	ollamaMoveInFlight   atomic.Bool
	// Set when a move was given up and the engine port is not known.
	ollamaBackendUnconfirmed atomic.Bool
	ollamaBackendPort        atomic.Int32
	ollamaProxyStartupPort   atomic.Int32
	// ollamaHostAlias is one synchronized snapshot because engine-manager and
	// proxy supervisors can respawn while startup is still committing (or
	// rolling back) the inherited, local-http OLLAMA_HOST alias.
	ollamaHostAliasMu                sync.RWMutex
	ollamaHostAlias                  ollamaHostAlias
	ollamaProxyGeneration            uint64 // guarded by ollamaHostAliasMu
	ollamaHostAliasSyncMu            sync.Mutex
	ollamaHostAliasErrorMu           sync.Mutex
	ollamaHostAliasError             *errors.ServiceError
	ollamaPortReady                  chan struct{}
	ollamaPortReadyOnce              sync.Once
	managedLMStudioFacade            atomic.Bool
	lmstudioBackendPort              atomic.Int32
	lmstudioProxyStartupPort         atomic.Int32
	lmstudioProxyGeneration          atomic.Uint64
	lmstudioProxyPublishedGeneration atomic.Uint64
	lmstudioPortReady                chan struct{}
	lmstudioPortReadyOnce            sync.Once
	lmstudioReadyMu                  sync.Mutex
	omlxProxyStartupPort             atomic.Int32
	llamacppProxyStartupPort         atomic.Int32
	omlxProxyGeneration              atomic.Uint64
	llamacppProxyGeneration          atomic.Uint64
	omlxProxyPublishedGeneration     atomic.Uint64
	llamacppProxyPublishedGeneration atomic.Uint64
	store                            *discoveryStore
	telemetry                        *telemetryCache
	// relayDir is the discovery directory, fed by the promoted daemon's
	// discovery:node-* stream. It runs alongside the legacy store during the
	// migration; the client-facing get-nodes/subscribe path moves onto it at the
	// flag-day cutover.
	relayDir *relay.Directory
	// regCache holds this node's service registrations. The broker owns
	// registration for the workers it spawns (it knows their ports; transport is
	// policy-derived), relaying the set to the daemon and replaying it whenever
	// the daemon (re)starts.
	regCache *relay.RegistrationCache

	// The desktop app's display-only record, retained across node-info spawns.
	// Published records are immutable; writers replace the pointer.
	appInfoMu sync.Mutex
	appInfo   *noderec.AppInfo

	// workersMu guards the supervised worker handles below. They are no
	// longer assigned once in Serve and then treated as read-only: each
	// worker's supervisor swaps its handle on a restart (on the monitor
	// goroutine) while request handlers and the log-level fan-out read
	// them (on the read-loop / reader goroutines). Every access therefore
	// goes through the get*/set* helpers under this lock.
	workersMu                  sync.Mutex
	scannerInventoryGeneration atomic.Uint64
	manualInventoryGeneration  atomic.Uint64
	manualCallbackMu           sync.Mutex
	scanner                    *scannerProcess
	nodeInfo                   *nodeInfoProcess
	proxy                      *proxyProcess
	lmstudioProxy              *proxyProcess
	omlxProxy                  *proxyProcess
	llamacppProxy              *proxyProcess
	workloadMgr                *workloadManagerProcess
	errorsProc                 *errorsProcess
	engineMgr                  *rpcWorker
	engineRestoreGeneration    uint64          // guarded by workersMu
	engineRestoreClaims        map[string]bool // guarded by workersMu
	manualNodes                *rpcWorker
	settings                   *rpcWorker
	clusterMgr                 *clusterManagerProcess
	scheduler                  *rpcWorker

	// Per-worker supervisors own the (re)spawn + crash-detect + restart
	// lifecycle of each worker. nil when the worker's binary wasn't resolved
	// (or its first spawn failed).
	scannerSup       *supervisor
	nodeInfoSup      *supervisor
	proxySup         *supervisor
	lmstudioProxySup *supervisor
	omlxProxySup     *supervisor
	llamacppProxySup *supervisor
	workloadMgrSup   *supervisor
	errorsSup        *supervisor
	engineMgrSup     *supervisor
	manualNodesSup   *supervisor
	settingsSup      *supervisor
	clusterMgrSup    *supervisor
	schedulerSup     *supervisor

	// subMu guards subscribed. The discovery:nodes-changed stream is
	// opt-in: emitNodesChanged (called on the scanner-event goroutine)
	// reads this flag while the discovery:subscribe / discovery:unsubscribe
	// handlers (called on the read-loop goroutine) flip it, so the two
	// goroutines need a lock between them.
	subMu      sync.Mutex
	subscribed bool

	// proxyMu guards proxySubscribed, lmstudioProxySubscribed, and
	// omlxProxySubscribed. The proxy:<event> / lmstudio-proxy:<event> /
	// omlx-proxy:<event> streams are opt-in like discovery's: the
	// forward*Notification hooks (on each proxy's reader goroutine) read the
	// flags while the *:subscribe / *:unsubscribe handlers (on the read-loop
	// goroutine) flip them.
	proxyMu                 sync.Mutex
	proxySubscribed         bool
	lmstudioProxySubscribed bool
	omlxProxySubscribed     bool
	llamacppProxySubscribed bool

	// workloadsMu guards workloadsSubscribed. The workloads:* stream is
	// opt-in too: emitWorkloadEvent (called on the proxy reader goroutine
	// for local echoes and on the workload-manager reader goroutine for
	// peer-origin relays) reads the flag while the workloads:subscribe /
	// workloads:unsubscribe handlers (on the read-loop goroutine) flip it.
	workloadsMu         sync.Mutex
	workloadsSubscribed bool

	// workloadEmitMu serializes the apply→fan→notify sequence in
	// emitWorkloadEvent so the client-visible order matches the order events
	// are applied to the store, even when the node-loss sweep (a separate
	// goroutine) races a relayed event for the same workload. It also covers
	// the demand re-assertion on a polling worker's spawn, so that read/Store/
	// push cannot overwrite a concurrent transition.
	workloadEmitMu sync.Mutex

	// liveProgress is the broker's map of live job views: the merged
	// in-flight numbers of every job this node knows about, from the local
	// proxy's frames and from the frames a peer relayed. It is separate
	// from the workload catalog on purpose: a progress frame is a snapshot
	// of a running request, not a state transition, so it never changes a
	// job's state and never outlives the job's terminal event.
	liveProgress *liveProgressIndex
	// liveMu guards the lazy creation of liveProgress. The map is created
	// on first use, so a Broker assembled without one still works.
	liveMu sync.Mutex

	// workloads is the broker's authoritative index of cluster workloads
	// (current + historic), keyed by (originatedFrom, id). It applies an
	// order-independent, monotonic merge so a stale/out-of-order event can't
	// resurrect a finished workload, and it backs the node-loss sweep
	// (failWorkloadsForNode). Written from the proxy / workload-manager reader
	// goroutines (via emitWorkloadEvent) and the scanner-event goroutine (via
	// failWorkloadsForNode); it is internally synchronized.
	workloads       *workloadstore.Store
	lastLocalDemand atomic.Bool
	// lastSchedulingDemand is the last demand value pushed to the scanner and
	// manual-nodes, so a workload heartbeat that changes nothing does not re-push.
	// Separate from lastLocalDemand because the two describe different scopes:
	// local execution raises THIS node to interactive sampling, while scheduling
	// demand covers work anywhere or competing scheduler destinations and raises
	// every node to the scheduling cadence.
	// Lock order: workloadEmitMu -> schedulingDemandMu -> schedulerFeedMu.
	schedulingDemandMu   sync.Mutex
	lastSchedulingDemand atomic.Bool

	// nodeMetrics is the per-node inference-metrics accumulator. It is fed
	// from the workload-ingest path — the terminal workload event carries
	// the engine's measurement and names the node that served the job — and
	// read by the metrics: RPC surface. It is in-memory and starts empty on
	// every broker start, so its totals are "since this broker started".
	// The surface that serves it — the ingest, the snapshot and the push —
	// lives in node_metrics.go.
	nodeMetrics *nodemetrics.Store

	// metricsMu guards metricsSubscribed and metricsDirty. The
	// metrics:node-metrics stream is opt-in like workloads': the push loop
	// (its own goroutine) reads the flags while the metrics:subscribe /
	// metrics:unsubscribe handlers (on the read-loop goroutine) flip them.
	metricsMu         sync.Mutex
	metricsSubscribed bool
	// metricsDirty marks the snapshot as changed since the last push, so a
	// burst of completions coalesces into a single push.
	metricsDirty  bool
	metricsWake   chan struct{}
	metricsExpiry time.Time // earliest change to rates in the last snapshot

	// nodeMetricsPushInterval is the minimum spacing between pushes. It
	// is a field so a test can drive the coalescing without waiting out a
	// second; NewBroker defaults it to nodeMetricsPushIntervalDefault.
	nodeMetricsPushInterval time.Duration

	// engineMu guards the opt-in engine subscription and serializes the
	// inspection source lifecycle with client queue admission.
	engineMu         sync.Mutex
	engineSubscribed bool
	inspection       inspectionSlot

	// engineRelayMu guards engineRelaySubID, the relay-directory subscription
	// id for engine-manager's ec peer set (its upward discovery:subscribe). A
	// (re)subscribe replaces the prior registration; worker exit clears it.
	engineRelayMu    sync.Mutex
	engineRelaySubID int

	// manualMu guards manualNodeKeys, mapping each manual node's id to the
	// discovery-store key it currently occupies — its real hostUuid once
	// node-info reports one, else its manual id until then. Tracked
	// per manual id so the broker can (a) re-key the store entry when a manual
	// node's node-info first reveals its stable UUID, and (b) evict the right
	// key on removal or a manual-nodes crash — since the store key is no longer
	// the manual id once the UUID is known. Several manual aliases (distinct
	// names/addresses for one machine) can map to the same key; the store/proxy
	// manual claim is dropped only once the last alias for a key is gone, and
	// when an alias that a key was currently projecting from leaves, a surviving
	// alias is reprojected from manualNodeStatuses (its last-seen payload) so the
	// removed alias's address/models don't linger (the survivor's own periodic
	// probe emits no update while its status is unchanged).
	manualMu                 sync.Mutex
	manualNodeKeys           map[string]string
	manualNodeStatuses       map[string]manualNodeStatusEntry
	manualWorkloadLosses     map[string]*manualWorkloadLoss // by peer UUID; guarded by manualMu
	beforeManualClaimRemoval func()                         // optional barrier at the scanner/manual handoff
	manualLossStopped        bool                           // guarded by manualMu
	manualLossWork           sync.WaitGroup
	manualPersistMu          sync.Mutex
	manualMutationMu         sync.Mutex
	manualCleanupMu          sync.Mutex
	manualPendingRemoval     *pendingManualRemoval
	manualRemovedAdmissions  map[string]uint64
	// manualMutationTail is closed when the most recently queued manual-node
	// mutation finishes. Each node/add or node/remove waits for the one before
	// it, so mutations apply in the order clients sent them without blocking
	// the request loop. Guarded by manualMutationQueueMu.
	manualMutationQueueMu sync.Mutex
	manualMutationTail    chan struct{}

	// schedMu guards each engine's cached priority and generation. Per-engine
	// delivery locks serialize asynchronous node/set-priority calls; a stale
	// generation is skipped before it can overwrite a newer proxy order.
	schedMu            sync.Mutex
	lastPriority       map[string]schedulerwire.Priority
	priorityGeneration map[string]uint64
	priorityApplyMu    map[string]*sync.Mutex

	// schedulerFeedMu serializes scheduler initialization with live discovery
	// and workload fanout. A restarted scheduler receives its active workload
	// baseline before its discovery baseline, then only newer live events.
	schedulerFeedMu sync.Mutex
	// Sorted IDs from the last successful discovery push, under schedulerFeedMu.
	schedulerNodeIDs []string
}

// workerPaths bundles the resolved binary paths for every worker the
// broker can supervise. Carrying them as a struct keeps NewBroker's
// signature stable as more workers are adopted. The scanner path is
// required; every other field is optional (an empty string means the
// broker won't spawn that worker because its binary couldn't be resolved).
type workerPaths struct {
	workerHealthInterval time.Duration
	scanner              string
	nodeInfo             string
	proxy                string
	lmstudioProxy        string
	omlxProxy            string
	llamacppProxy        string
	workloadMgr          string
	errors               string
	engineMgr            string
	manualNodes          string
	settings             string
	clusterMgr           string
	scheduler            string
	// clusterDir is the cluster-manager config dir (node.crt/node.key +
	// trusted/). Threaded to every worker that does cluster-scoped inter-node
	// mTLS so they serve/dial pinned peers once this node joins a cluster.
	clusterDir string
	// closeTransport closes the client connection that backs codec. Serve uses it
	// during shutdown to unblock a heartbeat write that is stuck in the codec's
	// writer while the client is no longer reading.
	closeTransport func() error
}

// NewBroker constructs a per-session broker. paths.scanner is required —
// the scanner is the broker's core worker. Every other path is optional:
// an empty string means the broker won't spawn that worker (e.g. the
// binary couldn't be resolved). Without node-info the broker runs without
// local node advertisement; without the proxy, no local Ollama reverse
// proxy; without the workload-manager, no cluster workload relay; without
// nvpair-errors, the service-error pipeline is disabled (producers' errors
// are dropped, as before); without the cluster-manager, no cluster pairing
// and membership (cluster:* / nodes:*). Discovery still works in every case.
func NewBroker(codec *Codec, paths workerPaths) *Broker {
	// Resolve the local node id once, as the stable per-host UUID (the same
	// value the node-scanner advertises as hostUuid and the cluster-manager
	// uses as nodeUuid). It's stamped onto every local-origin workload
	// (originatedFrom) and every local error (nodeId) so the whole cluster keys
	// this node by an identity that survives a PC rename — hostname is display
	// only. The same value is passed to nvpair-errors via --node-id so
	// its localNodeID stays in lockstep with what the broker stamps.
	nodeID := resolveLocalNodeID(paths.clusterDir)
	b := &Broker{
		workerHealthInterval:    paths.workerHealthInterval,
		codec:                   codec,
		closeTransport:          paths.closeTransport,
		startedAt:               time.Now(),
		heartbeatInterval:       jsonrpc.HeartbeatInterval,
		nodeID:                  nodeID,
		scannerPath:             paths.scanner,
		nodeInfoPath:            paths.nodeInfo,
		proxyPath:               paths.proxy,
		lmstudioProxyPath:       paths.lmstudioProxy,
		omlxProxyPath:           paths.omlxProxy,
		llamacppProxyPath:       paths.llamacppProxy,
		workloadMgrPath:         paths.workloadMgr,
		errorsPath:              paths.errors,
		engineMgrPath:           paths.engineMgr,
		manualNodesPath:         paths.manualNodes,
		manualNodesConfigPath:   defaultManualNodesConfigPath(),
		settingsPath:            paths.settings,
		clusterMgrPath:          paths.clusterMgr,
		schedulerPath:           paths.scheduler,
		clusterDir:              paths.clusterDir,
		mesh:                    clustertrust.Open(paths.clusterDir),
		store:                   newDiscoveryStore(),
		telemetry:               newTelemetryCache(),
		relayDir:                relay.NewDirectory(),
		regCache:                relay.NewRegistrationCache(),
		manualNodeKeys:          make(map[string]string),
		manualNodeStatuses:      make(map[string]manualNodeStatusEntry),
		workloads:               workloadstore.New(),
		liveProgress:            newLiveProgressIndex(liveProgressCapacity),
		nodeMetrics:             nodemetrics.NewStore(nodeMetricsWindow),
		metricsWake:             make(chan struct{}, 1),
		nodeMetricsPushInterval: nodeMetricsPushIntervalDefault,
		ollamaPortReady:         make(chan struct{}),
		lmstudioPortReady:       make(chan struct{}),
	}
	b.initSavedPortMigration()
	b.relayDir.Authorize = b.authorizedDirectoryNode
	b.initWorkerRegistry()
	return b
}

// registerService records a local service in the discovery registration cache
// and relays it to the promoted daemon so it's advertised on this node's
// _nvpair-node record. Idempotent — only a real change is pushed. Broker-local:
// the broker registers on behalf of the workers it spawns.
func (b *Broker) registerService(p noderec.RegisterParams) {
	if b.regCache == nil || !b.regCache.Register(p) {
		return
	}
	if sc := b.getScanner(); sc != nil {
		go sc.pushRegister(p)
	}
	b.pushPeerMetadataToNodeInfo()
}

// unregisterService removes a local service from the cache and the daemon.
func (b *Broker) unregisterService(svc noderec.ServiceKey) {
	if b.regCache == nil || !b.regCache.Unregister(svc) {
		return
	}
	if sc := b.getScanner(); sc != nil {
		go sc.pushUnregister(svc)
	}
	b.pushPeerMetadataToNodeInfo()
}

// get*/set* are the workersMu-guarded accessors for the supervised worker
// handles. A supervisor swaps a handle on the monitor goroutine when it
// restarts a worker, so request handlers and the log-level fan-out must
// read through these rather than touching the fields directly.
func (b *Broker) setScanner(s *scannerProcess) {
	b.workersMu.Lock()
	b.scanner = s
	b.workersMu.Unlock()
}

func (b *Broker) getScanner() *scannerProcess {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.scanner
}

func (b *Broker) setNodeInfo(n *nodeInfoProcess) {
	b.workersMu.Lock()
	b.nodeInfo = n
	b.workersMu.Unlock()
}

func (b *Broker) getNodeInfo() *nodeInfoProcess {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.nodeInfo
}

func (b *Broker) setProxy(p *proxyProcess) {
	b.workersMu.Lock()
	b.proxy = p
	b.workersMu.Unlock()
	if p == nil {
		b.wakeEngineRefresh("ollama")
	}
}

func (b *Broker) getProxy() *proxyProcess {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.proxy
}

func (b *Broker) setWorkloadMgr(m *workloadManagerProcess) {
	b.workersMu.Lock()
	b.workloadMgr = m
	b.workersMu.Unlock()
}

func (b *Broker) getWorkloadMgr() *workloadManagerProcess {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.workloadMgr
}

func (b *Broker) setErrors(e *errorsProcess) {
	b.workersMu.Lock()
	b.errorsProc = e
	b.workersMu.Unlock()
}

func (b *Broker) getErrors() *errorsProcess {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.errorsProc
}

func (b *Broker) setEngineMgr(w *rpcWorker) {
	if w == nil {
		b.retireInspection(nil)
		b.interruptDownloads()
	}
	b.downloadMu.Lock()
	if w != nil && b.downloadInstance != nil {
		b.downloadInstance.worker = w
	}
	b.downloadMu.Unlock()
	b.workersMu.Lock()
	if b.engineMgr != w {
		b.engineRestoreGeneration++
		b.engineRestoreClaims = nil
	}
	b.engineMgr = w
	b.workersMu.Unlock()
	b.wakeEngineRefresh("")
}

func (b *Broker) getEngineMgr() *rpcWorker {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.engineMgr
}

func (b *Broker) restoreEnabledEngines(w *rpcWorker) {
	b.requestEngineRestore(w, b.recoverEngineSettings())
}

func (b *Broker) requestEngineRestore(w *rpcWorker, excluded []string) {
	b.workersMu.Lock()
	if w == nil || b.engineMgr != w {
		b.workersMu.Unlock()
		return
	}
	generation := b.engineRestoreGeneration
	if b.engineRestoreClaims == nil {
		b.engineRestoreClaims = make(map[string]bool)
	}
	var claimed, skip []string
	for _, engine := range managedSettingsEngines {
		if slices.Contains(excluded, engine) || b.engineRestoreClaims[engine] {
			skip = append(skip, engine)
			continue
		}
		b.engineRestoreClaims[engine] = true
		claimed = append(claimed, engine)
	}
	b.workersMu.Unlock()
	if len(claimed) == 0 && len(excluded) != len(managedSettingsEngines) {
		return
	}
	err := w.Notify(restoreEnabledEnginesMethod, settings.RestoreEnabled{ExcludedEngines: skip})
	if err != nil {
		slog.Warn("failed to request enabled-engine restoration")
	}
	b.engineConfigMu.Lock()
	b.workersMu.Lock()
	if b.engineRestoreGeneration == generation {
		for _, engine := range claimed {
			if err != nil {
				delete(b.engineRestoreClaims, engine)
			} else {
				delete(b.restoreLeftOut, engine)
			}
		}
	}
	b.workersMu.Unlock()
	b.engineConfigMu.Unlock()
}

func (b *Broker) restoreEnabledEnginesAfterPortGate(ctx context.Context) bool {
	if !b.waitForManagedPortOwnership(ctx) || ctx.Err() != nil {
		return false
	}
	excluded := b.recoverEngineSettings()
	b.noteLeftOutOfRestore(excluded)
	b.requestEngineRestore(b.getEngineMgr(), excluded)
	b.migrateSavedPorts(ctx)
	return true
}

func (b *Broker) runEngineAvailabilityAfterPortGates(
	ctx context.Context,
	runOllama func(context.Context),
	runLMStudio func(context.Context),
	runOMLX func(context.Context),
) bool {
	if !b.restoreEnabledEnginesAfterPortGate(ctx) {
		return false
	}
	go runOllama(ctx)
	go runOMLX(ctx)
	runLMStudio(ctx)
	return true
}

func (b *Broker) setManualNodes(w *rpcWorker) {
	b.workersMu.Lock()
	b.manualNodes = w
	b.workersMu.Unlock()
}

func (b *Broker) getManualNodes() *rpcWorker {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.manualNodes
}

func (b *Broker) setSettings(w *rpcWorker) {
	b.telemetryConfigMu.Lock()
	b.workersMu.Lock()
	b.settings = w
	b.workersMu.Unlock()
	// Worker availability does not change the user's last loaded choice.
	// Before any settings snapshot is loaded, desiredTelemetryLocked supplies
	// disabled revision-0 defaults, including while settings is unavailable.
	b.telemetryConfigMu.Unlock()
	if w == nil {
		go b.reconcileTelemetry()
	}
}

func (b *Broker) getSettings() *rpcWorker {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.settings
}

func (b *Broker) setScheduler(w *rpcWorker) {
	b.workersMu.Lock()
	b.scheduler = w
	b.workersMu.Unlock()
}

func (b *Broker) getScheduler() *rpcWorker {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.scheduler
}

func (b *Broker) setClusterMgr(c *clusterManagerProcess) {
	b.workersMu.Lock()
	b.clusterMgr = c
	b.workersMu.Unlock()
}

func (b *Broker) getClusterMgr() *clusterManagerProcess {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.clusterMgr
}

func (b *Broker) onScannerNodeLost(uuid, name string) {
	b.manualMu.Lock()
	gone := b.manualWorkloadLosses[uuid] == nil && !b.hasDecisionInventory(uuid)
	b.manualMu.Unlock()
	if gone {
		b.failWorkloadsForNode(uuid, name)
	}
}

// launchScannerProcess and launchManualNodesProcess are the launch seams the two
// node-info pollers' spawn paths go through. Production points them at the real
// launchers; tests substitute a fake handle to drive the whole spawn path —
// handle publication, demand re-assertion, registration replay — without
// starting a child process.
var (
	launchScannerProcess = func(b *Broker) (*scannerProcess, error) {
		generation := b.scannerInventoryGeneration.Add(1)
		return startScanner(
			b.scannerPath,
			applog.LevelString(),
			b.store,
			b.relayDir,
			b.onScannerNodeLost,
			b.cancelManualWorkloadLosses,
			func(telemetry noderec.NodeTelemetry) { b.ingestTelemetry(sourceScanner, telemetry) },
			func(hostUUID string) { b.removeTelemetry(sourceScanner, hostUUID) },
			b.authorizedDirectoryNode,
			func() bool { return b.scannerInventoryGeneration.Load() == generation },
			b.clusterDirArgs()...,
		)
	}
	launchManualNodesProcess = func(b *Broker) (*rpcWorker, error) {
		b.manualCallbackMu.Lock()
		generation := b.manualInventoryGeneration.Add(1)
		b.manualCallbackMu.Unlock()
		return startRPCWorker("manual-nodes", b.manualNodesPath, append(b.logLevelArgs(), b.clusterDirArgs()...), func(method string, params json.RawMessage) {
			b.manualCallbackMu.Lock()
			defer b.manualCallbackMu.Unlock()
			if b.manualInventoryGeneration.Load() == generation {
				b.forwardManualNodesNotification(method, params)
			}
		})
	}
)

// spawnScanner / spawnNodeInfo / spawnProxy / spawnWorkloadManager are the
// per-worker spawn closures the supervisor calls for the initial start and
// every restart. Each starts a fresh process (which wires its own reader
// goroutines), stores the concrete handle on the Broker under workersMu,
// and returns it as a supervisedHandle for the supervisor to watch. A
// spawn failure returns the error without storing a handle, leaving the
// previous (dead) handle in place until the next successful (re)start.
func (b *Broker) spawnScanner() (supervisedHandle, error) {
	sp, err := launchScannerProcess(b)
	if err != nil {
		return nil, err
	}
	b.setScanner(sp)
	// A fresh daemon holds no demand state, so tell it what the workload store
	// says before it starts polling: an unrenewed scheduling lease is the safe
	// default, but a fleet that is already busy should not wait for the next
	// workload transition to recover its scheduling cadence.
	b.pushSchedulingDemandOnStart()
	// Replay cached registrations to the (re)started daemon so it re-advertises
	// this node's services without any worker reconnect logic (epoch replay).
	for _, p := range b.regCache.Snapshot() {
		go sp.pushRegister(p)
	}
	slog.Info("scanner started", "path", b.scannerPath, "pid", sp.cmd.Process.Pid)
	return sp, nil
}

func (b *Broker) spawnNodeInfo() (supervisedHandle, error) {
	// Keep the public hardware preview and enable pinned cluster mTLS on the
	// same port. Services never use the preview as proof. --node-id aligns the
	// inventory with this broker, including a custom cluster data root.
	args := append([]string{"--node-id", b.nodeID}, b.clusterDirArgs()...)
	np, err := startNodeInfo(b.nodeInfoPath, applog.LevelString(), b.forwardNodeInfoNotification, args...)
	if err != nil {
		return nil, err
	}
	b.setNodeInfo(np)
	// Tell it our membership: node-info reports the cluster principal on
	// /v1/node-info but holds no cluster dir to read it from, so this push is the
	// only source. It runs on every spawn, which also covers a supervised restart.
	b.pushClusterIdentityToNodeInfo()
	b.pushDemandToNodeInfoOnStart()
	// Register node-info's service so the daemon advertises ni= on _nvpair-node.
	// node-info binds the fixed :14318 (force_ports is inert), so the broker
	// knows its port. Idempotent across restarts.
	b.registerService(noderec.RegisterParams{Service: noderec.ServiceNodeInfo, Port: nodeInfoHTTPPort})
	b.pushPeerMetadataToNodeInfo()
	slog.Info("node-info started", "path", b.nodeInfoPath, "pid", np.cmd.Process.Pid)
	return np, nil
}

func (b *Broker) spawnProxy() (supervisedHandle, error) {
	finish := b.beginPortOperation("ollama")
	defer finish()
	var args []string
	if port := int(b.ollamaProxyStartupPort.Load()); port != 0 {
		args = []string{"--port", fmt.Sprintf("%d", port), "--ignore-persisted-port"}
	}
	generation, alias := b.beginOllamaProxyGeneration()
	if alias.Address != "" {
		args = append(args, "--alias-address", alias.Address)
	}
	if alias.AlternateAddress != "" {
		args = append(args, "--alias-address", alias.AlternateAddress)
	}
	// Thread the cluster dir so the proxy can bring up its pin-gated LAN mTLS
	// ingress (and dial peers over mTLS) once this node is clustered; empty/
	// absent certs leave it loopback-plaintext only.
	args = append(args, b.clusterDirArgs()...)
	pp, err := startProxy("proxy", b.proxyPath, applog.LevelString(), b.relayDir,
		func(method string, params json.RawMessage) {
			b.forwardProxyNotificationForGeneration(generation, method, params)
		}, args...)
	if err != nil {
		return nil, err
	}
	b.setProxy(pp)
	if ready, _ := pp.Status(); ready {
		go b.reconcileTelemetry()
	}
	// The child can emit ready before startProxy returns and before setProxy
	// publishes the handle. Recover that narrow race after publication; the
	// pending backend port is consumed atomically, so a concurrent notification
	// can safely perform the same reconciliation.
	if b.managedOllamaFacade.Load() {
		if ready, port := pp.Status(); ready && port > 0 {
			go b.reconcileProxyPortOnReady(port)
		}
	}
	slog.Info("proxy started", "path", b.proxyPath, "pid", pp.cmd.Process.Pid)
	return pp, nil
}

func (b *Broker) spawnWorkloadManager() (supervisedHandle, error) {
	wm, err := startWorkloadManager(b.workloadMgrPath, applog.LevelString(), b.relayDir, b.forwardWorkloadManagerNotification, b.clusterDirArgs()...)
	if err != nil {
		return nil, err
	}
	b.setWorkloadMgr(wm)
	b.registerService(noderec.RegisterParams{Service: noderec.ServiceWorkload, Port: workloadHTTPPort})
	// A (re)started manager's anti-entropy set starts empty. Replay this node's
	// active local-origin workloads so a supervised restart mid-job doesn't
	// leave a later-joining peer unable to learn those jobs (and the heartbeat
	// non-empty). No-op on the initial spawn (the store is empty).
	b.rehydrateWorkloadManager(wm)
	slog.Info("workload-manager started", "path", b.workloadMgrPath, "pid", wm.cmd.Process.Pid)
	return wm, nil
}

// workloadReplayFrame is a lifecycle notification replayed to a (re)started
// workload-manager to rehydrate its re-sync set.
type workloadReplayFrame struct {
	method string
	params json.RawMessage
}

// workloadTerminalReplayWindowMs bounds how recently a terminal workload must
// have finished to be replayed to a (re)started workload-manager. It must be
// >= the manager's terminalRetention (2 × resyncInterval = 60s) so a restart
// mid-window doesn't drop the promised "re-assert a terminal a couple of times"
// guarantee; the manager re-arms its own expiry on replay, so an exact match is
// enough. Duplicated (not imported) because it's a private manager constant.
const workloadTerminalReplayWindowMs int64 = 60_000

// stateReplayMethod maps a stored workload state to the lifecycle method a
// replay frame should carry, so the manager re-tracks it with the right
// terminal/active disposition. Empty for an unknown state (skip).
func stateReplayMethod(state string) string {
	switch state {
	case "queued":
		return "workload:submitted"
	case "running":
		return "workload:started"
	case "completed":
		return "workload:completed"
	case "failed":
		return "workload:errored"
	default:
		return ""
	}
}

// activeLocalReplayFrames builds the workload:* frames for this node's active
// AND recently-terminal local-origin workloads. Only local-origin records are
// replayed — the origin is the single writer, so this node must never re-assert
// a peer's workloads. Recent terminals are included so the manager's two-
// heartbeat terminal re-sync window survives a supervised restart.
func (b *Broker) activeLocalReplayFrames() []workloadReplayFrame {
	var frames []workloadReplayFrame
	for _, r := range b.workloads.ReplayForNode(b.nodeID, workloadTerminalReplayWindowMs) {
		method := stateReplayMethod(r.State)
		if method == "" {
			continue
		}
		params, err := json.Marshal(map[string]json.RawMessage{"workloadInfo": r.Info})
		if err != nil {
			continue
		}
		frames = append(frames, workloadReplayFrame{method: method, params: params})
	}
	return frames
}

// rehydrateWorkloadManager replays this node's active local-origin workloads to
// wm's stdin so its re-sync set survives a supervised restart. Frames buffer in
// the pipe until the manager's read loop consumes them, so this works without
// waiting on the manager's readiness handshake.
func (b *Broker) rehydrateWorkloadManager(wm *workloadManagerProcess) {
	frames := b.activeLocalReplayFrames()
	for _, f := range frames {
		if err := wm.Forward(f.method, f.params); err != nil {
			slog.Warn("failed to replay active workload to workload-manager", "err", err)
			return
		}
	}
	if len(frames) > 0 {
		slog.Info("replayed active local workloads to workload-manager", "count", len(frames))
	}
}

func (b *Broker) spawnErrors() (supervisedHandle, error) {
	// Pass the resolved node UUID so nvpair-errors attributes this node's errors
	// to the same identity the broker stamps (and the cluster keys on), not its
	// hostname — keeping local-origin attribution and clear-by-id in lockstep.
	extra := append(b.clusterDirArgs(), "--node-id", b.nodeID)
	ep, err := startErrors(b.errorsPath, applog.LevelString(), b.relayDir, b.onErrorsUpdate, extra...)
	if err != nil {
		return nil, err
	}
	b.setErrors(ep)
	b.replayOllamaHostAliasError()
	b.registerService(noderec.RegisterParams{Service: noderec.ServiceErrors, Port: errorsHTTPPort})
	slog.Info("nvpair-errors started", "path", b.errorsPath, "pid", ep.cmd.Process.Pid)
	return ep, nil
}

func (b *Broker) spawnEngineMgr() (supervisedHandle, error) {
	// Tell engine-manager to serve its LAN HTTP surface on the fixed em port so
	// peers can fetch this node's model list at /v1/models, and its cluster-scoped
	// mTLS remote-control surface (ec) on the fixed control port. --cluster-dir
	// gates the ec surface: it is bound whenever a cluster dir is configured, but
	// admits a caller only while this node is a live cluster member (its TLS
	// identity is resolved per handshake from the live cluster dir), so a join or
	// leave needs no restart here.
	args := append(b.logLevelArgs(),
		"--http-port", fmt.Sprintf("%d", engineManagerHTTPPort),
		"--control-port", fmt.Sprintf("%d", engineControlPort))
	if aliasPort := b.currentOllamaHostAlias().Port; aliasPort > 0 {
		args = append(args, "--reserved-port", fmt.Sprintf("%d", aliasPort))
	}
	args = append(args, b.clusterDirArgs()...)
	w, err := b.launchEngineManager(func(notify func(string, json.RawMessage)) (*rpcWorker, error) {
		return startRPCWorker("engine-manager", b.engineMgrPath, args, notify)
	})
	if err != nil {
		return nil, err
	}
	// Re-push the alias reservation before anything can drive this worker: a
	// respawned engine-manager starts with an empty reservation and must not
	// adopt or start a backend on the port the proxy alias owns.
	b.syncCurrentEngineOllamaHostAliasReservation()
	b.reconcileLMStudioProxyAfterEngineManagerReady()
	b.reconcileOllamaAfterEngineManagerReady()
	// Initial restore waits for both managed compatibility ports below. A later
	// engine-manager respawn sees the already-open gates and restores here.
	if b.managedPortOwnershipReady() {
		b.restoreEnabledEngines(w)
	}
	// Register engine-manager's HTTP surface so the daemon advertises em= on this
	// node's _nvpair-node record; peers enrich models from it. Fixed port (like
	// node-info's ni=), replayed across scanner restarts by regCache.
	b.registerService(noderec.RegisterParams{Service: noderec.ServiceEngineManager, Port: engineManagerHTTPPort})
	// Advertise the ec remote-control surface too, whenever a cluster dir is
	// configured — which is exactly when engine-manager binds it. The port is
	// bound for the life of the process and admits callers by live membership
	// (an unclustered node presents no leaf, so every handshake is refused), so
	// this advertises a port that is genuinely listening in both states. That is
	// also why no re-registration is needed on a membership change: nothing about
	// the advertised address depends on whether this node is currently a member.
	if b.clusterDir != "" {
		b.registerService(noderec.RegisterParams{Service: noderec.ServiceEngineControl, Port: engineControlPort})
	}
	slog.Info("engine-manager started", "path", b.engineMgrPath, "pid", w.cmd.Process.Pid, "httpPort", engineManagerHTTPPort, "controlPort", engineControlPort)
	return w, nil
}

func (b *Broker) spawnManualNodes() (supervisedHandle, error) {
	w, err := launchManualNodesProcess(b)
	if err != nil {
		return nil, err
	}
	b.setManualNodes(w)
	// Same reason as the scanner: the new worker has been told nothing, and its
	// default is background, so re-assert demand now rather than at the next
	// transition.
	b.pushSchedulingDemandOnStart()
	go b.replayPersistedManualNodes(w)
	slog.Info("manual-nodes started", "path", b.manualNodesPath, "pid", w.cmd.Process.Pid)
	return w, nil
}

func (b *Broker) spawnSettings() (supervisedHandle, error) {
	// Gate early notifications until the new handle has been published. The
	// reader must remain free for the subsequent settings/config round-trip.
	published := make(chan struct{})
	var w *rpcWorker
	w, err := startRPCWorker("settings", b.settingsPath, b.logLevelArgs(), func(method string, params json.RawMessage) {
		<-published
		b.forwardSettingsNotificationForWorker(w, method, params)
	})
	if err != nil {
		return nil, err
	}
	b.setSettings(w)
	close(published)
	slog.Info("settings started", "path", b.settingsPath, "pid", w.cmd.Process.Pid)
	return w, nil
}

func (b *Broker) spawnJobScheduler() (supervisedHandle, error) {
	w, err := startRPCWorker("scheduler", b.schedulerPath, b.logLevelArgs(), b.forwardSchedulerNotification)
	if err != nil {
		return nil, err
	}

	// workloadEmitMu prevents an accepted workload transition from interleaving
	// with its baseline. schedulerFeedMu also holds discovery fanout until the
	// three ordered baselines are queued to the new child.
	b.workloadEmitMu.Lock()
	b.schedulerFeedMu.Lock()
	b.setScheduler(w)
	replayed := b.replayActiveWorkloadsToScheduler(w)
	telemetryReplayed := b.replayTelemetryToScheduler(w)
	b.pushSchedulerNodes(w, true)
	b.schedulerFeedMu.Unlock()
	b.workloadEmitMu.Unlock()
	b.syncSchedulingDemand(false)

	if replayed > 0 {
		slog.Info("replayed active workloads to scheduler", "count", replayed)
	}
	if telemetryReplayed > 0 {
		slog.Info("replayed telemetry to scheduler", "count", telemetryReplayed)
	}
	slog.Info("scheduler started", "path", b.schedulerPath, "pid", w.cmd.Process.Pid)
	return w, nil
}

// replayActiveWorkloadsToScheduler seeds a new scheduler through its existing
// workloads:upsert input. Callers hold workloadEmitMu and schedulerFeedMu so the
// replay is an ordered prefix of subsequent live fanout.
func (b *Broker) replayActiveWorkloadsToScheduler(w *rpcWorker) int {
	replayed := 0
	for _, info := range b.workloads.ActiveSnapshot() {
		params := map[string]json.RawMessage{"workloadInfo": info}
		if err := w.Notify("workloads:upsert", params); err != nil {
			slog.Warn("replay active workload to scheduler failed", "err", err)
			break
		}
		replayed++
	}
	return replayed
}

func (b *Broker) spawnClusterManager() (supervisedHandle, error) {
	// The manager owns <base>/cluster; the broker's clusterDir IS that subtree, so
	// its parent is the base — the same derivation resolveLocalNodeID performs.
	// Passing it keeps the only writer of the cluster dir and the workers reading it
	// on one directory.
	cm, err := startClusterManager(b.clusterMgrPath, applog.LevelString(), b.clusterManagerConfigDir(), b.relayDir, b.forwardClusterManagerNotification)
	if err != nil {
		return nil, err
	}
	b.setClusterMgr(cm)
	b.registerService(noderec.RegisterParams{Service: noderec.ServiceCluster, Port: clusterManagerHTTPPort})
	// Reflect the persisted clusterId (owned by nvpair-node-settings) back into the
	// cluster-manager, which doesn't persist it itself. Synchronous so the first
	// spawn restores before app:ready/readLoop (no client-visible race); also
	// covers a crash respawn.
	b.restoreClusterIdentity(cm)
	// Converge the scanner's advertised uuid= on the cluster principal. The
	// scanner spawns first and mints its own node-id before cluster-manager
	// writes identity.json, so on a fresh host its uuid= can start out diverged.
	go b.convergeScannerIdentity()
	slog.Info("cluster-manager started", "path", b.clusterMgrPath, "pid", cm.cmd.Process.Pid)
	return cm, nil
}

// convergeScannerIdentity waits for cluster-manager to report its node id (which
// confirms identity.json is written), then tells the scanner to re-resolve its
// identity so its advertised uuid= matches the cluster principal. This closes
// the fresh-host startup-order window (scanner minted node-id before
// cluster-manager wrote identity.json); a membership change reconverges via
// applyClusterIdentityChange and the scanner's own membership watch.
// Best-effort and idempotent.
func (b *Broker) convergeScannerIdentity() {
	cm := b.getClusterMgr()
	if cm == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := cm.Call(ctx, "cluster:get-node-id", nil); err != nil {
		slog.Warn("scanner identity convergence skipped: cluster-manager node id unavailable", "err", err)
		return
	}
	if sc := b.getScanner(); sc != nil {
		sc.reloadIdentity()
	}
}

// restoreClusterIdentity re-injects the persisted cluster identity from
// nvpair-node-settings into a freshly (re)spawned cluster-manager. The
// cluster-manager persists its member roster (members.json) but NOT the
// clusterId — that lives in nvpair-node-settings and must be reflected back via
// cluster:set-identity. Without this the manager comes up unclustered after a
// restart while still reporting its saved members, so cluster:get-node-id says
// "not clustered" while nodes:get-initial lists members (and roster reconcile,
// which bails on an empty clusterId, silently stops). Runs synchronously during
// the first spawn (before app:ready / readLoop, so a client's cluster:get-node-id
// sees the restored id with no race) and on every crash respawn. No-op when
// unclustered or when settings is unavailable.
func (b *Broker) restoreClusterIdentity(cm *clusterManagerProcess) {
	settings := b.getSettings()
	if settings == nil || cm == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id := getSettingValue(ctx, settings, "settings/get-cluster-id")
	if id == "" {
		return // unclustered: nothing to restore
	}
	name := getSettingValue(ctx, settings, "settings/get-cluster-friendly-name")
	params, _ := json.Marshal(map[string]string{"clusterId": id, "clusterFriendlyName": name})
	if _, rpcErr, err := cm.Call(ctx, "cluster:set-identity", params); err != nil || rpcErr != nil {
		slog.Warn("restore cluster identity failed", "err", err, "rpcErr", rpcErr)
		return
	}
	slog.Info("restored cluster identity into cluster-manager", "clusterId", id)
}

// getSettingValue calls a nvpair-node-settings getter that returns {"value": "..."}
// and returns the string, or "" on any error. Mirrors the settings reads in
// prepareManagedOllamaFacade.
func getSettingValue(ctx context.Context, settings *rpcWorker, method string) string {
	result, rpcErr, err := settings.Call(ctx, method, nil)
	if err != nil || rpcErr != nil {
		slog.Warn("failed to read setting", "method", method, "err", err, "rpcErr", rpcErr)
		return ""
	}
	var r struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(result, &r); err != nil {
		slog.Warn("failed to decode setting", "method", method, "err", err)
		return ""
	}
	return r.Value
}

// persistClusterIdentity mirrors a cluster:identity-changed report from the
// cluster-manager (create / adopt-on-join / leave) into nvpair-node-settings, which
// is the durable home of the clusterId that restoreClusterIdentity re-injects on
// the next startup. Closing this loop is what makes a cluster join survive a
// restart and, crucially, what makes leaving a cluster stick — otherwise the
// stale clusterId in settings would be restored and the node would rejoin the
// cluster it just left. No-op when settings is unavailable; runs in a goroutine
// so it never blocks the cluster-manager's reader.
func (b *Broker) persistClusterIdentity(clusterID, friendlyName string) {
	settings := b.getSettings()
	if settings == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		setSettingValue(ctx, settings, "settings/set-cluster-id", clusterID)
		setSettingValue(ctx, settings, "settings/set-cluster-friendly-name", friendlyName)
	}()
}

// setSettingValue calls a nvpair-node-settings setter that takes {"value": "..."},
// logging (but not surfacing) any failure — the authoritative state already
// lives in the cluster-manager; settings is the durable mirror.
func setSettingValue(ctx context.Context, settings *rpcWorker, method, value string) {
	params, _ := json.Marshal(map[string]string{"value": value})
	if _, rpcErr, err := settings.Call(ctx, method, params); err != nil || rpcErr != nil {
		slog.Warn("failed to persist setting", "method", method, "err", err, "rpcErr", rpcErr)
	}
}

// logLevelArgs is the standard --log-level argument vector at the broker's
// currently-resolved level, recomputed on each (re)spawn so a runtime
// log/set-level is reflected when a worker restarts.
func (b *Broker) logLevelArgs() []string {
	return []string{"--log-level", applog.LevelString()}
}

// clusterManagerConfigDir is the base directory the cluster-manager should own,
// derived from the broker's cluster dir (<base>/cluster). Empty when the broker
// resolved no cluster dir, which leaves the manager on its own default — the one
// case where the two can still diverge, and the reason an unresolved cluster dir
// is reported loudly at startup.
func (b *Broker) clusterManagerConfigDir() string {
	if b.clusterDir == "" {
		return ""
	}
	return filepath.Dir(b.clusterDir)
}

// clusterDirArgs returns ["--cluster-dir", dir] when a cluster dir is
// configured, else nil. Threaded into every worker that does cluster-scoped
// inter-node mTLS (nvpair-errors, nvpair-workload-manager, nvpair-node-scanner,
// nvpair-manual-nodes, nvpair-engine-manager) so each serves/dials pinned cluster
// peers once this node is clustered; absent it, those workers stay on plain HTTP
// (or, for engine-manager's ec surface, don't bind it at all). Node-info uses it
// for its authenticated inventory personality while retaining public previews.
func (b *Broker) clusterDirArgs() []string {
	if b.clusterDir == "" {
		return nil
	}
	return []string{"--cluster-dir", b.clusterDir}
}

// resolveLocalNodeID resolves this node's stable per-host UUID from the same
// on-disk identity the node-scanner and cluster-manager use (nodeid.Resolve
// prefers cluster/identity.json, then node-id.json, else mints and persists a
// fresh one), so the broker's originatedFrom/errors stamp matches this node's
// advertised hostUuid. The base is the parent of the cluster dir (which is
// <base>/cluster); an empty cluster dir selects nodeid's shared default. There
// is no hostname fallback: nodeid.Resolve returns empty only if the OS CSPRNG
// is unavailable, and a node with no stable identity must not run (it would
// stamp inconsistently across the cluster), so we fail loudly instead.
func resolveLocalNodeID(clusterDir string) string {
	base := ""
	if clusterDir != "" {
		base = filepath.Dir(clusterDir)
	}
	id := nodeid.Resolve(base)
	if id == "" {
		log.Fatal("could not resolve a stable node UUID (system CSPRNG unavailable); refusing to start without a node identity")
	}
	return id
}

// applyClusterIdentityChange converges this node's advertisement after the
// cluster-manager reports cluster:identity-changed (this node created or joined a
// cluster, or left one).
//
// It deliberately does NOT restart the cluster-scoped workers. Each of them holds
// a live view of the cluster dir (nvpair-shared/clustertrust) and re-derives its
// own membership, so it changes personality in place: the proxies' LAN mTLS
// ingress, nvpair-errors' and nvpair-workload-manager's inter-node interfaces,
// engine-manager's remote-control surface, and manual-node probes all follow a
// join or leave without a new process. Restarting them instead was both
// disruptive (it recycled inference ingress and discovery on every membership
// change) and unreliable: it was a single unverified attempt whose outcome
// depended on the workers reading a cluster dir the manager was writing at that
// instant, and a worker that read it a moment too early stayed unclustered for
// the rest of its life — in the roster and ranked by the scheduler, yet
// exchanging no cluster traffic.
//
// Two workers are told directly, because they publish this node's membership
// rather than deriving it. The scanner owns the mDNS record: cluster-uuid= is how
// a peer finds the pin for this node, so it should flip now rather than at the
// scanner's next membership poll. node-info carries the same fact over plain
// HTTP, which is a peer's only way to learn it when this node's mDNS record does
// not reach it — and it holds no cluster dir, so the value has to be pushed. Both
// are idempotent and run on their own goroutine, because they are
// bounded-but-blocking writes and the caller is the cluster-manager's reader.
func (b *Broker) applyClusterIdentityChange() {
	b.withdrawUnauthorizedInventory()
	if b.clusterDir == "" {
		return
	}
	slog.Info("cluster identity changed; converging this node's advertised cluster identity")
	if sc := b.getScanner(); sc != nil {
		go sc.reloadIdentity()
	}
	go b.pushClusterIdentityToNodeInfo()
}

// clusterPrincipal is the cluster principal this node currently holds, or empty
// when it belongs to no cluster. It is read from the trust store on each call
// rather than cached: membership changes under the broker while it runs, and this
// is the value peers key their pins on.
func (b *Broker) clusterPrincipal() string {
	if b.mesh == nil {
		return ""
	}
	b.mesh.Refresh()
	if !b.mesh.Clustered() {
		return ""
	}
	return b.mesh.NodeUUID()
}

// pushClusterIdentityToNodeInfo sends node-info the current cluster principal.
// Best-effort on a node-info that isn't running (never spawned, or mid-restart):
// the next spawn pushes again. A failed write is warned about rather than traced,
// because until the next push lands peers cannot learn this node's membership
// over HTTP — which is the whole point of reporting it.
func (b *Broker) pushClusterIdentityToNodeInfo() {
	np := b.getNodeInfo()
	if np == nil {
		return
	}
	if err := np.SetClusterIdentity(b.clusterPrincipal()); err != nil {
		slog.Warn("failed to push cluster identity to node-info", "err", err)
	}
}

// pushDemandToNodeInfoOnStart re-asserts the current local execution demand to
// a newly spawned or restarted node-info child.
func (b *Broker) pushDemandToNodeInfoOnStart() {
	active := b.workloads.ActiveScheduledOn(b.nodeID) > 0
	b.lastLocalDemand.Store(active)
	b.pushDemandToNodeInfo(active)
}

// recomputeDemand evaluates whether any active workload is scheduled on this node,
// and pushes an update to node-info if the local execution demand changed.
func (b *Broker) recomputeDemand() {
	active := b.workloads.ActiveScheduledOn(b.nodeID) > 0
	if b.lastLocalDemand.Swap(active) == active {
		return
	}
	b.pushDemandToNodeInfo(active)
}

func (b *Broker) pushDemandToNodeInfo(active bool) {
	np := b.getNodeInfo()
	if np == nil {
		return
	}
	if err := np.SetDemand(active); err != nil {
		slog.Warn("failed to push demand to node-info", "err", err)
	}
}

// schedulingDemandActive reports whether the fleet must keep fresh
// telemetry for placement: either any workload is active anywhere, or at least
// two scheduler-eligible destinations compete for first placement.
func (b *Broker) schedulingDemandActive() bool {
	if b.workloads != nil && b.workloads.HasActive() {
		return true
	}
	return len(b.schedulerNodes()) > 1
}

// syncSchedulingDemand serializes evaluation and push of scheduling demand
// under schedulingDemandMu (ordered after workloadEmitMu and before
// schedulerFeedMu) so concurrent workload and discovery updates converge in
// order. When force is true, the current state is always pushed (used on
// worker respawn).
func (b *Broker) syncSchedulingDemand(force bool) {
	b.schedulingDemandMu.Lock()
	defer b.schedulingDemandMu.Unlock()

	active := b.schedulingDemandActive()
	if !force && b.lastSchedulingDemand.Load() == active {
		return
	}
	// Serialize the idle-to-active cache replay with live observations. No
	// newer sample can sneak ahead of the baseline and then be overwritten.
	b.schedulerFeedMu.Lock()
	wasLive := b.schedulerTelemetryLive()
	b.lastSchedulingDemand.Store(active)
	if sc := b.getScheduler(); !wasLive && active && sc != nil {
		b.replayTelemetryToScheduler(sc)
	}
	b.schedulerFeedMu.Unlock()
	b.pushSchedulingDemand(active)
}

// recomputeSchedulingDemand evaluates whether any workload or competing
// destination needs the fleet to deliver fresh telemetry — queued, running,
// local, or on a peer, or >= 2 eligible destinations — and pushes a change to
// the two workers that poll node-info on a fixed cadence.
func (b *Broker) recomputeSchedulingDemand() {
	b.syncSchedulingDemand(false)
}

// pushSchedulingDemandOnStart re-asserts the current scheduling demand to a
// newly spawned or restarted scanner or manual-nodes worker, whose default is
// inactive (background polls) until told otherwise. It takes workloadEmitMu so
// its read/Store/push cannot interleave with a workload transition doing the
// same: otherwise a transition that lands between the read and the Store would be
// overwritten by this path's stale value. Callers must not already hold it.
func (b *Broker) pushSchedulingDemandOnStart() {
	b.workloadEmitMu.Lock()
	defer b.workloadEmitMu.Unlock()

	b.syncSchedulingDemand(true)
}

// pushSchedulingDemand tells the scanner and manual-nodes whether their node-info
// polls should renew the scheduling lease. Best-effort on a worker that is not
// running (never spawned, or mid-restart): its next spawn re-asserts the value.
func (b *Broker) pushSchedulingDemand(active bool) {
	if sc := b.getScanner(); sc != nil {
		if err := sc.setSchedulingDemand(active); err != nil {
			slog.Warn("failed to push scheduling demand to scanner", "active", active, "err", err)
		}
	}
	if mn := b.getManualNodes(); mn != nil {
		if err := mn.Notify(noderec.MethodSetSchedulingDemand, noderec.SchedulingDemandParams{Active: active}); err != nil {
			slog.Warn("failed to push scheduling demand to manual-nodes", "active", active, "err", err)
		}
	}
}

// forwardEngineNotification / forwardManualNodesNotification /
// forwardSettingsNotification are the per-worker notification hooks. For
// now they only demux errors:report / errors:clear into the nvpair-errors
// pipeline; the rest of each worker's notification stream is logged and
// dropped until its control-plane relay is wired in.
func (b *Broker) forwardEngineNotification(method string, params json.RawMessage) {
	if reservedInspectionNotification(method) {
		return
	}
	if method == "engine:settings-request" {
		b.handleEngineSettingsRead(params)
		return
	}
	if method == "engine:settings-cancel" {
		var request struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(params, &request) == nil {
			b.settingsRelayMu.Lock()
			cancel := b.settingsCancels[request.ID]
			b.settingsRelayMu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
		return
	}
	if b.dispatchErrorsNotif("engine-manager", method, params) {
		return
	}
	if method == "engine:state-changed" {
		var p struct {
			Engine string `json:"engine"`
		}
		if json.Unmarshal(params, &p) == nil && engineSettingsService(p.Engine) != "" {
			b.wakeEngineRefresh(p.Engine)
		}
	}
	if method == "engine:ready" {
		b.wakeEngineRefresh("")
		b.reconcileLMStudioProxyAfterEngineManagerReady()
	}
	if method == noderec.MethodSubscribe {
		// engine-manager subscribes upward for its ec peer set (nodes exposing
		// the remote-control surface): wire it to the relay directory and push
		// discovery:nodes snapshots down its stdin, exactly like nvpair-errors.
		b.handleEngineSubscribe(params)
		return
	}
	// engine:ready / engine:state-changed / engine:install-progress /
	// engine:pull-progress are re-emitted verbatim to engine:subscribe'd clients
	// (their method names are already engine:-prefixed, so no translation). Off
	// by default.
	b.engineMu.Lock()
	subscribed := b.engineSubscribed
	b.engineMu.Unlock()
	if !subscribed {
		return
	}
	if err := b.codec.Notify(method, params); err != nil {
		slog.Warn("forward engine notification failed", "method", method, "err", err)
	}
}

// handleEngineSubscribe wires engine-manager's discovery:subscribe into the
// relay directory: it registers a subscriber whose Send pushes a
// discovery:nodes snapshot down engine-manager's stdin, then delivers the
// initial snapshot. A re-subscribe drops the prior registration first so it
// isn't double-fed; worker exit clears it (see the engine-manager onExit hook).
func (b *Broker) handleEngineSubscribe(params json.RawMessage) {
	if b.relayDir == nil {
		return
	}
	em := b.getEngineMgr()
	if em == nil {
		return
	}
	send := func(nodes []noderec.DirectoryNode) {
		if err := em.Notify(noderec.NotifyNodes, noderec.GetNodesResult{Nodes: nodes}); err != nil {
			slog.Debug("failed to push node snapshot to engine-manager", "err", err)
		}
	}
	b.engineRelayMu.Lock()
	if b.engineRelaySubID != 0 {
		b.relayDir.Unsubscribe(b.engineRelaySubID)
	}
	id, sub, err := subscribeRelay(b.relayDir, params, send)
	b.engineRelaySubID = id
	b.engineRelayMu.Unlock()
	if err != nil {
		slog.Warn("engine-manager sent invalid discovery:subscribe", "err", err)
		return
	}
	b.relayDir.Deliver(sub)
}

// clearEngineRelaySub drops engine-manager's relay subscription. Called from its
// supervisor onExit so a crashed/stopped worker doesn't leave a dangling
// subscriber pushing to a closed stdin.
func (b *Broker) clearEngineRelaySub() {
	b.engineRelayMu.Lock()
	if b.engineRelaySubID != 0 && b.relayDir != nil {
		b.relayDir.Unsubscribe(b.engineRelaySubID)
		b.engineRelaySubID = 0
	}
	b.engineRelayMu.Unlock()
}

func (b *Broker) forwardManualNodesNotification(method string, params json.RawMessage) {
	if b.dispatchErrorsNotif("manual-nodes", method, params) {
		return
	}
	// Merge manual nodes into the same discovery store the scanner feeds,
	// so manual + mDNS nodes surface on one discovery:get-nodes /
	// discovery:nodes-changed snapshot.
	switch method {
	case "node/discovered", "node/updated":
		var s manualNodeStatus
		if err := json.Unmarshal(params, &s); err != nil {
			slog.Warn("manual-nodes emitted invalid node payload", "method", method, "err", err)
			return
		}
		if s.ID == "" {
			slog.Warn("manual-nodes node payload missing id", "method", method)
			return
		}
		b.upsertManualNode(s)
		slog.Debug("manual node event", "event", method, "id", s.ID)
	case "node/removed":
		var s manualNodeStatus
		if err := json.Unmarshal(params, &s); err != nil {
			slog.Warn("manual-nodes emitted invalid removed payload", "err", err)
			return
		}
		b.removeManualNode(s.ID)
		slog.Debug("manual node event", "event", method, "id", s.ID)
	case "node/telemetry":
		var t manualNodeTelemetryParams
		if err := json.Unmarshal(params, &t); err != nil {
			slog.Warn("manual-nodes emitted invalid telemetry payload", "err", err)
			return
		}
		if t.ID == "" {
			slog.Warn("manual-nodes telemetry payload missing id")
			return
		}
		b.ingestManualNodeTelemetry(t)
	case "ready":
		slog.Info("manual-nodes reported ready", "params", string(params))
	default:
		slog.Debug("ignoring manual-nodes notification", "method", method)
	}
}

// upsertManualNode ingests a manual node status: it records the alias's payload,
// keys the discovery store by the node's operational identity (its hostUuid once
// node-info reports one, else the manual id), and bridges the proxy candidate
// under that same key so scheduler priority and scheduledOn resolve to it. If
// the alias's key changed (node-info revealed its real UUID) the
// old key is reprojected from a surviving alias or released.
func (b *Broker) upsertManualNode(s manualNodeStatus) {
	missedProof := s.Kind != "engine" && s.HostUUID == "" && s.PeerRecordID == ""
	s = b.normalizeManualStatus(s)
	incoming := manualToEnriched(s)
	b.annotateManualTrust(&incoming, s)
	key := incoming.storeKey()
	receivedAt := time.Now()

	b.manualMu.Lock()
	oldKey, existed := b.manualNodeKeys[s.ID]
	prior := b.manualNodeStatuses[s.ID].status
	appOnly := existed && oldKey == key && manualAppOnlyChange(prior, s)
	b.manualNodeKeys[s.ID] = key
	b.manualNodeStatuses[s.ID] = manualNodeStatusEntry{generation: b.manualInventoryGeneration.Load(), status: s, receivedAt: receivedAt}
	canonical, ok := b.survivingAliasLocked(key)
	b.manualMu.Unlock()
	if !ok {
		canonical = manualNodeStatusEntry{generation: b.manualInventoryGeneration.Load(), status: s, receivedAt: receivedAt}
	}

	if incoming.Trusted {
		b.rememberManualPeer(s)
	}
	if !appOnly && existed && oldKey == key && prior.PeerRecordID != canonical.status.PeerRecordID {
		b.removeTelemetry(sourceManual, key)
	}
	en := manualToEnriched(canonical.status)
	b.annotateManualTrust(&en, canonical.status)
	if existed && oldKey != key {
		b.store.clearManualApp(oldKey)
	}
	b.store.Upsert(en, sourceManual)
	b.cancelManualWorkloadLosses(key)
	replacement := ""
	if incoming.ManualEngine || (incoming.Trusted && b.hasDecisionInventory(key)) {
		replacement = key
	}
	b.finishManualWorkloadLoss(s.ID, s.Address, replacement)
	if b.relayDir != nil {
		b.relayDir.ApplySource(relay.SourceManual, noderec.NotifyNodeDiscovered, b.manualToDirectoryNode(canonical.status, key))
	}
	if appOnly {
		// The winning alias and service routes did not change.
		return
	}
	// Bridge a reachable manual node into each engine's proxy (ollama-proxy /
	// lmstudio-proxy) so inference can route to it; an unreachable engine is
	// pulled back out. No-op for a proxy the broker doesn't supervise.
	b.bridgeManualNode(canonical.status, key)

	if existed && oldKey != key {
		// This alias moved off oldKey: refresh oldKey from a surviving alias, or
		// release its store/proxy claim if this was its last owner.
		var missed *manualNodeStatus
		if missedProof && s.Address == prior.Address {
			missed = &prior
		}
		b.reprojectOrRelease(oldKey, missed)
	}
}

// removeManualNode forgets a manual alias, then reprojects or releases the key
// it occupied. When another alias for the same machine still owns the key, the
// node stays and is reprojected from that survivor's last-seen payload — so the
// removed alias's address/models don't linger (the survivor's steady-state probe
// emits no update to restore itself); only the final alias's removal drops the
// store/proxy claim.
func (b *Broker) removeManualNode(id string) {
	b.manualMu.Lock()
	key, ok := b.manualNodeKeys[id]
	delete(b.manualNodeKeys, id)
	delete(b.manualNodeStatuses, id)
	b.manualMu.Unlock()
	if ok {
		b.reprojectOrRelease(key, nil)
	}
	b.finishManualWorkloadLoss(id, "", "")
}

// reprojectOrRelease refreshes or drops a key's manual claim after an alias
// stopped pointing at it. If another manual alias still resolves to key, that
// survivor's payload is re-projected into the store's single manual slot and its
// proxy candidate rebridged; otherwise the store and proxy manual claim is
// released. A non-nil missed status is the prior proof of an alias whose
// probe missed without a configuration change.
func (b *Broker) reprojectOrRelease(key string, missed *manualNodeStatus) {
	if key == "" {
		return
	}
	b.manualMu.Lock()
	survivor, ok := b.survivingAliasLocked(key)
	b.manualMu.Unlock()
	if ok {
		en := manualToEnriched(survivor.status)
		b.annotateManualTrust(&en, survivor.status)
		b.store.Upsert(en, sourceManual)
		b.cancelManualWorkloadLosses(key)
		if b.relayDir != nil {
			b.relayDir.ApplySource(relay.SourceManual, noderec.NotifyNodeUpdated, b.manualToDirectoryNode(survivor.status, key))
		}
		b.bridgeManualNode(survivor.status, key)
		return
	}
	var loss *manualWorkloadLoss
	if b.workloads != nil && missed != nil {
		loss = b.beginManualWorkloadLoss(key, missed)
	}
	if b.beforeManualClaimRemoval != nil {
		b.beforeManualClaimRemoval()
	}
	b.store.Remove(key, sourceManual)
	if b.relayDir != nil {
		b.relayDir.ApplySource(relay.SourceManual, noderec.NotifyNodeRemoved, noderec.RecordSelector(key))
	}
	if loss != nil {
		b.confirmManualWorkloadLoss(key, loss)
	} else if b.workloads != nil && !b.hasDecisionInventory(key) {
		b.failWorkloadsForNode(key, key)
	}
	b.removeManualNodeFromProxies(key)
	b.removeTelemetry(sourceManual, key)
}

// survivingAliasLocked keeps the smallest alias id as the display identity,
// while preferring an address with a reachable engine over metadata-only or
// unreachable aliases. Ties use alias id, never probe arrival or map order.
// Callers must hold manualMu.
func (b *Broker) survivingAliasLocked(key string) (manualNodeStatusEntry, bool) {
	displayID, best := "", ""
	bestRank := -1
	for id, k := range b.manualNodeKeys {
		if k != key {
			continue
		}
		entry, ok := b.manualNodeStatuses[id]
		if !ok {
			continue
		}
		if displayID == "" || id < displayID {
			displayID = id
		}
		status := entry.status
		rank := 0
		if status.NodeInfoUp {
			rank = 1
		}
		if status.OllamaUp || status.LMStudioUp || status.OMLXUp || status.LlamaCPPUp ||
			len(status.OllamaModels)+len(status.LMStudioModels)+len(status.OMLXModels)+len(status.LlamaCPPModels)+len(status.ModelsByEngine) > 0 {
			rank = 2
		}
		if rank > bestRank || (rank == bestRank && id < best) {
			best, bestRank = id, rank
		}
	}
	if best == "" {
		return manualNodeStatusEntry{}, false
	}
	entry := b.manualNodeStatuses[best]
	entry.status.ID = displayID
	return entry, true
}

// clearManualNodesState is the manual-nodes supervisor's clearHandle: on a
// crash it drops the worker handle and evicts every manual-origin node from
// the discovery store. The durable broker-owned list is left intact and is
// replayed into the replacement worker after it starts. An already unproven
// alias keeps its original workload deadline across replay.
func (b *Broker) clearManualNodesState() {
	b.manualCallbackMu.Lock()
	defer b.manualCallbackMu.Unlock()
	b.manualInventoryGeneration.Add(1)
	b.setManualNodes(nil)
	b.manualMu.Lock()
	keys := b.manualNodeKeys
	b.manualNodeKeys = make(map[string]string)
	b.manualNodeStatuses = make(map[string]manualNodeStatusEntry)
	b.manualMu.Unlock()
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		// Aliases can share a key; drop each unique claim once.
		if seen[key] {
			continue
		}
		seen[key] = true
		// Drop only the manual claim; a co-located scanner node keeps its record.
		b.store.Remove(key, sourceManual)
		if b.relayDir != nil {
			b.relayDir.ApplySource(relay.SourceManual, noderec.NotifyNodeRemoved, noderec.RecordSelector(key))
		}
		if b.workloads != nil && !b.hasDecisionInventory(key) {
			b.failWorkloadsForNode(key, key)
		}
		b.removeTelemetry(sourceManual, key)
		// Pull the now-orphaned node out of every proxy too, so inference
		// doesn't keep a stale manual target while the replacement worker
		// restores and re-probes the durable entry.
		b.removeManualNodeFromProxies(key)
	}
}

func (b *Broker) forwardSettingsNotification(method string, params json.RawMessage) {
	b.forwardSettingsNotificationForWorker(b.getSettings(), method, params)
}

func (b *Broker) forwardSettingsNotificationForWorker(w *rpcWorker, method string, params json.RawMessage) {
	if w == nil || b.getSettings() != w {
		return
	}
	if method == "ready" {
		go b.loadTelemetryConfig(w)
		return
	}
	if method == "settings/telemetry-changed" {
		var config telemetryDesiredConfig
		if err := json.Unmarshal(params, &config); err != nil || config.CollectorPort < 1 || config.CollectorPort > 65535 {
			return
		}
		b.telemetryConfigMu.Lock()
		b.workersMu.Lock()
		current := b.settings == w
		if current {
			b.cacheDesiredTelemetryLocked(config)
		}
		b.workersMu.Unlock()
		b.telemetryConfigMu.Unlock()
		if !current {
			return
		}
		go b.reconcileTelemetry()
		if b.codec != nil {
			if err := b.codec.Notify(method, params); err != nil {
				slog.Warn("forward settings notification failed", "method", method, "err", err)
			}
		}
		return
	}
	if b.dispatchErrorsNotif("settings", method, params) {
		return
	}
	// connection/cluster-identity and connection/cluster-auto-sync are the
	// change-only cluster signals nvpair-node-settings pushes. Re-emit them
	// verbatim and unconditionally — the same way the UI receives them from
	// the settings subprocess today (no opt-in subscribe for these).
	switch method {
	case "connection/cluster-identity", "connection/cluster-auto-sync":
		if err := b.codec.Notify(method, params); err != nil {
			slog.Warn("forward settings notification failed", "method", method, "err", err)
		}
	default:
		slog.Debug("ignoring settings notification", "method", method)
	}
}

// forwardSchedulerNotification is the hook startRPCWorker invokes on the
// scheduler's reader goroutine for every notification it emits. Its errors:*
// reports go into the pipeline like every other producer's; schedule:priority
// is cached and fanned out to the matching proxy via node/set-priority.
func (b *Broker) forwardSchedulerNotification(method string, params json.RawMessage) {
	if b.dispatchErrorsNotif("scheduler", method, params) {
		return
	}
	if method == "schedule:priority" {
		var p schedulerwire.EnginePriority
		if err := json.Unmarshal(params, &p); err != nil {
			slog.Warn("bad schedule:priority payload", "err", err)
			return
		}
		generation := b.cachePrioritySnapshot(p.Engine, p.Snapshot())
		// Dispatch off the reader goroutine: the node/set-priority round-trip
		// blocks on the proxy's response, so calling it inline would stall the
		// scheduler's notification stream.
		go b.applyPriorityToProxy(p.Engine, generation)
		return
	}
	slog.Debug("ignoring scheduler notification", "method", method)
}

// forwardNodeInfoNotification is the hook startNodeInfo invokes on node-info's
// reader goroutine for every notification it emits. Its observed local addresses
// go to the scanner, which owns what this node advertises: node-info learns which
// addresses peers actually reach us on, and that is the only direct evidence
// address selection can have about reachability from somewhere else.
func (b *Broker) forwardNodeInfoNotification(method string, params json.RawMessage) {
	if method != noderec.NotifyObservedAddresses {
		slog.Debug("ignoring node-info notification", "method", method)
		return
	}
	var p noderec.ObservedAddressesParams
	if err := json.Unmarshal(params, &p); err != nil {
		slog.Warn("bad observed-addresses payload", "err", err)
		return
	}
	sp := b.getScanner()
	if sp == nil {
		return
	}
	// Off the reader goroutine: the relay waits on the scanner's response, and
	// blocking here would stall node-info's stdout.
	go sp.pushObservedAddresses(p.Addresses)
}

// cachePrioritySnapshot records the newest pending-aware snapshot and returns
// its monotonically increasing per-engine generation.
func (b *Broker) cachePrioritySnapshot(engine string, priority schedulerwire.Priority) uint64 {
	b.schedMu.Lock()
	defer b.schedMu.Unlock()

	if b.lastPriority == nil {
		b.lastPriority = make(map[string]schedulerwire.Priority)
	}
	if b.priorityGeneration == nil {
		b.priorityGeneration = make(map[string]uint64)
	}
	b.lastPriority[engine] = priority.Clone()
	b.priorityGeneration[engine]++
	return b.priorityGeneration[engine]
}

// proxyForEngine returns the supervised proxy that serves an engine, or nil.
func (b *Broker) proxyForEngine(engine string) *proxyProcess {
	switch engine {
	case "ollama":
		return b.getProxy()
	case "lmstudio":
		return b.getLMStudioProxy()
	case "omlx":
		return b.getOMLXProxy()
	case "llamacpp":
		return b.getLlamaCPPProxy()
	default:
		return nil
	}
}

// applyPriorityToProxy sends one cached generation to the engine's proxy. An
// absent proxy is a logged no-op; a stale generation is silently skipped.
func (b *Broker) applyPriorityToProxy(engine string, generation uint64) {
	b.deliverPrioritySnapshot(engine, generation, func(priority schedulerwire.Priority) {
		p := b.proxyForEngine(engine)
		if p == nil {
			slog.Debug("no proxy for engine; priority snapshot cached for later", "engine", engine)
			return
		}
		params, err := json.Marshal(priority)
		if err != nil {
			slog.Warn("marshal node/set-priority failed", "engine", engine, "err", err)
			return
		}
		if _, rpcErr, err := p.Call(context.Background(), "node/set-priority", params); err != nil {
			slog.Warn("node/set-priority call failed", "engine", engine, "err", err)
		} else if rpcErr != nil {
			slog.Warn("node/set-priority rejected", "engine", engine, "code", rpcErr.Code, "msg", rpcErr.Message)
		}
	})
}

// deliverPrioritySnapshot serializes one engine's deliveries and invokes
// deliver only if generation is still current. It is split from the proxy call
// so ordering can be verified without a subprocess.
func (b *Broker) deliverPrioritySnapshot(engine string, generation uint64, deliver func(schedulerwire.Priority)) {
	applyMu := b.priorityApplyMutex(engine)
	applyMu.Lock()
	defer applyMu.Unlock()

	b.schedMu.Lock()
	if b.priorityGeneration[engine] != generation {
		b.schedMu.Unlock()
		return
	}
	priority := b.lastPriority[engine].Clone()
	b.schedMu.Unlock()

	deliver(priority)
}

func (b *Broker) priorityApplyMutex(engine string) *sync.Mutex {
	b.schedMu.Lock()
	defer b.schedMu.Unlock()
	if b.priorityApplyMu == nil {
		b.priorityApplyMu = make(map[string]*sync.Mutex)
	}
	if b.priorityApplyMu[engine] == nil {
		b.priorityApplyMu[engine] = &sync.Mutex{}
	}
	return b.priorityApplyMu[engine]
}

// repushPriority re-sends the cached priority snapshot for an engine after its
// proxy (re)spawns. A no-op when nothing has been cached yet.
func (b *Broker) repushPriority(engine string) {
	b.schedMu.Lock()
	_, ok := b.lastPriority[engine]
	generation := b.priorityGeneration[engine]
	b.schedMu.Unlock()
	if !ok {
		return
	}
	b.applyPriorityToProxy(engine, generation)
}

// onErrorsUpdate relays an errors:update snapshot from nvpair-errors straight
// to the connected client. nvpair-errors pushes the full sorted ServiceError
// list on every change; following the established error-reporting protocol
// the broker forwards it verbatim and unconditionally (no opt-in
// subscribe), allowing the bundled UI or another client to fan errors:update
// into its presentation layer. Invoked on the nvpair-errors reader
// goroutine.
func (b *Broker) onErrorsUpdate(params json.RawMessage) {
	if err := b.codec.Notify(methodErrorsUpdate, params); err != nil {
		slog.Warn("relay errors:update failed", "err", err)
	}
}

// Serve runs the JSON-RPC loop until the peer disconnects, the context is
// cancelled, or a "shutdown" request is received. The returned error is
// nil on graceful close; a non-nil error indicates an unrecoverable
// transport problem or a failure to spawn the scanner.
//
// Ordering matters: the scanner is spawned BEFORE "app:ready" is
// emitted so the client can assume, once it sees app:ready, that
// discovery events are already flowing into the broker's store (even
// if no nodes have been found yet — mDNS browsing takes a moment to
// populate).
// workloadHistoryFlushJoinTimeout bounds how long Serve waits for the history
// flusher's shutdown flush before giving up, so a hung disk can't wedge exit.
const workloadHistoryFlushJoinTimeout = 5 * time.Second

// runWorkloadHistoryFlusher starts the workload store's coalescing flusher and
// returns a stop func that cancels it and waits (bounded) for its final shutdown
// flush to complete. The returned stop func is the SOLE terminator, so callers
// must always invoke it (Serve defers it).
//
// The flusher runs on a context DETACHED from ctx (context.WithoutCancel): a
// shutdown signal (SIGINT/SIGTERM or JSON-RPC shutdown) cancels ctx before
// Serve's deferred worker teardown runs, and the proxies can still emit a
// terminal workload:errored while tearing down. If the flusher's context were a
// child of ctx, Store.Run would final-flush and exit on that signal — before
// those teardown terminals reached the store — and the later stop() would only
// join an already-finished goroutine, leaving them unpersisted. Detaching keeps
// the flusher alive until stop(), which Serve defers AFTER the worker-teardown
// defers (LIFO), so producers are quiescent before the final flush + join.
// b.workloads must already have persistence configured (WithPersistence).
func (b *Broker) runWorkloadHistoryFlusher(ctx context.Context) func() {
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.workloads.Run(fctx, 0, 0)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(workloadHistoryFlushJoinTimeout):
			slog.Warn("workload history flusher did not finish its shutdown flush in time")
		}
	}
}

func (b *Broker) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	b.cancel, b.stopping = cancel, ctx.Done()
	defer cancel()
	// Installed before heartbeat, worker callbacks or startup notifications:
	// cancellation must not depend on reaching readLoop or an unwind defer.
	b.codec.BindWriteContext(ctx)
	stopClose := context.AfterFunc(ctx, b.closeClientTransport)
	defer stopClose()
	b.updateRuns.ctx = ctx

	// Enable durable workload history: load the prior session's terminal
	// records so a late-subscribing client / workloads:get-initial has a
	// baseline, then start the coalescing flusher (which also flushes on
	// ctx cancellation). Best-effort — an unresolved data dir or a bad file
	// leaves the store purely in-memory; it never blocks startup. The returned
	// stop func is deferred so the flusher's shutdown flush is JOINED before
	// Serve returns — otherwise the process could exit after cancel() but before
	// the goroutine's final flush, losing a workload that finished since the
	// last periodic flush. Registered after the top-level defer cancel(), so it
	// runs first (LIFO): late terminal events from workers shutting down are
	// still captured, then the flusher is cancelled and joined.
	if p, err := appdir.Path("workloads-history.json"); err != nil {
		slog.Warn("could not resolve workload history path; running in-memory only", "err", err)
	} else if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		slog.Warn("could not create data dir for workload history; running in-memory only", "err", err)
	} else {
		b.workloads.WithPersistence(p)
		if err := b.workloads.Load(); err != nil {
			slog.Warn("failed to load persisted workload history", "path", p, "err", err)
		}
		stopFlusher := b.runWorkloadHistoryFlusher(ctx)
		defer stopFlusher()
	}

	// Join probe-loss callbacks after the workers are stopped, before the
	// workload history flusher exits with the final state.
	defer b.stopManualWorkloadLoss()

	// Bound how long a lost terminal event can keep a remote workload displaying
	// as in-flight. Independent of persistence above: it guards the live set.
	go b.runStaleWorkloadSweep(ctx)
	// The settings loops can open the journal even on an empty home. Join
	// them before Serve returns so cancellation cannot race directory teardown.
	var settingsWork sync.WaitGroup
	settingsWork.Go(func() { b.refreshEngineSettings(ctx) })
	defer func() {
		cancel()
		done := make(chan struct{})
		go func() {
			settingsWork.Wait() // no more refresh work may be launched
			b.managedHandoffWork.Wait()
			close(done)
		}()
		timer := time.NewTimer(teardownWait(portFenceTimeout))
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			slog.Warn("engine settings shutdown join timed out")
		}
	}()

	// Push the per-node inference metrics on a coalescing cadence: at most
	// one snapshot per second, however many completions arrived in between.
	go b.runNodeMetricsPush(ctx)

	// One heartbeat stream per client connection. The client relies on it as
	// liveness (§2.1): a silent channel is presumed dead after
	// jsonrpc.HeartbeatTimeout and the reader reconnects, which starts a fresh
	// seq run and requires a broker:resync. Start it before the synchronous first
	// scanner spawn so startup is never silent; the joined stop is bounded so a
	// stdio write blocked by an undrained parent cannot park Serve past shutdown.
	stopHeartbeat := b.startHeartbeat(ctx, cancel)
	heartbeatStopped := false
	defer func() {
		if !heartbeatStopped {
			stopHeartbeat()
		}
	}()

	// Scanner's initial failure remains fatal. Every resolved auxiliary starts a
	// monitor even when its first spawn fails; missing defaults stay dormant.
	if err := b.scannerSup.Start(); err != nil {
		return fmt.Errorf("start scanner: %w", err)
	}
	b.workerStatusMu.Lock()
	b.workerEntries[0].started = true
	b.workerStatusMu.Unlock()
	defer b.stopWorkers()

	b.startWorker("errors")
	b.startWorker("settings")
	b.prepareOllamaHostAliasCandidate()
	b.startWorker("engine-manager")
	b.prepareManagedOllamaFacade()
	b.prepareManagedLMStudioFacade()
	// Give the startup planners first ownership of leftover recovery so a
	// successfully resolved record can be planned before the proxy binds.
	settingsWork.Go(func() {
		b.runEngineRefresh(ctx, "managed-settings", func() { b.refreshManagedJournalRecoveries(ctx) })
	})
	b.prepareOMLXProxyPort()

	b.startWorker("node-info")
	b.startWorker("proxy")
	if b.proxyPath == "" {
		b.finishOllamaProxyTerminal()
	}
	b.startWorker("lmstudio-proxy")
	if b.lmstudioProxyPath == "" {
		if b.managedLMStudioFacade.Load() {
			func() {
				finish := b.beginPortOperation("lmstudio")
				defer finish()
				_, _ = b.blockManagedLMStudioFacade("the LM Studio proxy is unavailable", nil)
			}()
		}
		b.finishLMStudioProxyTerminal()
	}
	if b.omlxProxyPath != "" {
		b.prepareOMLXProxyPort()
	}
	b.startWorker("omlx-proxy")
	b.prepareLlamaCPPProxyPort()
	b.startWorker("llamacpp-proxy")
	go b.runAutoAdvertiseLlamaCPP(ctx)

	// Ownership gates remain closed through retries and open only on readiness
	// or terminal exhaustion/missing, never just a transient spawn failure.
	settingsWork.Go(func() {
		b.runEngineAvailabilityAfterPortGates(ctx, b.runAutoAdvertise, b.runAutoAdvertiseLMStudio, b.runAutoAdvertiseOMLX)
	})
	b.startWorker("workload-manager")
	b.startWorker("manual-nodes")
	b.startWorker("cluster-manager")
	b.startWorker("scheduler")

	if err := b.codec.Notify("app:ready", ReadyParams{Version: Version}); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("send app:ready: %w", err)
	}

	// Attach the change hook only AFTER app:ready is on the wire so a
	// scanner event arriving during startup can't race ahead of
	// app:ready and produce a discovery:nodes-changed before the
	// client has seen the broker come up. Detaching on the way out
	// keeps a last-millisecond scanner event from trying to push a
	// notification through a codec we're about to tear down. The hook
	// is always attached; whether it actually emits is gated by the
	// per-session subscription flag inside emitNodesChanged.
	b.store.SetOnChange(b.emitNodesChanged)
	defer b.store.SetOnChange(nil)
	// Discovery may have advanced between scheduler spawn and app:ready.
	// Catch up under the same feed lock as all subsequent directory changes.
	b.fanDiscoveryToScheduler()

	err := b.readLoop(ctx)
	beginTeardown() // include the heartbeat writer join in the shared budget
	cancel()
	b.updateRuns.wg.Wait()
	stopHeartbeat()
	heartbeatStopped = true
	b.shutdownInferenceStack()
	return err
}

func (b *Broker) shutdownInferenceStack() {
	// Arm the shared budget here, at the first thing shutdown does, rather than
	// letting the first join arm it: everything below draws on the same window the
	// parent is waiting through, including the proxy joins and the engine StopAll
	// wait that both run before any deferred join.
	beginTeardown()

	// Close all ingress concurrently before asking engine-manager to drain.
	b.stopInferenceProxies()
	b.prepareEngineManagerShutdown()
}

// prepareEngineManagerShutdown requests a synchronous engine shutdown from
// engine-manager and waits for it to finish. engine-manager bounds its own
// StopAll internally (see nvpair-engine-manager/lifecycle.go) and the peer.Call
// returns promptly with an error if it exits instead of responding, but neither
// of those is a bound the broker controls, and this step runs before any worker
// has been joined. Without a deadline of its own it could spend the parent's
// entire shutdown window here and leave nothing for the joins that follow — so it
// draws on the same teardown budget they do. A missing, failed, or slow
// engine-manager falls through to the stdin-close backstop.
func (b *Broker) prepareEngineManagerShutdown() {
	w := b.getEngineMgr()
	if w == nil {
		return
	}
	deadline := engineShutdownDeadline()
	slog.Info("requesting engine shutdown before teardown", "deadlineMs", deadline.Milliseconds())

	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	if _, rpcErr, err := w.CallNoTimeout(ctx, prepareEngineShutdownMethod, nil); err != nil || rpcErr != nil {
		slog.Warn("engine prepare-shutdown did not complete cleanly; relying on stdin-close backstop", "err", err, "rpcErr", rpcErr)
	}
}

// emitNodesChanged is the hook the discoveryStore invokes after every
// successful mutation. It is a no-op unless the peer has opted into the
// stream via discovery:subscribe — the discovery:nodes-changed stream
// is opt-in, so an unsubscribed (or never-subscribed) peer sees
// nothing. Once subscribed it defers to pushNodesChanged.
func (b *Broker) emitNodesChanged() {
	// The scheduler is fanned the node universe unconditionally (it's an
	// internal consumer, not a subscribing client), independent of whether the
	// external peer opted into discovery:nodes-changed.
	b.fanDiscoveryToScheduler()
	b.updateRuns.signal()

	b.subMu.Lock()
	subscribed := b.subscribed
	b.subMu.Unlock()
	if !subscribed {
		return
	}
	b.pushNodesChanged()
}

// fanDiscoveryToScheduler pushes the current discovery snapshot to the scheduler
// child as a discovery:nodes-changed notification (same bare-array shape the
// client stream uses) and updates scheduling demand when eligible destinations
// transition across single vs competing nodes.
func (b *Broker) fanDiscoveryToScheduler() {
	b.schedulerFeedMu.Lock()
	if sc := b.getScheduler(); sc != nil {
		b.pushSchedulerNodes(sc, false)
	}
	b.schedulerFeedMu.Unlock()
	b.syncSchedulingDemand(false)
}

// pushNodesChanged takes a fresh snapshot and writes it to the peer as a
// bare-array discovery:nodes-changed notification — the payload shape is
// intentionally just []AvailableNode, not wrapped, per the external
// schema. Notify errors are logged but not fatal: the next mutation
// gets its own chance, and a client that's gone away will be torn down
// by the regular EOF path on the read side. It does NOT consult the
// subscription flag, so callers must gate on it themselves (the hook
// path via emitNodesChanged; the subscribe path because it has just set
// the flag true and wants an immediate baseline regardless of races).
func (b *Broker) pushNodesChanged() {
	if err := b.codec.Notify("discovery:nodes-changed", b.desktopNodes()); err != nil {
		slog.Warn("emit discovery:nodes-changed failed", "err", err)
	}
}

// forwardProxyNotification is the hook startProxy invokes on the proxy
// reader goroutine for every notification the proxy emits. It re-emits the
// notification to the client as proxy:<method> (the proxy's native method
// name, prefixed) with params passed through unchanged — but only when the
// peer has opted in via proxy:subscribe. The stream is off by default, so
// an unsubscribed peer sees nothing. errors:report / errors:clear are
// routed into the nvpair-errors pipeline (the broker now supervises it)
// rather than dropped, so the proxy's upstream-unreachable reports reach
// the registry.
func (b *Broker) forwardProxyNotification(method string, params json.RawMessage) {
	b.forwardProxyNotificationForGeneration(b.currentOllamaProxyGeneration(), method, params)
}

func (b *Broker) forwardProxyNotificationForGeneration(generation uint64, method string, params json.RawMessage) {
	if generation != b.currentOllamaProxyGeneration() {
		return
	}
	// The alias warning is also the proxy's authoritative "bind did not win"
	// receipt. Release the candidate reservation before forwarding the sticky
	// warning so an existing Ollama owner can be adopted normally.
	if method == methodErrorsReport {
		var report errors.ServiceError
		if json.Unmarshal(params, &report) == nil && report.ID == ollamaHostAliasBlockedID {
			if !b.releaseOllamaHostAliasReservationForGeneration(generation) {
				return
			}
		}
	}
	if b.dispatchErrorsNotif("proxy", method, params) {
		return
	}
	// A process can win :11434 after startup preflight but before the proxy
	// binds. Flip the supervisor's next spawn to an explicit safe fallback;
	// the backend move is still pending, so no engine state needs rollback.
	if method == "error" && b.managedOllamaFacade.Load() {
		var ep struct {
			Code string `json:"code"`
			Port int    `json:"port"`
		}
		if json.Unmarshal(params, &ep) == nil && ep.Code == "bind-failed" && ep.Port == managedOllamaFacadePort && !b.ollamaExplicitSettings.Load() {
			go b.recoverProxyBindFailure("ollama", generation, ep.Port)
		}
	}
	// Workload lifecycle / removal events are not proxy control-plane
	// events: instead of being re-emitted to proxy:subscribe clients they
	// are stamped with the local node id and forwarded to the
	// workload-manager for cluster broadcast. A live progress frame takes
	// the same road, but it never enters the catalog.
	if b.routeProxyWorkloadMethod(method, params) {
		return
	}
	if method == noderec.NotifyNodeActivity {
		b.routeNodeActivity(params)
		return
	}
	// When the proxy announces a (re)bound port — notably its restored port
	// on startup — steer it clear of any running engine's port. Dispatched
	// on a separate goroutine: the corrective set-port round-trips through
	// this same proxy-reader goroutine, so calling it inline would deadlock.
	if method == "ready" {
		var rp proxyReadyParams
		if err := json.Unmarshal(params, &rp); err == nil && rp.Port > 0 {
			go b.reconcileProxyPortOnReady(rp.Port)
		}
		// A restarted proxy comes up with no priority list; re-push the cached
		// one so scheduler-driven ordering survives a proxy respawn.
		go b.repushPriority("ollama")
		go b.reconcileTelemetry()
	}
	b.proxyMu.Lock()
	subscribed := b.proxySubscribed
	b.proxyMu.Unlock()
	if !subscribed {
		return
	}
	if err := b.codec.Notify("proxy:"+method, params); err != nil {
		slog.Warn("forward proxy notification failed", "method", method, "err", err)
	}
}

// routeNodeActivity relays a proxy's liveness report about a peer down to the
// node-scanner, which uses it to keep a node that is busy serving inference
// rather than evicting it for failing a probe it had no CPU to answer.
//
// It is consumed here rather than forwarded to clients: this is discovery input,
// not a proxy control-plane event, and no client has any use for it. The handoff
// is a non-blocking queue push (reportNodeActivity), so this stays on the proxy
// reader goroutine without letting a wedged scanner stall it.
func (b *Broker) routeNodeActivity(params json.RawMessage) {
	var p noderec.NodeActivityParams
	if err := json.Unmarshal(params, &p); err != nil || p.HostUUID == "" {
		return
	}
	sp := b.getScanner()
	if sp == nil {
		return
	}
	sp.reportNodeActivity(p.HostUUID, time.Now().Add(-clampActivityAge(p.MSSince)))
}

// clampActivityAge turns a reported age in milliseconds into a duration, bounded
// at both ends.
//
// The value crosses a process boundary, and the arithmetic is the fragile part: a
// large enough figure overflows the multiplication into a negative duration,
// which would place the observation in the FUTURE and vouch for the node forever.
// A negative input does the same directly. Neither is reachable from today's
// producers, which derive the value from time.Since — which is exactly why it is
// worth pinning here rather than relying on that staying true.
func clampActivityAge(msSince int64) time.Duration {
	if msSince <= 0 {
		return 0
	}
	// Compared before the multiplication, which is the operation that overflows.
	if msSince > int64(activityAgeCeiling/time.Millisecond) {
		return activityAgeCeiling
	}
	return time.Duration(msSince) * time.Millisecond
}

// activityAgeCeiling is far past any age the scanner still treats as fresh, so
// clamping to it cannot turn a stale report into a live one.
const activityAgeCeiling = time.Hour

// proxyWorkloadMethods is the set of workload notifications the broker
// recognizes coming off the proxy. The proxy only produces the lifecycle
// events today; workloads:remove is included so a future producer's
// removals route the same way rather than leaking onto the proxy:<event>
// client stream.
var proxyWorkloadMethods = map[string]bool{
	"workload:submitted": true,
	"workload:started":   true,
	"workload:completed": true,
	"workload:errored":   true,
	"workloads:remove":   true,
}

// routeProxyWorkload stamps the local node id onto a local-origin workload
// event, forwards it to the workload-manager's stdin for cluster broadcast,
// and echoes it to subscribed clients so a client's view includes local
// workloads alongside the peer-origin ones the manager relays. The proxy
// keeps emitting regardless of whether a manager is present, so the echo
// still happens with no manager supervised (the broadcast simply doesn't).
func (b *Broker) routeProxyWorkload(method string, params json.RawMessage) {
	stamped := stampNodeID(params, b.nodeID)
	// Update the authoritative store (and echo to clients / fan to the
	// scheduler) BEFORE forwarding to the workload-manager, so the store is
	// never staler than what the manager has broadcast. Rehydration snapshots
	// the store on a manager restart; a forward-first ordering could let the
	// manager broadcast a terminal, then a restart replay the store's not-yet-
	// updated running over it. A lifecycle event becomes a workloads:upsert (the
	// same translation the manager applies to peer-origin lifecycle events, spec
	// 7.0); a removal stays a removal.
	if method == "workloads:remove" {
		b.emitWorkloadEventProvenance("workloads:remove", stamped, workloadLocalProxy, noSightingGuard)
	} else {
		b.emitWorkloadEventProvenance("workloads:upsert", stamped, workloadLocalProxy, noSightingGuard)
	}
	if wm := b.getWorkloadMgr(); wm != nil {
		if err := wm.Forward(method, stamped); err != nil {
			slog.Warn("failed to forward workload event to workload-manager", "method", method, "err", err)
		}
	} else {
		slog.Debug("no workload-manager supervised; workload event not broadcast", "method", method)
	}
}

// routeProxyWorkloadMethod routes a workload-related notification published
// by one of the three inference proxies, and reports whether it handled it.
//
// A lifecycle event or a removal goes into the catalog and out to the
// cluster; a live progress frame goes into the live view of its job and out
// to the cluster, but never into the catalog — it is a snapshot of a running
// request, not a state transition.
//
// All four proxies publish both kinds, so the routing is shared: a frame
// that only the Ollama proxy's path recognised would leave the LM Studio and
// oMLX jobs without a live view.
func (b *Broker) routeProxyWorkloadMethod(method string, params json.RawMessage) bool {
	switch {
	case proxyWorkloadMethods[method]:
		b.routeProxyWorkload(method, params)
		return true
	case method == methodProgress:
		b.routeProxyProgress(params)
		return true
	default:
		return false
	}
}

// routeProxyProgress handles a live progress frame published by a local
// proxy: it merges the frame into this node's view of the job and hands the
// frame to the workload-manager, which broadcasts it to every pinned peer.
//
// A frame that carries no origin is stamped with this node's id — the same
// way the broker stamps `originatedFrom` onto a workload lifecycle event. The
// proxy that received the request cannot know it is the origin of a job it
// forwarded onward, but this broker is the origin's own broker for a job it
// serves, so its id is the origin. The STAMPED frame is the one broadcast,
// so every member of the cluster keys the live view by the same origin.
//
// A frame that already carries an origin is left alone: the serving node's
// broker must not re-stamp a peer's job with its own id.
//
// The frame never enters the workload catalog — it is a snapshot of a
// running request, not a state transition — and it is forwarded unchanged, so
// each peer merges the facts this node measured with the facts it measured
// itself.
func (b *Broker) routeProxyProgress(params json.RawMessage) {
	var frame inferencemetrics.ProgressFrame
	if err := json.Unmarshal(params, &frame); err != nil || frame.JobID == "" {
		slog.Debug("dropping malformed progress frame", "err", err)
		return
	}
	// A frame that names no engine cannot be told apart from another
	// engine's job with the same id, so it joins no job: it is dropped
	// here and never broadcast.
	if frame.Engine == "" {
		slog.Debug("dropping progress frame with no engine", "job_id", frame.JobID)
		return
	}
	frame = stampProgressOrigin(frame, b.nodeID)
	b.ingestProgress(frame)
	stamped, err := json.Marshal(frame)
	if err != nil {
		slog.Debug("dropping unserializable progress frame", "err", err)
		return
	}
	if wm := b.getWorkloadMgr(); wm != nil {
		if err := wm.Forward(methodProgress, stamped); err != nil {
			slog.Warn("failed to forward progress frame to workload-manager", "err", err)
		}
	} else {
		slog.Debug("no workload-manager supervised; progress frame not broadcast")
	}
}

// stampNodeID fills in the origin node id on a workload notification when
// the producer left it empty, the way the proxy does (it has no canonical
// node id). Lifecycle events carry the id inside params.workloadInfo;
// removals carry it at the top level. The params are manipulated as generic
// JSON so the broker doesn't duplicate (and risk drifting from) the
// Workload schema, and an already-populated id is left untouched. On any
// shape it doesn't recognize it forwards the params unchanged.
func stampNodeID(params json.RawMessage, nodeID string) json.RawMessage {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(params, &envelope); err != nil {
		return params
	}
	if wiRaw, ok := envelope["workloadInfo"]; ok {
		var wi map[string]json.RawMessage
		if err := json.Unmarshal(wiRaw, &wi); err != nil {
			return params
		}
		// The Workload's origin lives under originatedFrom (spec 6); the
		// removal disambiguator (else branch) carries the same originatedFrom
		// field at the top level.
		if !setNodeIDIfEmpty(wi, "originatedFrom", nodeID) {
			return params
		}
		newWI, err := json.Marshal(wi)
		if err != nil {
			return params
		}
		envelope["workloadInfo"] = newWI
	} else if !setNodeIDIfEmpty(envelope, "originatedFrom", nodeID) {
		return params
	}
	out, err := json.Marshal(envelope)
	if err != nil {
		return params
	}
	return out
}

// setNodeIDIfEmpty sets m[key] to nodeID when it is absent or an empty
// string, returning whether it modified the map. Both the Workload origin
// (nested under workloadInfo) and the removal disambiguator (top level) use
// the "originatedFrom" key.
func setNodeIDIfEmpty(m map[string]json.RawMessage, key, nodeID string) bool {
	if cur, ok := m[key]; ok {
		var s string
		if json.Unmarshal(cur, &s) == nil && s != "" {
			return false
		}
	}
	raw, err := json.Marshal(nodeID)
	if err != nil {
		return false
	}
	m[key] = raw
	return true
}

func (b *Broker) readLoop(ctx context.Context) error {
	// codec.Read() blocks on stdin, so we run it on its own goroutine and
	// select against ctx.Done(). Otherwise a SIGINT/SIGTERM (which cancels
	// ctx) would leave us parked in Read until a line or EOF arrived on
	// stdin — Serve would never return, its deferred worker teardown would
	// never run, and the broker would appear to hang on Ctrl+C.
	type readResult struct {
		msg *Message
		err error
	}
	reads := make(chan readResult)
	go func() {
		for {
			msg, err := b.codec.Read()
			select {
			case reads <- readResult{msg: msg, err: err}:
			case <-ctx.Done():
				return
			}
			// EOF is terminal (stream closed); other errors are per-line
			// (e.g. a bad JSON frame) and the next Read advances past them.
			if err == io.EOF {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case r := <-reads:
			if r.err != nil {
				if r.err == io.EOF || ctx.Err() != nil {
					return nil
				}
				var pm *jsonrpc.ProtocolMismatchError
				if stderrors.As(r.err, &pm) {
					slog.Error("JSON-RPC protocol mismatch", "err", r.err)
					return nil
				}
				slog.Warn("JSON-RPC read error", "err", r.err)
				continue
			}
			b.handleMessage(r.msg)
			if ctx.Err() != nil {
				return nil
			}
		}
	}
}

// forwardLogLevel pushes an already-validated log level down to every
// running child subprocess over its stdin. Each child applies it through
// the shared applog stdin handler. Failures are logged per-child but
// never propagated: a child that won't take the new level (e.g. its pipe
// is mid-teardown, or it never started) must not fail the caller's
// log/set-level request, which has already succeeded for the broker
// itself. Each handle is read through its workersMu-guarded getter because
// a supervisor may swap it (on a restart) concurrently with this call.
func (b *Broker) forwardLogLevel(level string) {
	if s := b.getScanner(); s != nil {
		if err := s.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to scanner", "err", err)
		}
	}
	if n := b.getNodeInfo(); n != nil {
		if err := n.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to node-info", "err", err)
		}
	}
	if p := b.getProxy(); p != nil {
		if err := p.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to proxy", "err", err)
		}
	}
	if p := b.getLMStudioProxy(); p != nil {
		if err := p.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to lmstudio-proxy", "err", err)
		}
	}
	if p := b.getOMLXProxy(); p != nil {
		if err := p.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to omlx-proxy", "err", err)
		}
	}
	if p := b.getLlamaCPPProxy(); p != nil {
		if err := p.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to llamacpp-proxy", "err", err)
		}
	}
	if wm := b.getWorkloadMgr(); wm != nil {
		if err := wm.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to workload-manager", "err", err)
		}
	}
	if ep := b.getErrors(); ep != nil {
		if err := ep.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to nvpair-errors", "err", err)
		}
	}
	if em := b.getEngineMgr(); em != nil {
		if err := em.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to engine-manager", "err", err)
		}
	}
	if mn := b.getManualNodes(); mn != nil {
		if err := mn.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to manual-nodes", "err", err)
		}
	}
	if st := b.getSettings(); st != nil {
		if err := st.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to settings", "err", err)
		}
	}
	if cm := b.getClusterMgr(); cm != nil {
		if err := cm.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to cluster-manager", "err", err)
		}
	}
	if sc := b.getScheduler(); sc != nil {
		if err := sc.SetLogLevel(level); err != nil {
			slog.Warn("failed to forward log/set-level to scheduler", "err", err)
		}
	}
}

// forwardClusterManagerNotification is the hook startClusterManager invokes on
// the manager's reader goroutine for every notification it emits. The
// cluster-manager's events (cluster:invite-received, cluster:identity-changed,
// nodes:changed, ...) are low-volume, important push events with no opt-in
// stream, so they are relayed to the client verbatim. errors:report /
// errors:clear are routed into the nvpair-errors pipeline (the broker now
// supervises it) rather than dropped.
func (b *Broker) forwardClusterManagerNotification(method string, params json.RawMessage) {
	if reservedInspectionNotification(method) {
		return
	}
	if method == "cluster:pairing-completed" {
		if err := b.associatePairedManualNodes(params); err != nil {
			slog.Warn("failed to persist pairing cleanup association", "err", err)
		}
		return // broker-internal lifecycle metadata, not renderer peer identity
	}
	if b.dispatchErrorsNotif("cluster-manager", method, params) {
		return
	}
	if err := b.codec.Notify(method, params); err != nil {
		slog.Warn("forward cluster-manager notification failed", "method", method, "err", err)
	}
	// When this node's cluster identity is (re)established — cluster:create,
	// adopt-on-join, or cleared by cluster:leave — persist it to nvpair-node-settings
	// (the durable home restoreClusterIdentity reads on next startup) and converge
	// this node's advertised cluster identity. The cluster-scoped workers pick the
	// membership change up themselves; see applyClusterIdentityChange.
	if method == "cluster:identity-changed" {
		var id struct {
			ClusterID           string `json:"clusterId"`
			ClusterFriendlyName string `json:"clusterFriendlyName"`
		}
		if err := json.Unmarshal(params, &id); err != nil {
			slog.Warn("cluster:identity-changed had undecodable params; not persisting", "err", err)
		} else {
			b.persistClusterIdentity(id.ClusterID, id.ClusterFriendlyName)
		}
		b.applyClusterIdentityChange()
	}
	// A pairing or removal changed the pin set. The cluster-scoped workers read
	// their gates live and need nothing, but the node-scanner caches a per-peer
	// trusted annotation it can only otherwise refresh when that peer's mDNS
	// record moves — which a peer already advertising when we joined never does.
	if method == "cluster:trust-changed" {
		b.applyClusterTrustChange()
	}
}

// applyClusterTrustChange re-derives the scanner's per-peer trust annotation
// after nvpair-cluster-manager reports a pin-set change. Fire-and-forget on its
// own goroutine, for the same reason as applyClusterIdentityChange: it is a
// bounded-but-blocking RPC and the caller is the cluster-manager's reader.
//
// node-info is pushed here too, not only from applyClusterIdentityChange: a pin
// on its own can decide membership (a cluster dir predating admission.json is
// clustered on pins alone — see clustertrust.Mesh), so this event can change the
// principal we publish without any identity change being reported. Peers now
// read that value over HTTP in preference to our mDNS record, so it must not have
// fewer refresh triggers than the record does — otherwise a peer converges on a
// principal we have already stopped advertising.
func (b *Broker) applyClusterTrustChange() {
	b.withdrawUnauthorizedInventory()
	b.updateRuns.signal()
	slog.Info("cluster pin set changed; re-deriving peer trust")
	if sc := b.getScanner(); sc != nil {
		go sc.reloadTrust()
	}
	go b.pushClusterIdentityToNodeInfo()
	go b.refreshManualNodesTrust()
}

// forwardWorkloadManagerNotification is the hook startWorkloadManager
// invokes on the manager's reader goroutine for every notification it emits
// on stdout. The manager translates peer-origin lifecycle events into
// workloads:upsert and peer-origin removals into workloads:remove (spec
// 7.0); those are relayed to subscribed clients verbatim. It relays a peer's
// live progress frame as workloads:progress, which is merged into this
// node's live view of the job and pushed to the subscribed clients. Its
// startup "ready" (and anything else) is internal and dropped.
func (b *Broker) forwardWorkloadManagerNotification(method string, params json.RawMessage) {
	switch method {
	case "workloads:upsert", "workloads:remove":
		b.emitWorkloadEvent(method, params)
	case methodWorkloadsProgress:
		// A live frame a peer relayed. It is merged into this node's view
		// of the job — never into the catalog — and never handed back to
		// the workload-manager: the peer that sent it has already fanned
		// it out to the cluster, and re-broadcasting it would loop.
		var frame inferencemetrics.ProgressFrame
		if err := json.Unmarshal(params, &frame); err != nil || frame.JobID == "" {
			slog.Debug("dropping malformed relayed progress frame", "err", err)
			return
		}
		// A relayed frame carries the origin its publishing broker stamped,
		// so it is merged under the same key every member of the cluster
		// uses. A frame that somehow arrives without one is stamped with
		// this node's id, the same rule the local path applies.
		b.ingestProgress(stampProgressOrigin(frame, b.nodeID))
	default:
		slog.Debug("ignoring workload-manager notification", "method", method)
	}
}

// ingestProgress merges a live frame into this node's view of the job and
// pushes the merged view to the clients subscribed to the workload stream.
//
// The merge is field by field: a frame that carries only what PAIR measured
// leaves the engine's own reading alone, and a frame that carries only the
// engine's reading leaves PAIR's own numbers alone. The push is the merged
// view, not the frame, so a client always sees the fullest picture the node
// has of that job.
func (b *Broker) ingestProgress(frame inferencemetrics.ProgressFrame) {
	merged, ok := b.liveViews().merge(frame)
	if !ok {
		return
	}
	b.workloadsMu.Lock()
	subscribed := b.workloadsSubscribed
	b.workloadsMu.Unlock()
	if !subscribed {
		return
	}
	if err := b.codec.Notify(methodWorkloadsProgress, merged); err != nil {
		slog.Warn("emit workloads:progress failed", "err", err)
	}
}

// emitWorkloadEvent applies a workloads:* notification to the authoritative
// store and, only when it is a real forward change, fans it to the scheduler
// and re-emits it to a subscribed client. This entry point handles remote
// claims; local proxy reports enter the same provenance-aware emitter with
// local authority instead. Dropping stale/regressive upserts at the
// store is what stops an out-of-order "running" (arriving after a workload's
// terminal event) from resurrecting it on the client stream and in the
// scheduler's view. The stream is off by default, so an unsubscribed client
// still sees nothing — but the store is always kept current.
//
// The whole apply→fan→notify sequence is serialized by workloadEmitMu so the
// client-visible order matches the applied order even when the node-loss sweep
// (a separate goroutine) races a relayed event for the same workload.
func (b *Broker) emitWorkloadEvent(method string, params json.RawMessage) {
	b.emitWorkloadEventProvenance(method, params, workloadRemote, noSightingGuard)
}

// emitWorkloadEventInferred is emitWorkloadEvent for a locally-inferred
// transition — the node-loss sweep guessing a departed node's jobs failed. It
// records the state as inferred so a later authoritative event from the origin
// (e.g. the node was only briefly unreachable) reconciles it away.
func (b *Broker) emitWorkloadEventInferred(method string, params json.RawMessage) {
	b.emitWorkloadEventProvenance(method, params, workloadInferred, noSightingGuard)
}

// emitWorkloadEventStale is emitWorkloadEventInferred for the staleness sweep,
// which selects its candidates before it applies them. seenAt is the sighting the
// decision was based on: if the origin has spoken about this workload since, the
// guess is already known to be wrong and is dropped rather than briefly showing
// running work as failed.
func (b *Broker) emitWorkloadEventStale(method string, params json.RawMessage, seenAt time.Time) {
	b.emitWorkloadEventProvenance(method, params, workloadInferred, seenAt)
}

// noSightingGuard means "apply without a sighting check". The staleness and
// manual deadline sweeps guard against new sightings. A stored record
// always carries a real sighting.
var noSightingGuard time.Time

// Provenance comes from the supervised worker path, never a payload's origin
// field. Local proxies report what they actually routed; discovery proof refresh
// is asynchronous and must not suppress those reports or change participant IDs.
// These jobs remain subject to the same node-loss and withdrawal sweeps.
type workloadProvenance uint8

const (
	workloadRemote workloadProvenance = iota
	workloadLocalProxy
	workloadInferred
)

func (b *Broker) emitWorkloadEventProvenance(method string, params json.RawMessage, source workloadProvenance, unchangedSince time.Time) {
	b.workloadEmitMu.Lock()
	defer b.workloadEmitMu.Unlock()

	if b.applyWorkloadEvent(method, params, source, unchangedSince) {
		b.emitAppliedWorkloadEvent(method, params)
	}
}

// emitAppliedWorkloadEvent fans out a committed transition under workloadEmitMu.
func (b *Broker) emitAppliedWorkloadEvent(method string, params json.RawMessage) {
	b.recomputeDemand()
	b.recomputeSchedulingDemand()

	// The scheduler is fanned every real transition (independent of the
	// external client's opt-in) so it can keep its own catalog.
	b.fanWorkloadToScheduler(method, params)

	b.workloadsMu.Lock()
	subscribed := b.workloadsSubscribed
	b.workloadsMu.Unlock()
	if !subscribed {
		return
	}
	if err := b.codec.Notify(method, params); err != nil {
		slog.Warn("emit workloads event failed", "method", method, "err", err)
	}
}

// fanWorkloadToScheduler forwards a workloads:upsert/remove notification to the
// scheduler child verbatim. A no-op when no scheduler is running.
func (b *Broker) fanWorkloadToScheduler(method string, params json.RawMessage) {
	b.schedulerFeedMu.Lock()
	defer b.schedulerFeedMu.Unlock()

	sc := b.getScheduler()
	if sc == nil {
		return
	}
	if err := sc.Notify(method, params); err != nil {
		slog.Warn("fan workload event to scheduler failed", "method", method, "err", err)
	}
}

// workloadsInitialResult is the workloads:get-initial response: the store's
// full-fidelity snapshot as a list of workloadInfo objects (the same shape
// carried inside each workloads:upsert), so a client can key them however it
// likes.
type workloadsInitialResult struct {
	Workloads []json.RawMessage `json:"workloads"`
}

// applyWorkloadEvent folds a workloads:* notification into the authoritative
// store and reports whether it was a real change worth propagating. A
// workloads:upsert is merged by the store's monotonic rule (stale/regressive
// or duplicate events return false, so they're neither fanned nor forwarded);
// a workloads:remove drops the entry and always propagates. Malformed or
// id-less params are ignored (false). Callers hold workloadEmitMu.
func (b *Broker) applyWorkloadEvent(method string, params json.RawMessage, source workloadProvenance, unchangedSince time.Time) bool {
	switch method {
	case "workloads:upsert":
		var env struct {
			WorkloadInfo json.RawMessage `json:"workloadInfo"`
		}
		if err := json.Unmarshal(params, &env); err != nil || len(env.WorkloadInfo) == 0 {
			return false
		}
		in, ok := workloadstore.ParseIncoming(env.WorkloadInfo)
		if !ok {
			return false
		}
		// Remote claims cannot establish active state against known previews.
		// Local proxy reports are authoritative even during a proof refresh;
		// terminal events from either source can still retire existing state.
		if source == workloadRemote && !workloadstore.IsTerminal(in.State) && (b.onlyUnprovenWorkloadInventory(in.Origin) || b.onlyUnprovenWorkloadInventory(in.ScheduledOn)) {
			return false
		}
		if source == workloadInferred {
			if !unchangedSince.IsZero() {
				return b.workloads.ApplyInferredUnchangedSince(in, unchangedSince)
			}
			return b.workloads.ApplyInferred(in)
		}
		if !b.workloads.Apply(in) {
			return false
		}
		// The merge was accepted, so this is the one authoritative statement
		// about this workload. A duplicate — the workload-manager's heartbeat
		// re-assert, a peer's backfill — is rejected by the store above and
		// never reaches the accumulator, and the inferred path above returns
		// before this point, so the node-loss sweep's synthesized failure
		// never counts either.
		b.recordNodeMetrics(env.WorkloadInfo)
		// A terminal event retires the job's live view: the job is over, so
		// no frame that arrives after this may bring it back to life. The
		// rule names the job the way the frames do — the origin, the engine
		// and the job id — and the run id tells a recycled job id from the
		// job it replaced.
		if workloadstore.IsTerminal(in.State) {
			b.liveViews().retire(retiredRule{
				origin: in.Origin,
				engine: in.Engine,
				runID:  in.RunID,
				jobID:  in.ID,
			})
		}
		return true
	case "workloads:remove":
		var rm struct {
			WorkloadID     string `json:"workloadId"`
			OriginatedFrom string `json:"originatedFrom"`
		}
		if err := json.Unmarshal(params, &rm); err != nil || rm.WorkloadID == "" {
			return false
		}
		// A removal retires the job too. The removal wire carries the
		// origin (the workload's `originatedFrom`) but no engine and no
		// run id, so the rule retires the job on every engine of that
		// origin; without an origin it retires the job wherever it ran.
		b.workloads.Remove(rm.OriginatedFrom, rm.WorkloadID)
		b.liveViews().retire(retiredRule{
			origin: rm.OriginatedFrom,
			jobID:  rm.WorkloadID,
		})
		return true
	default:
		return false
	}
}

// failWorkloadsForNode marks every non-terminal workload pinned to a lost node
// as failed. The caller supplies the departure signal: scanner liveness
// eviction, explicit removal or retirement. Timed manual probe loss instead
// uses a per-job guard. The broker synthesizes a workloads:upsert
// transition to "failed" for each affected workload, clearing the stale
// "in progress" line while keeping the entry in clients' history.
//
// A workload is affected if the departed node is either its origin
// (originatedFrom — the node that submitted it) or its executor (scheduledOn —
// the node that was running it). nodeUUID is the stable per-host UUID; the
// broker stamps that same value as originatedFrom and the proxy records it as
// scheduledOn, so the three correlate directly regardless of a
// hostname change. nodeName is the display hostname, used only in the error
// message. The caller fires this only after the node's final directory claim is
// gone (a surviving manual claim means the node is still present).
//
// The transition is applied as INFERRED (emitWorkloadEventInferred): a guess
// this node made from a discovery miss, not the origin's authoritative truth.
// That provenance is what makes this safe against a wrong guess — the sweep is
// deliberately local (does NOT re-broadcast to peers), and it is reconciled by
// the origin's authoritative re-sync (the workload-manager heartbeat re-asserts
// each node's own active + recently-terminal workloads). So if node B evicts
// node A over a transient partition and infers A's jobs failed, A's next re-sync
// carries its authoritative state and the store's provenance-aware merge
// overrides B's inferred guess — un-sticking it. If A is truly gone, nothing
// overrides the guess and it stands. The origin is the single writer and the
// convergence authority; this sweep only supplies a fast, provisional local
// answer in the gap before the next re-sync or lifecycle event. When this node
// is the origin, discovery recovery alone does not correct the guess: this
// broker needs another local proxy event, normally the job's actual ending.
func (b *Broker) failWorkloadsForNode(nodeUUID, nodeName string) {
	if nodeUUID == "" {
		return
	}
	now := time.Now()
	// Match workloads by the stable HostUUID (what the proxy stamps as
	// originatedFrom / scheduledOn); the hostname is display only, so
	// use it in the error message but fall back to the UUID if it's absent.
	display := nodeName
	if display == "" {
		display = nodeUUID
	}
	errMsg := fmt.Sprintf("node %s went offline", display)

	// Snapshot the still-live workloads pinned to this node, then synthesize a
	// terminal transition for each, applied as inferred. An inferred failed
	// marks the running record terminal locally (so it leaves the next
	// ActiveForNode sweep), but yields to the origin's authoritative re-sync if
	// the node was only briefly unreachable.
	var failed []json.RawMessage
	for _, wl := range b.workloads.ActiveForNode(nodeUUID) {
		if params := markWorkloadFailed(wl.Info, now, errMsg); params != nil {
			failed = append(failed, params)
		}
	}

	if len(failed) == 0 {
		return
	}
	slog.Info("marking in-flight workloads failed for departed node", "node", display, "uuid", nodeUUID, "count", len(failed))
	for _, params := range failed {
		// Inferred: a guess this node made from a discovery miss. If the node
		// was only briefly unreachable, its authoritative re-sync reconciles
		// these back to their real state; if it's truly gone, the guess stands.
		b.emitWorkloadEventInferred("workloads:upsert", params)
	}
}

// Workload staleness sweep tuning.
//
// The origin's workload-manager re-asserts every one of its own non-terminal
// workloads to every peer on a fixed heartbeat (30s at the time of writing;
// duplicated here as a number rather than imported because it is a private
// constant of that binary). So for a workload we believe is running on another
// node, continued silence across many consecutive heartbeats means the origin no
// longer considers it active — it finished and we lost every copy of the
// terminal, or the origin stopped running.
//
// The window is deliberately generous: ten missed re-assertions rather than two,
// because the cost of waiting is a stale line for a few minutes while the cost of
// being hasty is briefly mislabelling a genuinely running remote job. A wrong
// guess is self-correcting either way — the sweep applies an INFERRED terminal,
// which the origin's next authoritative event overrides.
const (
	workloadOriginSilenceTimeout = 5 * time.Minute
	workloadStaleSweepInterval   = 60 * time.Second
)

// runStaleWorkloadSweep periodically retires remote-origin workloads whose origin
// has gone silent about them. It is the backstop that bounds how long a lost
// terminal event can display as in-flight: every other path in the workload
// pipeline is push-only, so without this a single dropped completed/errored
// leaves the line running until the process restarts.
func (b *Broker) runStaleWorkloadSweep(ctx context.Context) {
	ticker := time.NewTicker(workloadStaleSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.failStaleForeignWorkloads(workloadOriginSilenceTimeout)
		}
	}
}

// failStaleForeignWorkloads marks every remote-origin non-terminal workload the
// origin has not re-asserted within workloadOriginSilenceTimeout as failed.
//
// This is the same synthesized transition the node-loss sweep applies, for the
// same reason and with the same provenance, but triggered by a different signal:
// failWorkloadsForNode fires when a node leaves discovery, whereas this fires
// when a node is still present yet has stopped mentioning a workload we think it
// is running. Neither can substitute for the other — a peer whose delivery to us
// is failing stays happily in discovery.
// staleAfter is a parameter rather than the constant so a test can drive the
// boundary without waiting on the wall clock.
func (b *Broker) failStaleForeignWorkloads(staleAfter time.Duration) {
	stale := b.workloads.StaleForeign(b.nodeID, staleAfter)
	if len(stale) == 0 {
		return
	}
	now := time.Now()
	names := b.nodeDisplayNames()
	for _, wl := range stale {
		display := wl.Origin
		if name, ok := names[wl.Origin]; ok && name != "" {
			display = name
		}
		params := markWorkloadFailed(wl.Info, now, fmt.Sprintf("node %s stopped reporting this workload", display))
		if params == nil {
			continue
		}
		slog.Info("retiring workload the origin stopped reporting",
			"id", wl.ID, "origin", wl.Origin, "state", wl.State,
			"silentFor", now.Sub(wl.LastSeen))
		// Inferred, so the origin's next authoritative event wins if it turns out
		// to still be running and merely unable to reach us — and guarded on the
		// sighting this decision came from, so an origin that spoke up between the
		// selection above and this apply is not overwritten by a guess that is
		// already known to be wrong.
		b.emitWorkloadEventStale("workloads:upsert", params, wl.LastSeen)
	}
}

// nodeDisplayNames maps node UUID to advertised hostname for user-facing error
// text. Built once per sweep rather than per record: Snapshot projects and sorts
// the whole directory on every call, and a sweep can touch many records at once.
// A UUID missing from the map (a peer that has since left) falls back to itself.
func (b *Broker) nodeDisplayNames() map[string]string {
	if b.store == nil {
		return nil
	}
	nodes := b.store.Snapshot()
	names := make(map[string]string, len(nodes))
	for _, n := range nodes {
		if n.HostUUID != "" && n.Name != "" {
			names[n.HostUUID] = n.Name
		}
	}
	return names
}

// markWorkloadFailed rewrites a stored workloadInfo into a terminal "failed"
// transition and wraps it in the workloads:upsert params envelope. It edits
// the object as generic JSON — setting state/completedAt/error and leaving
// every other field (id, model, engine, originatedFrom, scheduledOn,
// createdAt, startedAt, requesterId) untouched — so the broker never
// duplicates the Workload schema. Returns nil if the stored info can't be
// parsed or re-marshaled.
//
// It takes a time.Time and converts to epoch ms itself: this is the only place
// that serializes the Workload wire format, so it is the only place that should
// know the format's representation. Callers stay in time.Time.
func markWorkloadFailed(info json.RawMessage, completedAt time.Time, errMsg string) json.RawMessage {
	var wi map[string]json.RawMessage
	if err := json.Unmarshal(info, &wi); err != nil {
		return nil
	}
	set := func(key string, v any) {
		if raw, err := json.Marshal(v); err == nil {
			wi[key] = raw
		}
	}
	set("state", "failed")
	set("completedAt", completedAt.UnixMilli())
	set("error", errMsg)
	newWI, err := json.Marshal(wi)
	if err != nil {
		return nil
	}
	env, err := json.Marshal(map[string]json.RawMessage{"workloadInfo": newWI})
	if err != nil {
		return nil
	}
	return env
}

func (b *Broker) handleMessage(msg *Message) {
	if msg.Method == applog.SetLevelMethod {
		resolved, err := applog.HandleSetLevelParams(msg.Params)
		if msg.IsRequest() {
			if err != nil {
				b.codec.RespondError(msg.ID, -32602, err.Error())
				return
			}
			b.codec.Respond(msg.ID, map[string]string{"level": resolved})
		}
		if err != nil {
			slog.Warn("log/set-level rejected", "err", err)
		} else {
			slog.Info("log level changed", "level", resolved)
			// The broker fans the (validated) level out to every child it
			// supervises so a single log/set-level call adjusts the whole
			// process tree, not just the broker. Done after the caller's
			// response is on the wire; child forwarding is best-effort.
			b.forwardLogLevel(resolved)
		}
		return
	}

	if !msg.IsRequest() {
		if msg.IsNotification() {
			// A client can inject an errors:report the same way a supervised
			// worker emits one on its stdout — surfacing its own operational
			// errors (e.g. a model-pull failure the engine itself doesn't
			// report) through the shared registry that drives errors:update.
			// dispatchErrorsNotif stamps the origin nodeId / timestamp
			// exactly as it does for workers. Every other inbound
			// notification is dropped.
			if msg.Method == methodErrorsReport && b.dispatchErrorsNotif("client", msg.Method, msg.Params) {
				return
			}
			slog.Debug("ignoring incoming notification", "method", msg.Method)
		}
		return
	}

	switch msg.Method {
	case "app:set-info":
		b.handleSetAppInfo(msg)
	case "app:update-reply":
		b.handleAppUpdateReply(msg)
	case "app:get-update-gate":
		go b.handleGetUpdateGate(msg)
	case "app:update-nodes":
		b.handleUpdateNodes(msg)
	case "app:get-update-run":
		b.handleGetUpdateRun(msg)
	case "workers:get-status":
		_ = b.codec.Respond(msg.ID, b.workerSnapshot())
	case "workers:restart":
		b.handleWorkersRestart(msg)
	case "ping":
		if err := b.codec.Respond(msg.ID, PingResult{
			Pong:     true,
			Version:  Version,
			UptimeMS: time.Since(b.startedAt).Milliseconds(),
		}); err != nil {
			log.Printf("failed to respond to ping: %v", err)
		}

	case "version":
		if err := b.codec.Respond(msg.ID, VersionResult{Version: Version}); err != nil {
			log.Printf("failed to respond to version: %v", err)
		}

	case "broker:resync":
		if err := b.handleResync(msg.ID); err != nil {
			log.Printf("failed to respond to broker:resync: %v", err)
		}

	case "discovery:get-nodes":
		if err := b.codec.Respond(msg.ID, GetNodesResult{Nodes: b.desktopNodes()}); err != nil {
			log.Printf("failed to respond to discovery:get-nodes: %v", err)
		}

	case "discovery:subscribe":
		b.subMu.Lock()
		wasSubscribed := b.subscribed
		b.subscribed = true
		b.subMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: true}); err != nil {
			log.Printf("failed to respond to discovery:subscribe: %v", err)
		}
		// On a fresh subscription, push the current snapshot once so the
		// subscriber gets an immediate baseline without a separate
		// discovery:get-nodes round-trip. Sent AFTER the response so the
		// caller sees the ack first. A redundant re-subscribe is a no-op
		// and does not re-emit — the stream is already flowing.
		if !wasSubscribed {
			b.pushNodesChanged()
		}

	case "discovery:unsubscribe":
		b.subMu.Lock()
		b.subscribed = false
		b.subMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: false}); err != nil {
			log.Printf("failed to respond to discovery:unsubscribe: %v", err)
		}

	case "proxy:get-status":
		// Answered locally from the proxy handle's captured state — no
		// round-trip to the proxy. When no proxy is supervised the
		// zero value ({ready:false, port:0}) is a valid "not available"
		// answer, so the method never errors.
		var result ProxyStatusResult
		if p := b.getProxy(); p != nil {
			ready, port := p.Status()
			result.Ready = ready
			result.Port = port
			result.Requests, result.CacheAffinityHits = p.routingStatus()
		}
		if err := b.codec.Respond(msg.ID, result); err != nil {
			log.Printf("failed to respond to proxy:get-status: %v", err)
		}

	case "proxy:subscribe":
		b.proxyMu.Lock()
		wasSubscribed := b.proxySubscribed
		b.proxySubscribed = true
		b.proxyMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: true}); err != nil {
			log.Printf("failed to respond to proxy:subscribe: %v", err)
		}
		// On a fresh subscription replay the proxy's last "ready" payload
		// (if it has come up) as a baseline proxy:ready, so a subscriber
		// learns the port without a separate proxy:get-status. Sent after
		// the ack. A redundant re-subscribe doesn't re-emit.
		if !wasSubscribed {
			if p := b.getProxy(); p != nil {
				if rp := p.ReadyParams(); rp != nil {
					if err := b.codec.Notify("proxy:ready", rp); err != nil {
						slog.Warn("emit baseline proxy:ready failed", "err", err)
					}
				}
			}
		}

	case "proxy:unsubscribe":
		b.proxyMu.Lock()
		b.proxySubscribed = false
		b.proxyMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: false}); err != nil {
			log.Printf("failed to respond to proxy:unsubscribe: %v", err)
		}

	case "engine:get-load-profile", "engine:preview-load-profile", "engine:apply-load-profile":
		go b.handleLoadProfile(msg)

	case "engine:get-settings", "engine:preview-settings", "engine:apply-settings":
		go b.handleEngineSettings(msg)

	case "engine:set-port":
		go b.handleSettingsPortRPC(msg, "")

	case "proxy:set-port":
		go b.handleSettingsPortRPC(msg, "ollama")

	case "lmstudio-proxy:set-port":
		go b.handleSettingsPortRPC(msg, "lmstudio")

	case "lmstudio-proxy:get-status":
		// Answered locally from the lmstudio-proxy handle's captured state,
		// mirroring proxy:get-status. Zero value when none is supervised.
		var result ProxyStatusResult
		if p := b.getLMStudioProxy(); p != nil {
			ready, port := p.Status()
			result.Ready = ready
			result.Port = port
			result.Requests, result.CacheAffinityHits = p.routingStatus()
		}
		if err := b.codec.Respond(msg.ID, result); err != nil {
			log.Printf("failed to respond to lmstudio-proxy:get-status: %v", err)
		}

	case "lmstudio-proxy:subscribe":
		b.proxyMu.Lock()
		wasSubscribed := b.lmstudioProxySubscribed
		b.lmstudioProxySubscribed = true
		b.proxyMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: true}); err != nil {
			log.Printf("failed to respond to lmstudio-proxy:subscribe: %v", err)
		}
		if !wasSubscribed {
			if p := b.getLMStudioProxy(); p != nil {
				if rp := p.ReadyParams(); rp != nil {
					if err := b.codec.Notify("lmstudio-proxy:ready", rp); err != nil {
						slog.Warn("emit baseline lmstudio-proxy:ready failed", "err", err)
					}
				}
			}
		}

	case "lmstudio-proxy:unsubscribe":
		b.proxyMu.Lock()
		b.lmstudioProxySubscribed = false
		b.proxyMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: false}); err != nil {
			log.Printf("failed to respond to lmstudio-proxy:unsubscribe: %v", err)
		}

	case "omlx-proxy:set-port":
		go b.handleSettingsPortRPC(msg, "omlx")

	case "omlx-proxy:get-status":
		var result ProxyStatusResult
		if p := b.getOMLXProxy(); p != nil {
			ready, port := p.Status()
			result.Ready = ready
			result.Port = port
			result.Requests, result.CacheAffinityHits = p.routingStatus()
		}
		if err := b.codec.Respond(msg.ID, result); err != nil {
			log.Printf("failed to respond to omlx-proxy:get-status: %v", err)
		}

	case "omlx-proxy:subscribe":
		b.proxyMu.Lock()
		wasSubscribed := b.omlxProxySubscribed
		b.omlxProxySubscribed = true
		b.proxyMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: true}); err != nil {
			log.Printf("failed to respond to omlx-proxy:subscribe: %v", err)
		}
		if !wasSubscribed {
			if p := b.getOMLXProxy(); p != nil {
				if rp := p.ReadyParams(); rp != nil {
					if err := b.codec.Notify("omlx-proxy:ready", rp); err != nil {
						slog.Warn("emit baseline omlx-proxy:ready failed", "err", err)
					}
				}
			}
		}

	case "omlx-proxy:unsubscribe":
		b.proxyMu.Lock()
		b.omlxProxySubscribed = false
		b.proxyMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: false}); err != nil {
			log.Printf("failed to respond to omlx-proxy:unsubscribe: %v", err)
		}

	case "llamacpp-proxy:set-port":
		go b.handleSettingsPortRPC(msg, "llamacpp")

	case "llamacpp-proxy:get-status":
		var result ProxyStatusResult
		if p := b.getLlamaCPPProxy(); p != nil {
			ready, port := p.Status()
			result.Ready = ready
			result.Port = port
			result.Requests, result.CacheAffinityHits = p.routingStatus()
		}
		if err := b.codec.Respond(msg.ID, result); err != nil {
			log.Printf("failed to respond to llamacpp-proxy:get-status: %v", err)
		}

	case "llamacpp-proxy:subscribe":
		b.proxyMu.Lock()
		wasSubscribed := b.llamacppProxySubscribed
		b.llamacppProxySubscribed = true
		b.proxyMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: true}); err != nil {
			log.Printf("failed to respond to llamacpp-proxy:subscribe: %v", err)
		}
		if !wasSubscribed {
			if p := b.getLlamaCPPProxy(); p != nil {
				if rp := p.ReadyParams(); rp != nil {
					if err := b.codec.Notify("llamacpp-proxy:ready", rp); err != nil {
						slog.Warn("emit baseline llamacpp-proxy:ready failed", "err", err)
					}
				}
			}
		}

	case "llamacpp-proxy:unsubscribe":
		b.proxyMu.Lock()
		b.llamacppProxySubscribed = false
		b.proxyMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: false}); err != nil {
			log.Printf("failed to respond to llamacpp-proxy:unsubscribe: %v", err)
		}

	case "workloads:subscribe":
		b.workloadsMu.Lock()
		b.workloadsSubscribed = true
		b.workloadsMu.Unlock()
		// No baseline: the broker keeps no workload catalog (it's a relay,
		// not the source of truth), so there's nothing to replay. The
		// subscriber sees events from the next local-origin or peer-origin
		// transition onward.
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: true}); err != nil {
			log.Printf("failed to respond to workloads:subscribe: %v", err)
		}

	case "workloads:unsubscribe":
		b.workloadsMu.Lock()
		b.workloadsSubscribed = false
		b.workloadsMu.Unlock()
		if err := b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: false}); err != nil {
			log.Printf("failed to respond to workloads:unsubscribe: %v", err)
		}

	case "workloads:get-initial":
		// Authoritative baseline from the durable store: every current +
		// historic workload as its full workloadInfo, so a (re)connecting or
		// late-subscribing client can seed its view without waiting for the
		// next transition. Ordered by createdAt (see Store.Snapshot).
		snapshot := b.workloads.Snapshot()
		if snapshot == nil {
			snapshot = []json.RawMessage{}
		}
		if err := b.codec.Respond(msg.ID, workloadsInitialResult{Workloads: snapshot}); err != nil {
			log.Printf("failed to respond to workloads:get-initial: %v", err)
		}

	case "metrics:get-node-metrics":
		b.handleGetNodeMetrics(msg)

	case "metrics:subscribe":
		b.subscribeNodeMetrics(msg)

	case "metrics:unsubscribe":
		b.unsubscribeNodeMetrics(msg)

	case "node/add", "node/remove", "nodes/list":
		b.relayToManualNodes(msg)

	case "engine:configure-launch":
		_ = b.codec.RespondError(msg.ID, -32601, "use engine:apply-settings for launch configuration")

	case inspectionRequest:
		b.inspectEngineUpdates(msg)

	case "engine:set-reserved-port", "internal:set-reserved-port", inspectionWorkerRequest, inspectionWorkerChanged:
		if err := b.codec.RespondError(msg.ID, -32601, "method not found: "+msg.Method); err != nil {
			log.Printf("failed to reject private engine method %s: %v", msg.Method, err)
		}

	case "engine:subscribe", "engine:unsubscribe":
		b.setEngineSubscription(msg)

	case methodErrorsGetInitial:
		b.handleErrorsGetInitial(msg)

	case methodErrorsClear:
		b.handleErrorsClear(msg)

	case methodErrorsReport:
		b.handleErrorsReport(msg)

	case "telemetry/get-status":
		go b.handleTelemetryGetStatus(msg)

	case "telemetry/start":
		go b.handleTelemetryStart(msg)

	case "telemetry/stop":
		go b.handleTelemetryStop(msg)

	case "telemetry/purge-storage":
		go b.handleTelemetryPurgeStorage(msg)

	case "shutdown":
		if err := b.codec.Respond(msg.ID, nil); err != nil {
			log.Printf("failed to respond to shutdown: %v", err)
		}
		// Respond now means admission, not delivery. Flush the shutdown ack
		// before cancellation aborts this stream, using the existing ingress budget.
		beginTeardown()
		flushCtx, flushCancel := context.WithTimeout(context.Background(), teardownWaitReserving(250*time.Millisecond, enginePreparationReserve+workerCleanupReserve))
		_ = b.codec.Drain(flushCtx)
		flushCancel()
		slog.Info("shutdown requested via JSON-RPC")
		b.cancel()

	default:
		// Any remaining method under the proxy: namespace is relayed
		// verbatim to ollama-proxy (the reserved broker-local ones —
		// proxy:get-status, and the subscription methods — are handled by
		// their own cases above). This makes the broker a thin pass-through
		// for the proxy's whole control plane without enumerating methods.
		// lmstudio-proxy:* and omlx-proxy:* are checked before proxy:* — though
		// the prefixes don't actually overlap (lmstudio-proxy:, omlx-proxy:, proxy:),
		// keeping them first makes the engine namespaces explicit.
		if strings.HasPrefix(msg.Method, "omlx-proxy:") {
			b.relayToOMLXProxy(msg)
			return
		}
		if strings.HasPrefix(msg.Method, "llamacpp-proxy:") {
			b.relayToLlamaCPPProxy(msg)
			return
		}
		if strings.HasPrefix(msg.Method, "lmstudio-proxy:") {
			b.relayToLMStudioProxy(msg)
			return
		}
		if strings.HasPrefix(msg.Method, "proxy:") {
			b.relayToProxy(msg)
			return
		}
		if strings.HasPrefix(msg.Method, "engine:") {
			b.relayToEngine(msg)
			return
		}
		if strings.HasPrefix(msg.Method, "settings/") {
			b.relayToSettings(msg)
			return
		}
		// cluster:* and nodes:* are the cluster-manager's namespaces; relay
		// them verbatim to nvpair-cluster-manager.
		if strings.HasPrefix(msg.Method, "cluster:") || strings.HasPrefix(msg.Method, "nodes:") {
			b.relayToClusterManager(msg)
			return
		}
		if err := b.codec.RespondError(msg.ID, -32601, fmt.Sprintf("method not found: %s", msg.Method)); err != nil {
			log.Printf("failed to send error response: %v", err)
		}
	}
}

// relayToProxy forwards a proxy:<method> request to ollama-proxy as
// <method> (prefix stripped) and maps the proxy's response straight back
// to the client. proxy:shutdown is refused — the broker owns the proxy's
// lifecycle, so a client must not be able to kill it out from under us. If
// no proxy is supervised (or it's gone), the client gets a clear error
// rather than a silent hang.
func (b *Broker) relayToProxy(msg *Message) {
	proxyMethod := strings.TrimPrefix(msg.Method, "proxy:")
	if proxyMethod == "shutdown" {
		if err := b.codec.RespondError(msg.ID, -32601, "proxy:shutdown is not allowed; the broker owns the proxy lifecycle"); err != nil {
			log.Printf("failed to respond to proxy:shutdown: %v", err)
		}
		return
	}

	p := b.getProxy()
	if p == nil {
		if err := b.codec.RespondError(msg.ID, -32000, "ollama-proxy not available"); err != nil {
			log.Printf("failed to respond to %s: %v", msg.Method, err)
		}
		return
	}

	result, rpcErr, err := p.Call(context.Background(), proxyMethod, msg.Params)
	switch {
	case err != nil:
		if err := b.codec.RespondError(msg.ID, -32000, fmt.Sprintf("proxy call failed: %v", err)); err != nil {
			log.Printf("failed to respond to %s: %v", msg.Method, err)
		}
	case rpcErr != nil:
		if err := b.codec.RespondError(msg.ID, rpcErr.Code, rpcErr.Message); err != nil {
			log.Printf("failed to relay proxy error for %s: %v", msg.Method, err)
		}
	default:
		if err := b.codec.Respond(msg.ID, result); err != nil {
			log.Printf("failed to relay proxy result for %s: %v", msg.Method, err)
		}
	}
}

// relayToEngine forwards an engine:<method> request to nvpair-engine-manager
// and relays its eventual response to the client. engine-manager's methods
// are already engine:-prefixed, so the method is forwarded verbatim (no
// prefix translation). Unlike the proxy relay it imposes no broker-side
// timeout: engine lifecycle ops (install, model pull, ...) run for minutes
// and report progress via push events, so the broker waits for the real
// response asynchronously rather than fabricating a timeout — meanwhile
// other client requests keep being served on the read-loop goroutine.
func (b *Broker) relayToEngine(msg *Message) {
	go b.relayToEngineNow(msg)
}

func (b *Broker) relayToEngineNow(msg *Message) {
	// Repair and intent RPCs do not probe a listener. The gate predicates
	// cover only methods that can mistake the proxy for the engine.
	if needsOllamaPortGate(msg.Method, msg.Params) && b.ollamaFacadeIsPendingBackend() {
		go func() {
			select {
			case <-b.ollamaPortReady:
				// Recovery opens the general port gate before a best-effort live
				// rebind can finish. Never probe if the proxy still owns :11434.
				if b.ollamaFacadeIsPendingBackend() {
					_ = b.codec.RespondError(msg.ID, -32000, ollamaPendingRefusal)
					return
				}
				b.relayToEngine(msg)
			case <-time.After(rpcWorkerCallTimeout):
				_ = b.codec.RespondError(msg.ID, -32000, "Ollama port setup did not finish; retry")
			}
		}()
		return
	}
	if needsLMStudioPortGate(msg.Method, msg.Params) && b.lmstudioPortOwnershipPending() {
		go func() {
			select {
			case <-b.lmstudioPortReady:
				b.relayToEngine(msg)
			case <-time.After(rpcWorkerCallTimeout):
				_ = b.codec.RespondError(msg.ID, -32000, "LM Studio port setup did not finish; retry")
			}
		}()
		return
	}

	requestedEngine, requestedPort, isEnginePortAssignment := enginePortAssignmentRequest(msg.Method, msg.Params)
	if isEnginePortAssignment {
		finish := b.beginPortOperation(requestedEngine)
		defer finish()
	}
	if isEnginePortAssignment || msg.Method == "engine:stop" || msg.Method == "engine:start" || msg.Method == "engine:restart" || msg.Method == "engine:repair" {
		// The worker retries recovery before its engine lock and checks the
		// broker's grant at doStart. Do not hold settings locks across worker
		// lifecycle calls: their recovery callback needs those same locks.
		defer b.refreshCachedSettings()
	}
	isOllamaPortAssignment := isEnginePortAssignment && requestedEngine == "ollama"
	if isEnginePortAssignment && b.rejectOllamaHostAliasPort(msg, requestedPort, requestedEngine) {
		return
	}
	if isOllamaPortAssignment && requestedPort == managedOllamaFacadePort && b.managedOllamaFacade.Load() {
		if err := b.codec.RespondError(msg.ID, -32000, "port 11434 is reserved by the managed Ollama proxy; choose another backend port or disable managed port ownership and restart NVPAIR"); err != nil {
			log.Printf("failed to reject conflicting Ollama port assignment: %v", err)
		}
		return
	}
	requestedLMStudioPort, isLMStudioSetPort := lmstudioSetPortRequest(msg.Method, msg.Params)
	if isLMStudioSetPort && requestedLMStudioPort == managedLMStudioFacadePort && b.managedLMStudioFacade.Load() {
		if err := b.codec.RespondError(msg.ID, -32000, "port 1234 is reserved by the managed LM Studio proxy; choose another backend port or disable managed port ownership and restart NVPAIR"); err != nil {
			log.Printf("failed to reject conflicting LM Studio engine:set-port: %v", err)
		}
		return
	}

	em := b.getEngineMgr()
	if em == nil {
		if err := b.codec.RespondError(msg.ID, -32000, "engine-manager not available"); err != nil {
			log.Printf("failed to respond to %s: %v", msg.Method, err)
		}
		return
	}
	// Capture the client's id/method for the async response closure; the
	// read loop allocates a fresh Message per request so these are stable.
	id := msg.ID
	method := msg.Method
	ctx := context.Background()
	var cancel context.CancelFunc
	if isLMStudioModelMutation(method, msg.Params) {
		ctx, cancel = context.WithTimeout(ctx, settings.LMStudioModelRelayBudget)
	}
	switch method {
	case "engine:model-catalog":
		ctx, cancel = context.WithTimeout(ctx, 25*time.Second)
	case "engine:cancel-pull", "engine:remote-cancel-pull":
		ctx, cancel = context.WithTimeout(ctx, engineCancelRelayTimeout)
	case "engine:remote-pull-model":
		ctx, cancel = context.WithTimeout(ctx, enginePullRelayTimeout)
	case "engine:action":
		var p struct {
			Engine string `json:"engine"`
			Action string `json:"action"`
		}
		if json.Unmarshal(msg.Params, &p) == nil {
			if p.Action == "pull_model" {
				ctx, cancel = context.WithTimeout(ctx, enginePullRelayTimeout)
			}
			if p.Engine == "llamacpp" && p.Action == "list_downloaded" {
				ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
			}
		}
	}
	if cancel != nil {
		defer cancel()
	}
	b.trackDownload(em, msg)
	result, rpcErr, err := em.CallNoTimeout(ctx, method, msg.Params)
	b.settleDownload(em, msg, err, rpcErr)
	switch {
	case err != nil:
		if e := b.codec.RespondError(id, -32000, fmt.Sprintf("engine call failed: %v", err)); e != nil {
			log.Printf("failed to relay engine error for %s: %v", method, e)
		}
	case rpcErr != nil:
		if e := b.codec.RespondError(id, rpcErr.Code, rpcErr.Message); e != nil {
			log.Printf("failed to relay engine error for %s: %v", method, e)
		}
	default:
		if isOllamaPortAssignment {
			var status struct {
				Port int `json:"port"`
			}
			if json.Unmarshal(result, &status) == nil && status.Port > 0 {
				b.ollamaBackendPort.Store(int32(status.Port))
			}
		}
		if isLMStudioSetPort {
			b.lmstudioBackendPort.Store(int32(requestedLMStudioPort))
		}
		if e := b.codec.Respond(id, result); e != nil {
			log.Printf("failed to relay engine result for %s: %v", method, e)
		}
	}
}

// relayToSettings forwards a settings/<method> request to nvpair-node-settings
// and relays its response straight back. Settings get/set ops are local and
// fast, so unlike the engine relay this uses the bounded synchronous Call
// (the same shape as the proxy relay). The method is forwarded verbatim —
// nvpair-node-settings' methods are already settings/-prefixed.
func (b *Broker) relayToSettings(msg *Message) {
	st := b.getSettings()
	if st == nil {
		if err := b.codec.RespondError(msg.ID, -32000, "node-settings not available"); err != nil {
			log.Printf("failed to respond to %s: %v", msg.Method, err)
		}
		return
	}
	result, rpcErr, err := st.Call(context.Background(), msg.Method, msg.Params)
	switch {
	case err != nil:
		if err := b.codec.RespondError(msg.ID, -32000, fmt.Sprintf("settings call failed: %v", err)); err != nil {
			log.Printf("failed to respond to %s: %v", msg.Method, err)
		}
	case rpcErr != nil:
		if err := b.codec.RespondError(msg.ID, rpcErr.Code, rpcErr.Message); err != nil {
			log.Printf("failed to relay settings error for %s: %v", msg.Method, err)
		}
	default:
		if err := b.codec.Respond(msg.ID, result); err != nil {
			log.Printf("failed to relay settings result for %s: %v", msg.Method, err)
		}
	}
}

// relayToManualNodes forwards a manual-node request (node/add, node/remove,
// nodes/list) to nvpair-manual-nodes and relays its response back. node/add
// kicks off an initial probe, so the relay uses the no-timeout async
// RelayRequest rather than the bounded Call. The resulting node/discovered
// notification is merged into the discovery store by
// forwardManualNodesNotification, so the snapshot stays in sync.
func (b *Broker) relayToManualNodes(msg *Message) {
	if msg.Method != "node/add" && msg.Method != "node/remove" {
		b.relayManualNodesRequest(msg, nil)
		return
	}
	// A mutation waits for the one before it and for any replay into a new
	// worker, and that wait can last as long as a hung worker takes to be
	// restarted. It must not hold up the request loop meanwhile, so it runs in
	// its own goroutine, chained behind the previous mutation.
	b.manualMutationQueueMu.Lock()
	prev := b.manualMutationTail
	done := make(chan struct{})
	b.manualMutationTail = done
	b.manualMutationQueueMu.Unlock()
	go func() {
		defer close(done)
		if prev != nil {
			<-prev
		}
		b.manualMutationMu.Lock()
		defer b.manualMutationMu.Unlock()
		finished := make(chan struct{})
		b.relayManualNodesRequest(msg, finished)
		<-finished
	}()
}

// relayManualNodesRequest relays one request to the current manual-nodes
// worker. finished, when set, is closed once the request is settled.
func (b *Broker) relayManualNodesRequest(msg *Message, finished chan struct{}) {
	settle := func() {
		if finished != nil {
			close(finished)
		}
	}
	mn := b.getManualNodes()
	if mn == nil {
		if err := b.codec.RespondError(msg.ID, -32000, "manual-nodes not available"); err != nil {
			log.Printf("failed to respond to %s: %v", msg.Method, err)
		}
		settle()
		return
	}
	id := msg.ID
	method := msg.Method
	params := append(json.RawMessage(nil), msg.Params...)
	var added persistedManualNode
	removeID := ""
	if method == "node/add" {
		_ = json.Unmarshal(params, &added)
	}
	if method == "node/remove" {
		var remove struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(params, &remove) == nil && remove.ID != "" {
			removeID = b.manualAliasForKey(remove.ID)
			params, _ = json.Marshal(map[string]string{"id": removeID})
		}
	}
	relayErr := mn.RelayRequest(method, params, func(result json.RawMessage, rpcErr *RPCError, err error) {
		defer settle()
		switch {
		case err != nil:
			if e := b.codec.RespondError(id, -32000, fmt.Sprintf("manual-nodes call failed: %v", err)); e != nil {
				log.Printf("failed to relay manual-nodes error for %s: %v", method, e)
			}
		case rpcErr != nil:
			if e := b.codec.RespondError(id, rpcErr.Code, rpcErr.Message); e != nil {
				log.Printf("failed to relay manual-nodes error for %s: %v", method, e)
			}
		default:
			if method == "node/add" && added.Address != "" {
				var status struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(result, &status) == nil {
					added.ID = status.ID
				}
				if err := b.persistManualNode(added); err != nil {
					_ = b.codec.RespondError(id, -32000, fmt.Sprintf("manual-nodes persistence failed: %v", err))
					return
				}
			}
			if method == "node/remove" && removeID != "" {
				if err := b.removePersistedManualNode(removeID); err != nil {
					_ = b.codec.RespondError(id, -32000, fmt.Sprintf("manual-nodes persistence failed: %v", err))
					return
				}
			}
			if e := b.codec.Respond(id, result); e != nil {
				log.Printf("failed to relay manual-nodes result for %s: %v", method, e)
			}
		}
	})
	if relayErr != nil {
		defer settle()
		if err := b.codec.RespondError(msg.ID, -32000, fmt.Sprintf("manual-nodes call failed: %v", relayErr)); err != nil {
			log.Printf("failed to respond to %s: %v", msg.Method, err)
		}
	}
}

// relayToClusterManager forwards a cluster:* / nodes:* request to
// nvpair-cluster-manager verbatim and maps its response (result or JSON-RPC
// error) straight back to the client. Cluster get/set + pairing ops are
// local request/response, so it uses the bounded synchronous Call (the same
// shape as the proxy/settings relays). If no cluster-manager is supervised
// the client gets a clear error rather than a silent hang.
func (b *Broker) relayToClusterManager(msg *Message) {
	cm := b.getClusterMgr()
	if cm == nil {
		if err := b.codec.RespondError(msg.ID, -32000, "nvpair-cluster-manager not available"); err != nil {
			log.Printf("failed to respond to %s: %v", msg.Method, err)
		}
		return
	}
	var manualAliases []string
	removedPeerID := ""
	if msg.Method == "nodes:remove" {
		// Resolve and forget the same aliases even if another client has an
		// in-flight manual add/remove when unpair begins.
		b.manualMutationMu.Lock()
		defer b.manualMutationMu.Unlock()
		var params struct {
			NodeUUID string `json:"nodeUuid"`
			NodeID   string `json:"nodeId"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		id := params.NodeUUID
		if id == "" {
			id = params.NodeID
		}
		member, lookupErr := b.manualMemberForID(id)
		if lookupErr != nil {
			_ = b.codec.RespondError(msg.ID, -32000, fmt.Sprintf("manual-node lookup failed: %v", lookupErr))
			return
		}
		removedPeerID = member.NodeUUID
		b.beginManualRemoval(member)
		defer b.finishManualRemoval(false)
		var err error
		manualAliases, err = b.manualAliasesForPeer(id)
		if err != nil {
			_ = b.codec.RespondError(msg.ID, -32000, fmt.Sprintf("manual-node lookup failed: %v", err))
			return
		}
	}
	result, rpcErr, err := cm.Call(context.Background(), msg.Method, msg.Params)
	if err == nil && rpcErr == nil && msg.Method == "nodes:remove" {
		var removed struct {
			Removed bool `json:"removed"`
		}
		if json.Unmarshal(result, &removed) == nil && removed.Removed {
			// A pairing completion may have arrived while removal was in flight.
			// Its cleanup-only association precedes this response on the worker
			// stream, so include it even if no inventory proof was ever published.
			hints := b.finishManualRemoval(true)
			latest, lookupErr := b.manualAliasesForPeer(removedPeerID, hints...)
			if lookupErr != nil {
				_ = b.codec.RespondError(msg.ID, -32000, fmt.Sprintf("peer removed, but manual-node lookup failed: %v", lookupErr))
				return
			}
			seen := make(map[string]bool, len(manualAliases))
			for _, alias := range manualAliases {
				seen[alias] = true
			}
			for _, alias := range latest {
				if !seen[alias] {
					manualAliases = append(manualAliases, alias)
				}
			}
			if err := b.forgetManualAliases(manualAliases, removedPeerID); err != nil {
				_ = b.codec.RespondError(msg.ID, -32000, fmt.Sprintf("peer removed, but forgetting manual entries failed: %v", err))
				return
			}
		}
	}
	switch {
	case err != nil:
		if err := b.codec.RespondError(msg.ID, -32000, fmt.Sprintf("cluster-manager call failed: %v", err)); err != nil {
			log.Printf("failed to respond to %s: %v", msg.Method, err)
		}
	case rpcErr != nil:
		if err := b.codec.RespondError(msg.ID, rpcErr.Code, rpcErr.Message); err != nil {
			log.Printf("failed to relay cluster-manager error for %s: %v", msg.Method, err)
		}
	default:
		if err := b.codec.Respond(msg.ID, result); err != nil {
			log.Printf("failed to relay cluster-manager result for %s: %v", msg.Method, err)
		}
	}
}
