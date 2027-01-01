// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { type IEngineApi, createEngineApi } from '@/ui/api/engine-api'
import type { PreloadServiceTransport as ServiceTransport } from '@/shared/types/service-bridge'
import type {
    AvailableNode,
    ClusterIdentityPayload,
    ClusterNode,
    Invite
} from '@/shared/types/cluster'
import type { NodeItem } from '@/shared/types/nodes'
import type { ServiceError } from '@/shared/types/errors'
import type { UpdateRunView } from '@/shared/types/update-run'
import type { RoutingMetrics } from '@/shared/types/routing-metrics'
import type {
    MacmonInstallOutcome,
    NodeItemMetrics,
    NodeInferenceMetricsSnapshot
} from '@/shared/types/metrics'
import type { Workload, WorkloadLiveProgress } from '@/shared/types/workloads'
import type { WorkerStatus } from '@/shared/types/workers'
import type { AppInitialSnapshot, ClusterInitialSnapshot } from '@/shared/types/bootstrap'
import type { ManualNodeAddRequest, ManualNodeStatus } from '@/shared/types/manual-nodes'
import type {
    TelemetryConfig,
    TelemetryConfigRequest,
    TelemetryPurgeRequest,
    TelemetryPurgeResult,
    TelemetryStatus
} from '@/shared/types/telemetry'

// ---------------------------------------------------------------------------
// Sub-API interfaces
// ---------------------------------------------------------------------------

export interface ITelemetryApi {
    getStatus(): Promise<TelemetryStatus>
    start(): Promise<TelemetryStatus>
    stop(): Promise<TelemetryStatus>
    setConfig(config: TelemetryConfigRequest): Promise<TelemetryConfig>
    purgeStorage(request: TelemetryPurgeRequest): Promise<TelemetryPurgeResult>
}

export interface IConnectionApi {
    /** Service requests a full state refresh (e.g. after cluster membership changes). */
    onStateRequestRefresh(callback: () => void): () => void
    /** Fires when cluster identity (clusterId / clusterFriendlyName) changes. */
    onClusterIdentity(callback: (payload: ClusterIdentityPayload) => void): () => void
}

export interface IAppApi {
    /** Fetch app bootstrap state: connection state and self id. */
    getInitial(): Promise<AppInitialSnapshot>
}

export interface INodesApi {
    /** Fetch initial cluster member state. */
    getInitial(): Promise<{
        nodes: Record<string, NodeItem>
        fetchedNodes: boolean
    }>
    /** Remove a node from the cluster (revokes membership + pinned trust). */
    removeMember(nodeId: string): Promise<{ nodeId: string; removed: boolean }>
    /** Install the macmon sensor tool on this node or a remote peer. */
    installMacmon(nodeId: string): Promise<MacmonInstallOutcome>
    /** A node was added or updated in the discovery/metrics list. */
    onUpsert(callback: (node: NodeItem) => void): () => void
    /** A node was removed from the discovery/metrics list. */
    onRemove(callback: (nodeId: string) => void): () => void
    /** Full cluster membership snapshot changed. */
    onMembersChanged(callback: (members: ClusterNode[]) => void): () => void
}

export interface IClusterApi {
    /** Fetch cluster bootstrap state: identity, settings, and membership. */
    getInitial(): Promise<ClusterInitialSnapshot>
    /** Start PIN pairing with a remote node; the returned invite carries the PIN to display. */
    inviteNode(ipAddress: string): Promise<Invite>
    /** Read the state of an inbound or outbound pairing session. */
    inviteStatus(inviteId: string): Promise<Invite>
    /** Respond to an inbound invite: accept with the PIN from the inviter, or decline. */
    respondToInvite(inviteId: string, accept: boolean, pin?: string): Promise<Invite>
    /**
     * Abort a still-pending outbound invite this node sent: tears down the
     * pairing session and invalidates the PIN so it can no longer complete.
     */
    cancelInvite(inviteId: string): Promise<Invite>
    /**
     * Dissolve a cluster that was auto-created only to back an outbound invite,
     * when that pairing failed and no peer joined. No-op otherwise.
     */
    abandonIfSolo(): Promise<void>
    /** An inbound pairing arrived; prompt the user for the PIN. */
    onInviteReceived(callback: (invite: Invite) => void): () => void
    /** A cached inbound invite failed; the pending snapshot will remove it. */
    onInviteFailed(callback: (invite: Invite) => void): () => void
    /** The authoritative set of live inbound invites changed. */
    onPendingInvitesChanged(callback: (invites: Invite[]) => void): () => void
}

export interface IDiscoveryApi {
    /** List nodes discovered on the network that are available to invite. */
    getNodes(): Promise<AvailableNode[]>
    /** The list of available discoverable nodes changed. */
    onNodesChanged(callback: (nodes: AvailableNode[]) => void): () => void
}

export interface IWorkloadsApi {
    /** Fetch all active workloads (inference jobs). */
    getInitial(): Promise<Record<string, Workload>>
    /** A workload was created or updated. */
    onUpsert(callback: (workload: Workload) => void): () => void
    /** A workload was completed and removed. */
    onRemove(
        callback: (removal: { workloadId: string; originatedFrom: string | null }) => void
    ): () => void
    /**
     * The broker's live view of a running job: what PAIR measured of the
     * client's stream, plus the engine's own live reading when the engine
     * reported one.
     */
    onProgress(callback: (progress: WorkloadLiveProgress) => void): () => void
}

export interface IErrorsApi {
    /** Fetch all active service errors. */
    getInitial(): Promise<ServiceError[]>
    /** Dismiss a specific service error by id. */
    clear(id: string): Promise<void>
    /** The service error list changed. */
    onUpdate(callback: (errors: ServiceError[]) => void): () => void
}

export interface IUpdatesApi {
    /** The current run, and whether this computer can start one. */
    getRun(): Promise<UpdateRunView>
    /** Update these computers one at a time; false when the run was not accepted. */
    start(nodes: string[], version: string): Promise<boolean>
    onRun(callback: (view: UpdateRunView) => void): () => void
}

export interface IWorkersApi {
    /** Fetch the broker-reported lifecycle snapshot of every supervised worker. */
    getStatus(): Promise<WorkerStatus[]>
    /** Ask the broker to restart one worker. Health and retry policy is the broker's. */
    restart(name: string): Promise<WorkerStatus>
    /** The broker reported a new complete worker snapshot. */
    onUpdate(callback: (workers: WorkerStatus[]) => void): () => void
}

export interface IMetricsApi {
    getRouting(): Promise<RoutingMetrics[]>
    onRoutingUpdate(callback: (metrics: RoutingMetrics[]) => void): () => void
    /** Periodic hardware metrics update (CPU, GPU, memory) for a node. */
    onUpdate(callback: (metrics: NodeItemMetrics) => void): () => void
    /**
     * Read the per-node prefill/decode inference metrics snapshot. The read
     * goes to the broker rather than to a cached push, because the broker only
     * pushes when a measurement was recorded — a rate that decays as the
     * broker's window empties is never pushed.
     */
    getNodeMetrics(): Promise<NodeInferenceMetricsSnapshot>
    /** The broker reported a new per-node inference metrics snapshot. */
    onNodeMetrics(callback: (snapshot: NodeInferenceMetricsSnapshot) => void): () => void
}

interface IManualNodesApi {
    /** Fetch all tracked manual nodes. */
    list(): Promise<ManualNodeStatus[]>
    /** Add a manual node with explicit kind ('pair' | 'engine'). */
    add(params: ManualNodeAddRequest): Promise<ManualNodeStatus>
    /** Remove a manual node by id from durable storage. */
    remove(id: string): Promise<{ removed: boolean }>
}

// ---------------------------------------------------------------------------
// Composite API
// ---------------------------------------------------------------------------

/**
 * Service communication API shared by the renderer surfaces.
 * Backed by the Electron preload service transport.
 */
export interface IPairApi {
    app: IAppApi
    connection: IConnectionApi
    nodes: INodesApi
    manualNodes: IManualNodesApi
    cluster: IClusterApi
    discovery: IDiscoveryApi
    engines: IEngineApi
    workloads: IWorkloadsApi
    errors: IErrorsApi
    workers: IWorkersApi
    updates: IUpdatesApi
    metrics: IMetricsApi
    telemetry: ITelemetryApi
}

// ---------------------------------------------------------------------------
// Factory — thin binding over the typed service transport.
// ---------------------------------------------------------------------------

export function createPairApi(transport: ServiceTransport): IPairApi {
    return {
        app: {
            getInitial: () => transport.invoke('app:get-initial')
        },
        updates: {
            getRun: () => transport.invoke('app:get-update-run'),
            start: (nodes, version) => transport.invoke('app:update-nodes', { nodes, version }),
            onRun: cb => transport.subscribePush('app:update-run', cb)
        },
        connection: {
            onStateRequestRefresh: cb => transport.subscribePush('state:request-refresh', cb),
            onClusterIdentity: cb => transport.subscribePush('connection:cluster-identity', cb)
        },
        nodes: {
            getInitial: async () => {
                const state = await transport.invoke('nodes:get-initial')
                return {
                    nodes: state.nodes,
                    fetchedNodes: state.fetchedNodes
                }
            },
            removeMember: nodeId => transport.invoke('nodes:remove-member', { nodeId }),
            installMacmon: nodeId => transport.invoke('nodes:install-macmon', { nodeId }),
            onUpsert: cb => transport.subscribePush('nodes:upsert', cb),
            onRemove: cb => transport.subscribePush('nodes:remove', cb),
            onMembersChanged: cb => transport.subscribePush('nodes:changed', cb)
        },
        manualNodes: {
            list: () => transport.invoke('nodes:manual-list'),
            add: params => transport.invoke('nodes:manual-add', params),
            remove: id => transport.invoke('nodes:manual-remove', { id })
        },
        cluster: {
            getInitial: () => transport.invoke('cluster:get-initial'),
            inviteNode: ipAddress => transport.invoke('cluster:invite-node', { ipAddress }),
            inviteStatus: inviteId => transport.invoke('cluster:invite-status', { inviteId }),
            respondToInvite: (inviteId, accept, pin) =>
                transport.invoke('cluster:respond-to-invite', { inviteId, accept, pin }),
            cancelInvite: inviteId => transport.invoke('cluster:cancel-invite', { inviteId }),
            abandonIfSolo: async () => {
                await transport.invoke('cluster:abandon-if-solo')
            },
            onInviteReceived: cb => transport.subscribePush('cluster:invite-received', cb),
            onInviteFailed: cb => transport.subscribePush('cluster:invite-failed', cb),
            onPendingInvitesChanged: cb =>
                transport.subscribePush('cluster:pending-invites-changed', cb)
        },
        discovery: {
            getNodes: () => transport.invoke('discovery:get-nodes'),
            onNodesChanged: cb => transport.subscribePush('discovery:nodes-changed', cb)
        },
        engines: createEngineApi(transport),
        workloads: {
            getInitial: () => transport.invoke('workloads:get-initial'),
            onUpsert: cb => transport.subscribePush('workloads:upsert', cb),
            onRemove: cb => transport.subscribePush('workloads:remove', cb),
            onProgress: cb => transport.subscribePush('workloads:progress', cb)
        },
        errors: {
            getInitial: () => transport.invoke('errors:get-initial'),
            clear: async id => {
                await transport.invoke('errors:clear', id)
            },
            onUpdate: cb => transport.subscribePush('errors:update', cb)
        },
        workers: {
            getStatus: () => transport.invoke('workers:get-status'),
            restart: name => transport.invoke('workers:restart', { name }),
            onUpdate: cb => transport.subscribePush('workers:update', cb)
        },
        metrics: {
            getRouting: () => transport.invoke('metrics:get-routing'),
            onRoutingUpdate: cb => transport.subscribePush('metrics:routing-update', cb),
            onUpdate: cb => transport.subscribePush('metrics:update', cb),
            getNodeMetrics: () => transport.invoke('metrics:get-node-metrics'),
            onNodeMetrics: cb => transport.subscribePush('metrics:node-metrics', cb)
        },
        telemetry: {
            getStatus: () => transport.invoke('telemetry:get-status'),
            start: () => transport.invoke('telemetry:start'),
            stop: () => transport.invoke('telemetry:stop'),
            setConfig: config => transport.invoke('telemetry:set-config', config),
            purgeStorage: request => transport.invoke('telemetry:purge-storage', request)
        }
    }
}
