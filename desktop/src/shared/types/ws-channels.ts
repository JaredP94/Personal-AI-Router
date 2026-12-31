// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Strongly-typed contract for every logical service message exchanged between
 * the UI and the Electron preload service bridge.
 *
 * - `WsInvokeChannelMap`: request/response shape for each logical invoke channel.
 *   The UI invokes `window.pairApi`, preload forwards over IPC, and Electron
 *   main replies with either modular subprocess data or an explicit empty
 *   payload.
 *
 * - `WsPushChannelMap`: payload shape for every service-to-renderer push event.
 *
 * Both maps are the single source of truth; the preload transport and service
 * bridge handlers are generic over these keys so TypeScript catches a
 * mismatched channel or payload at compile time.
 *
 * Discipline:
 *   - One-off payloads are inlined, not named. Named shapes are only lifted
 *     when (a) a second file imports them or (b) inlining would duplicate the
 *     shape twice inside this file.
 *   - `export` is reserved for the handful of symbols consumed by the
 *     service bridge generics — nothing else.
 */
import type { UpdateRunView } from '@/shared/types/update-run'
import type {
    EngineCommandPayload,
    EngineHubLookupResponse,
    EngineHubSearchResponse,
    EngineInitialState,
    EngineInspectionView,
    EngineInspectionViewAction,
    EngineRepairRequest,
    EngineRepairResult,
    EngineIntentStatus,
    EngineIntentResetResult,
    EngineStatePatch
} from '@/shared/types/engine-api'
import type { EngineProgress, EngineType } from '@/shared/types/engines'
import type {
    LoadProfileTarget,
    LoadProfileRequest,
    LoadProfileSnapshot,
    LoadProfilePreview
} from '@/shared/types/load-profile'
import type {
    EngineSettingsTarget,
    EngineSettingsRequest,
    EngineSettingsSnapshot,
    EngineSettingsPreview,
    EngineSettingsReceipt
} from '@/shared/types/engine-settings'
import type { AppInitialSnapshot, ClusterInitialSnapshot } from '@/shared/types/bootstrap'
import type { ServiceError } from '@/shared/types/errors'
import type { NodeItem } from '@/shared/types/nodes'
import type { RoutingMetrics } from '@/shared/types/routing-metrics'
import type {
    MacmonInstallOutcome,
    NodeItemMetrics,
    NodeInferenceMetricsSnapshot
} from '@/shared/types/metrics'
import type { Workload, WorkloadLiveProgress, WorkloadRemoval } from '@/shared/types/workloads'
import type { WorkerStatus } from '@/shared/types/workers'
import type {
    AvailableNode,
    ClusterIdentityPayload,
    ClusterNode,
    Invite
} from '@/shared/types/cluster'
import type {
    ManualNodeAddRequest,
    ManualNodeRemoveRequest,
    ManualNodeStatus
} from '@/shared/types/manual-nodes'
import type {
    TelemetryConfig,
    TelemetryConfigRequest,
    TelemetryPurgeRequest,
    TelemetryPurgeResult,
    TelemetryStatus
} from '@/shared/types/telemetry'

// -----------------------------------------------------------------------------
// Invoke channels — (request, response) pairs
// -----------------------------------------------------------------------------

/**
 * Snapshot returned by `nodes:get-initial`. Plain mutable types on the wire —
 * the server holds `DeepReadonly<T>` internally but JSON transport deep-clones
 * into plain objects on the client, so the wire contract is mutable.
 */
interface NodesInitialResponse {
    nodes: Record<string, NodeItem>
    fetchedNodes: boolean
}

export interface WsInvokeChannelMap {
    // App bootstrap
    'app:get-initial': { request: void; response: AppInitialSnapshot }
    'app:get-update-run': { request: void; response: UpdateRunView }
    /** Starts one run over paired computers; false when it was not accepted. */
    'app:update-nodes': { request: { nodes: string[]; version: string }; response: boolean }

    'metrics:get-routing': { request: void; response: RoutingMetrics[] }
    // Per-node prefill/decode inference metrics, as the broker accumulated
    // them. The response is the full snapshot, never a delta.
    'metrics:get-node-metrics': { request: void; response: NodeInferenceMetricsSnapshot }

    // Nodes
    'nodes:get-initial': { request: void; response: NodesInitialResponse }
    // Remove a node from the cluster (cluster-manager `nodes:remove`) and drop any
    // local manual discovery entry for it in the same call. Distinct from the
    // `nodes:remove` push (state update broadcast).
    'nodes:remove-member': {
        request: { nodeId: string }
        response: { nodeId: string; removed: boolean }
    }

    'nodes:install-macmon': {
        request: { nodeId: string }
        response: MacmonInstallOutcome
    }

    // Manual nodes (relayed to nvpair-manual-nodes via the broker)
    'nodes:manual-list': { request: void; response: ManualNodeStatus[] }
    'nodes:manual-add': { request: ManualNodeAddRequest; response: ManualNodeStatus }
    'nodes:manual-remove': { request: ManualNodeRemoveRequest; response: { removed: boolean } }

    // Discovery
    'discovery:get-nodes': { request: void; response: AvailableNode[] }

    // Cluster — PIN-pairing handshake (nvpair-cluster-manager)
    'cluster:get-initial': { request: void; response: ClusterInitialSnapshot }
    'cluster:invite-node': { request: { ipAddress: string }; response: Invite }
    'cluster:invite-status': { request: { inviteId: string }; response: Invite }
    'cluster:respond-to-invite': {
        request: { inviteId: string; accept: boolean; pin?: string }
        response: Invite
    }
    // Abort a still-pending outbound invite (the inviter's counterpart to a
    // joiner decline): tears down the pairing session, invalidates the PIN, and
    // best-effort notifies the joiner. Returns the updated `Invite` (`canceled`).
    'cluster:cancel-invite': { request: { inviteId: string }; response: Invite }
    // Dissolve a cluster that was auto-created solely to back an invite, when
    // that pairing failed and no peer joined (no-op otherwise).
    'cluster:abandon-if-solo': { request: void; response: null }

    // Engines
    'engines:get-initial': { request: void; response: EngineInitialState }
    'engines:repair': { request: EngineRepairRequest; response: EngineRepairResult }
    'engines:intent-status': { request: void; response: EngineIntentStatus }
    'engines:reset-intent': { request: void; response: EngineIntentResetResult }
    'engines:inspection-view': { request: EngineInspectionViewAction; response: null }
    'engines:get-load-profile': { request: LoadProfileTarget; response: LoadProfileSnapshot }
    'engines:preview-load-profile': { request: LoadProfileRequest; response: LoadProfilePreview }
    'engines:apply-load-profile': { request: LoadProfileRequest; response: LoadProfileSnapshot }
    'engines:get-settings': { request: EngineSettingsTarget; response: EngineSettingsSnapshot }
    'engines:preview-settings': { request: EngineSettingsRequest; response: EngineSettingsPreview }
    'engines:apply-settings': { request: EngineSettingsRequest; response: EngineSettingsReceipt }
    'engine:command': { request: EngineCommandPayload; response: null }
    'engine:search-hub': {
        request: { engineType: EngineType; query?: string }
        response: EngineHubSearchResponse
    }
    'engine:downloaded-models': {
        request: { nodeId: string }
        response: import('@/shared/types/engine-api').DownloadedModel[]
    }
    // Exact-name lookup, used only when a search matches nothing, so the
    // catalog the app ships with cannot hide a model the engine could pull.
    'engine:lookup-hub-model': {
        request: { engineType: EngineType; name: string }
        response: EngineHubLookupResponse
    }

    // Errors
    'errors:get-initial': { request: void; response: ServiceError[] }
    'errors:clear': { request: string; response: null }

    // Workloads
    'workloads:get-initial': { request: void; response: Record<string, Workload> }

    // Worker supervision (broker-owned retry/restart policy; desktop only relays)
    'workers:get-status': { request: void; response: WorkerStatus[] }
    'workers:restart': { request: { name: string }; response: WorkerStatus }

    // Telemetry (Arize Phoenix & OpenTelemetry)
    'telemetry:get-status': { request: void; response: TelemetryStatus }
    'telemetry:start': { request: void; response: TelemetryStatus }
    'telemetry:stop': { request: void; response: TelemetryStatus }
    'telemetry:set-config': { request: TelemetryConfigRequest; response: TelemetryConfig }
    'telemetry:purge-storage': { request: TelemetryPurgeRequest; response: TelemetryPurgeResult }
}

export type WsInvokeChannel = keyof WsInvokeChannelMap
export type WsInvokeRequest<C extends WsInvokeChannel> = WsInvokeChannelMap[C]['request']
export type WsInvokeResponse<C extends WsInvokeChannel> = WsInvokeChannelMap[C]['response']

// -----------------------------------------------------------------------------
// Push channels — server → client broadcast events (single payload per event)
// -----------------------------------------------------------------------------

export interface WsPushChannelMap {
    'app:update-run': UpdateRunView

    // Nodes / cluster state
    'nodes:upsert': NodeItem
    'nodes:remove': string
    /** Full cluster membership snapshot, pushed on every change (cluster-manager `nodes:changed`). */
    'nodes:changed': ClusterNode[]

    // Engines
    'engines:state-changed': EngineStatePatch
    'engines:settings-changed': EngineSettingsSnapshot
    'engines:settings-disconnected': { nodeId: string }
    'engines:progress-changed': EngineProgress
    'engines:progress-cleared': { key: string }
    'engines:inspection': EngineInspectionView

    // Metrics
    'metrics:update': NodeItemMetrics
    'metrics:routing-update': RoutingMetrics[]
    /**
     * The broker's per-node inference metrics snapshot. It carries the whole
     * snapshot (totals, windowed rates and the per-model rows), so a client
     * that missed a push recovers by re-reading rather than by accumulating
     * differences it never saw.
     */
    'metrics:node-metrics': NodeInferenceMetricsSnapshot

    // Workloads. Removal carries the origin node (`originatedFrom`) because
    // workload ids are a per-node proxy counter (the catalog is keyed by the
    // (originatedFrom, id) pair).
    'workloads:upsert': Workload
    'workloads:remove': WorkloadRemoval
    /**
     * The broker's live view of a running job: what PAIR measured of the
     * client's stream (elapsed time, chunks, bytes, time to first byte) plus
     * the engine's own live reading when the engine reported one.
     *
     * It is a snapshot of a running request, not a state transition, and it
     * never enters the catalog. The frame carries the job's origin and
     * engine, so it joins the job by the (`originatedFrom`, `engine`, `id`)
     * triple the live view is keyed by.
     */
    'workloads:progress': WorkloadLiveProgress

    // Errors
    'errors:update': ServiceError[]

    // Worker supervision. Full startup-ordered snapshot, pushed on every change.
    'workers:update': WorkerStatus[]

    // Cluster flow — an inbound pairing arrived; prompt the user for the PIN.
    'cluster:invite-received': Invite
    // Terminal failure of a cached inbound invite, before its pending entry is removed.
    'cluster:invite-failed': Invite
    // Full authoritative snapshot of live inbound invites, including confirmed retry counts.
    'cluster:pending-invites-changed': Invite[]

    // Discovery
    'discovery:nodes-changed': AvailableNode[]

    // Connection lifecycle
    'connection:cluster-identity': ClusterIdentityPayload
    'state:request-refresh': void
}

export type WsPushChannel = keyof WsPushChannelMap
export type WsPushPayload<C extends WsPushChannel> = WsPushChannelMap[C]
