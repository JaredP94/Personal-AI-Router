// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type {
    EngineSettingsReceipt,
    EngineSettingsRequest,
    EngineSettingsSnapshot
} from '@/shared/types/engine-settings'
import type { EngineInitialState, EngineStatePatch } from '@/shared/types/engine-api'
import type { EngineCapabilityFlags, EngineProgress, ModelItem } from '@/shared/types/engines'
import type { ServiceError } from '@/shared/types/errors'
import type { ServiceStatus } from '@/shared/types/ipc-channels'
import type { NodeItemMetrics } from '@/shared/types/metrics'
import type { ClusterNode, Invite } from '@/shared/types/cluster'
import type { AppInitialSnapshot, ClusterInitialSnapshot } from '@/shared/types/bootstrap'
import type { WsPushChannel, WsPushPayload } from '@/shared/types/ws-channels'
import type { UpdateRun, UpdateRunView } from '@/shared/types/update-run'

type PushMessageUnion = {
    [C in WsPushChannel]: { channel: C; payload: WsPushPayload<C> }
}[WsPushChannel]

interface FakeWindow {
    isDestroyed: () => boolean
    isVisible: () => boolean
    isMinimized: () => boolean
    webContents: {
        isDestroyed: () => boolean
        send: (ipcChannel: string, message: PushMessageUnion) => void
    }
}

const mocks = vi.hoisted(() => ({
    windows: [] as FakeWindow[]
}))

vi.mock('electron', () => ({
    BrowserWindow: {
        getAllWindows: () => mocks.windows
    }
}))

import { emitBridgePush } from '@/electron/service-bridge/broadcaster'
import { connectAndInitialize } from '@/ui/stores/init'
import { useClusterInvitationsStore } from '@/ui/stores/cluster-invitations.store'
import { usePendingActionsStore } from '@/ui/stores/pending-actions.store'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'
import { useEngineSettingsStore, watchEngineSettings } from '@/ui/stores/engine-settings.store'
import { useMetricsStore } from '@/ui/stores/metrics.store'
import { useServiceStatusStore } from '@/ui/stores/service-status.store'
import { useUpdateRunStore } from '@/ui/stores/update-run.store'

function pendingInviteFixture(inviteId = 'inv-1'): Invite {
    return {
        inviteId,
        fromNodeId: 'sender-node',
        fromNodeUuid: 'uuid-sender',
        fromNodeName: 'Sender',
        toNodeId: null,
        clusterId: 'cluster-1',
        clusterFriendlyName: 'Home Cluster',
        pin: null,
        state: 'pending',
        reason: '',
        createdAt: 100,
        respondedAt: null
    }
}

function capabilitiesFixture(): EngineCapabilityFlags {
    return {
        listModels: true,
        pullModel: true,
        deleteModel: true,
        deleteRestartsEngine: false,
        setPort: true,
        install: true,
        uninstall: true
    }
}

function loadedModelFixture(name: string): ModelItem {
    return {
        name,
        size: 1024,
        downloaded: true,
        status: 'loaded',
        parameterSize: '',
        quantization: '',
        family: '',
        digest: '',
        sizeVram: null,
        expiresAt: null,
        expiry: '-1',
        capabilities: []
    }
}

function metricsFixture(timestamp: number, cpu: number): NodeItemMetrics {
    return {
        id: 'node-1',
        current: {
            timestamp,
            cpuUtilization: cpu,
            memoryUsage: cpu + 10,
            gpuUtilization: [{ id: 'gpu-0', value: cpu }],
            gpuVramUsage: [{ id: 'gpu-0', value: cpu, sharedUsed: null }],
            sensors: null
        },
        historical: []
    }
}

function createWindowHarness(options?: {
    clusterGetInitial?: () => Promise<ClusterInitialSnapshot>
    nodesGetInitial?: () => Promise<{ nodes: Record<string, never>; fetchedNodes: boolean }>
    applySettings?: (request: EngineSettingsRequest) => Promise<EngineSettingsReceipt>
}) {
    const inviteReceivedListeners = new Set<(invite: Invite) => void>()
    const pendingInvitesListeners = new Set<(invites: Invite[]) => void>()
    const membersListeners = new Set<(members: ClusterNode[]) => void>()
    const engineStateListeners = new Set<(patch: EngineStatePatch) => void>()
    const engineSettingsListeners = new Set<(snapshot: EngineSettingsSnapshot) => void>()
    const engineSettingsDiscListeners = new Set<(target: { nodeId: string }) => void>()
    const engineProgressListeners = new Set<(progress: EngineProgress) => void>()
    const engineProgressRemoveListeners = new Set<(key: string) => void>()
    const errorsListeners = new Set<(errors: ServiceError[]) => void>()
    const metricsListeners = new Set<(metrics: NodeItemMetrics) => void>()
    const stateRefreshListeners = new Set<() => void>()
    const updateListeners = new Set<(view: UpdateRunView) => void>()

    const register = <T>(set: Set<(value: T) => void>, cb: (value: T) => void): (() => void) => {
        set.add(cb)
        return () => {
            set.delete(cb)
        }
    }

    const dispatchPush = (message: PushMessageUnion): void => {
        switch (message.channel) {
            case 'cluster:invite-received':
                for (const cb of inviteReceivedListeners) cb(message.payload)
                break
            case 'cluster:pending-invites-changed':
                for (const cb of pendingInvitesListeners) cb(message.payload)
                break
            case 'nodes:changed':
                for (const cb of membersListeners) cb(message.payload)
                break
            case 'engines:state-changed':
                for (const cb of engineStateListeners) cb(message.payload)
                break
            case 'engines:settings-changed':
                for (const cb of engineSettingsListeners) cb(message.payload)
                break
            case 'engines:settings-disconnected':
                for (const cb of engineSettingsDiscListeners) cb(message.payload)
                break
            case 'engines:progress-changed':
                for (const cb of engineProgressListeners) cb(message.payload)
                break
            case 'engines:progress-cleared':
                for (const cb of engineProgressRemoveListeners) cb(message.payload.key)
                break
            case 'errors:update':
                for (const cb of errorsListeners) cb(message.payload)
                break
            case 'metrics:update':
                for (const cb of metricsListeners) cb(message.payload)
                break
            case 'app:update-run':
                for (const cb of updateListeners) cb(message.payload)
                break
            case 'state:request-refresh':
                for (const cb of stateRefreshListeners) cb()
                break
        }
    }

    const emptyAppInitial: AppInitialSnapshot = { connected: true, selfId: 'node-self' }
    const emptyClusterInitial: ClusterInitialSnapshot = {
        info: { clusterId: null, isClustered: false, clusterFriendlyName: '' },
        identity: {
            nodeUuid: 'node-self',
            nodeId: 'node-self',
            name: 'Self',
            certFingerprint: '',
            clusterId: ''
        },
        members: [],
        pendingInvites: []
    }
    const emptyEngineInitial: EngineInitialState = {
        statuses: [],
        models: [],
        activeProgress: []
    }

    const noopUnsub = (): void => {}

    const pairApi = {
        app: {
            getInitial: vi.fn(async () => emptyAppInitial)
        },
        connection: {
            onStateRequestRefresh: (cb: () => void) => {
                stateRefreshListeners.add(cb)
                return () => {
                    stateRefreshListeners.delete(cb)
                }
            },
            onClusterIdentity: () => noopUnsub
        },
        nodes: {
            getInitial:
                options?.nodesGetInitial ?? vi.fn(async () => ({ nodes: {}, fetchedNodes: true })),
            onUpsert: () => noopUnsub,
            onRemove: () => noopUnsub,
            onMembersChanged: (cb: (members: ClusterNode[]) => void) =>
                register(membersListeners, cb)
        },
        cluster: {
            getInitial: options?.clusterGetInitial ?? vi.fn(async () => emptyClusterInitial),
            respondToInvite: vi.fn(async (inviteId: string) => pendingInviteFixture(inviteId)),
            onInviteReceived: (cb: (invite: Invite) => void) =>
                register(inviteReceivedListeners, cb),
            onInviteFailed: () => noopUnsub,
            onPendingInvitesChanged: (cb: (invites: Invite[]) => void) =>
                register(pendingInvitesListeners, cb)
        },
        discovery: {
            getNodes: vi.fn(async () => []),
            onNodesChanged: () => noopUnsub
        },
        engines: {
            getInitialState: vi.fn(async () => emptyEngineInitial),
            onStateChanged: (cb: (patch: EngineStatePatch) => void) =>
                register(engineStateListeners, cb),
            onProgress: (cb: (progress: EngineProgress) => void) =>
                register(engineProgressListeners, cb),
            onProgressRemove: (cb: (key: string) => void) =>
                register(engineProgressRemoveListeners, cb),
            onSettingsChanged: (cb: (snapshot: EngineSettingsSnapshot) => void) =>
                register(engineSettingsListeners, cb),
            onSettingsDisconnected: (cb: (target: { nodeId: string }) => void) =>
                register(engineSettingsDiscListeners, cb),
            getSettings: vi.fn(),
            applySettings:
                options?.applySettings ??
                vi.fn(
                    async (): Promise<EngineSettingsReceipt> => ({
                        revision: 1,
                        phase: 'applying'
                    })
                )
        },
        workloads: {
            getInitial: vi.fn(async () => ({})),
            onUpsert: () => noopUnsub,
            onRemove: () => noopUnsub,
            onProgress: () => noopUnsub
        },
        errors: {
            getInitial: vi.fn(async () => []),
            onUpdate: (cb: (errors: ServiceError[]) => void) => register(errorsListeners, cb)
        },
        workers: {
            getStatus: vi.fn(async () => []),
            onUpdate: () => noopUnsub
        },
        updates: {
            getRun: vi.fn(
                async (): Promise<UpdateRunView> => ({
                    supported: false,
                    canInstallHere: false,
                    run: null
                })
            ),
            onRun: (cb: (view: UpdateRunView) => void) => register(updateListeners, cb)
        },
        metrics: {
            getRouting: vi.fn(async () => []),
            onRoutingUpdate: () => noopUnsub,
            getNodeMetrics: vi.fn(async () => ({ nodes: [] })),
            onNodeMetrics: () => noopUnsub,
            onUpdate: (cb: (metrics: NodeItemMetrics) => void) => register(metricsListeners, cb)
        }
    }

    const windowApi = {
        service: {
            getStatus: vi.fn(
                async (): Promise<ServiceStatus> => ({
                    connectorStatus: 'connected',
                    weSpawned: true
                })
            ),
            onStatusChanged: () => noopUnsub
        }
    }

    return {
        pairApi,
        windowApi,
        createBrowserWindow: (initialState: { visible: boolean; minimized: boolean }) => {
            const state = { ...initialState }
            const win: FakeWindow = {
                isDestroyed: () => false,
                isVisible: () => state.visible,
                isMinimized: () => state.minimized,
                webContents: {
                    isDestroyed: () => false,
                    send: (_ipcChannel: string, message: PushMessageUnion) => {
                        dispatchPush(message)
                    }
                }
            }
            return { win, state }
        }
    }
}

describe('hidden/minimized renderer store convergence and bootstrap invite ordering', () => {
    let stopSettingsWatch: (() => void) | null = null

    beforeEach(() => {
        mocks.windows = []
        stopSettingsWatch = null
    })

    afterEach(() => {
        stopSettingsWatch?.()
        useServiceStatusStore.getState().cleanup()
        useUpdateRunStore.getState().reset()
        useClusterInvitationsStore.getState().cleanup()
        usePendingActionsStore.getState().cleanup()
        useEngineStatusStore.getState().cleanup()
        useEngineSettingsStore.setState({ entries: {} })
        useMetricsStore.getState().cleanup()
        vi.unstubAllGlobals()
    })

    it('activates inbound PIN prompt and resolves pending engine/error/settings state while minimized, while suppressing hidden metrics without clearing history', async () => {
        const harness = createWindowHarness()
        vi.stubGlobal('window', {
            pairApi: harness.pairApi,
            windowApi: harness.windowApi
        })

        const overview = harness.createBrowserWindow({ visible: true, minimized: true })
        const visibleControl = harness.createBrowserWindow({ visible: true, minimized: false })
        const controlSent: PushMessageUnion[] = []
        const visibleSpyWin: FakeWindow = {
            ...visibleControl.win,
            webContents: {
                isDestroyed: () => false,
                send: (_ipcChannel, message) => {
                    controlSent.push(message)
                }
            }
        }
        mocks.windows = [overview.win, visibleSpyWin]

        await useEngineStatusStore.getState().initialize({
            statuses: [
                {
                    engineType: 'ollama',
                    nodeId: 'node-1',
                    processStatus: 'stopped',
                    capabilities: capabilitiesFixture(),
                    enginePort: 11434,
                    proxyPort: 11434
                }
            ],
            models: [],
            activeProgress: []
        })
        await useClusterInvitationsStore.getState().initialize({
            info: { clusterId: null, isClustered: false, clusterFriendlyName: '' },
            identity: {
                nodeUuid: 'self',
                nodeId: 'self',
                name: 'Self',
                certFingerprint: '',
                clusterId: ''
            },
            members: [],
            pendingInvites: []
        })
        usePendingActionsStore.getState().initialize()
        useMetricsStore.getState().initialize({ includeInferenceMetrics: false })
        stopSettingsWatch = watchEngineSettings()

        // Seed one hardware metrics point while Overview is briefly visible, then minimize it.
        overview.state.minimized = false
        emitBridgePush('metrics:update', metricsFixture(1000, 15))
        expect(useMetricsStore.getState().nodeMetrics.get('node-1')?.cpuUtilization).toHaveLength(1)
        overview.state.minimized = true

        // Start optimistic lifecycle, model, and settings operations.
        usePendingActionsStore.getState().begin({
            command: 'toggle',
            engineType: 'ollama',
            nodeId: 'node-1'
        })
        usePendingActionsStore.getState().begin({
            command: 'loadModel',
            engineType: 'ollama',
            nodeId: 'node-1',
            model: 'llama3'
        })
        usePendingActionsStore.getState().begin({
            command: 'pullModel',
            engineType: 'ollama',
            nodeId: 'node-1',
            model: 'qwen'
        })
        await useEngineSettingsStore.getState().apply({
            nodeId: 'node-1',
            engine: 'ollama',
            expectedRevision: 1,
            requestId: 'req-settings-1',
            settings: { serverPort: 11434, proxyPort: 11435, launchText: '' }
        })
        expect(usePendingActionsStore.getState().pending.size).toBe(3)
        expect(useEngineSettingsStore.getState().entries['node-1:ollama']?.pending).toBe(
            'req-settings-1'
        )

        // Deliver inbound invite + terminal transitions + hidden metrics while minimized.
        const invite = pendingInviteFixture('inv-hidden-1')
        emitBridgePush('cluster:pending-invites-changed', [invite])
        emitBridgePush('cluster:invite-received', invite)
        emitBridgePush('engines:state-changed', {
            nodeId: 'node-1',
            engineType: 'ollama',
            status: {
                engineType: 'ollama',
                nodeId: 'node-1',
                processStatus: 'running',
                capabilities: capabilitiesFixture(),
                enginePort: 11434,
                proxyPort: 11434
            },
            models: {
                nodeId: 'node-1',
                engineType: 'ollama',
                models: [loadedModelFixture('llama3')]
            }
        })
        emitBridgePush('errors:update', [
            {
                id: 'err-pull-qwen',
                message: 'pull failed',
                timestamp: 2000,
                nodeId: 'node-1',
                engineType: 'ollama',
                operation: 'pullModel',
                modelName: 'qwen'
            }
        ])
        emitBridgePush('engines:settings-changed', {
            nodeId: 'node-1',
            engine: 'ollama',
            revision: 2,
            appliedRevision: 2,
            sequence: 2,
            epoch: 'ep-1',
            settings: { serverPort: 11434, proxyPort: 11435, launchText: '' },
            effectiveServerPort: 11434,
            effectiveProxyPort: 11435,
            running: true,
            adopted: false,
            editable: true,
            reason: '',
            format: 'raw',
            phase: 'idle',
            error: '',
            requestId: 'req-settings-1'
        })
        emitBridgePush('metrics:update', metricsFixture(2000, 99))

        // While STILL minimized: invite is actionable, pending operations & settings settled,
        // hidden metrics sample was suppressed while history remained intact, and visible control saw all pushes.
        expect(useClusterInvitationsStore.getState().pendingInvites).toEqual([invite])
        expect(useClusterInvitationsStore.getState().activeInviteId).toBe('inv-hidden-1')
        expect(usePendingActionsStore.getState().pending.size).toBe(0)
        expect(useEngineSettingsStore.getState().entries['node-1:ollama']?.pending).toBeUndefined()
        expect(useEngineSettingsStore.getState().entries['node-1:ollama']?.snapshot?.phase).toBe(
            'idle'
        )
        const history = useMetricsStore.getState().nodeMetrics.get('node-1')?.cpuUtilization ?? []
        expect(history).toEqual([{ timestamp: 1000, value: 15 }])
        expect(controlSent.some(m => m.channel === 'metrics:update')).toBe(true)
    })

    it('initializes and refreshes the overview update run and removes the listener when it is cleaned up', async () => {
        const harness = createWindowHarness()
        vi.stubGlobal('window', { pairApi: harness.pairApi, windowApi: harness.windowApi })
        mocks.windows = [harness.createBrowserWindow({ visible: true, minimized: false }).win]
        const run: UpdateRun = {
            id: 'a'.repeat(32),
            version: '1.5.0',
            finished: false,
            nodes: [{ nodeId: 'studio', name: 'Studio Mac', state: 'updating', reason: '' }]
        }
        harness.pairApi.updates.getRun.mockResolvedValue({
            supported: true,
            canInstallHere: true,
            run
        })
        await connectAndInitialize('overview')
        expect(harness.pairApi.updates.getRun).toHaveBeenCalledOnce()
        expect(useUpdateRunStore.getState().run).toEqual(run)

        emitBridgePush('app:update-run', { supported: true, canInstallHere: true, run: null })
        expect(useUpdateRunStore.getState().run).toBeNull()
        emitBridgePush('state:request-refresh', undefined)
        await vi.waitFor(() => expect(useUpdateRunStore.getState().run).toEqual(run))
        expect(harness.pairApi.updates.getRun).toHaveBeenCalledTimes(2)

        // Switching to the tray lifecycle in this fixture runs cleanup without resubscribing.
        await connectAndInitialize('tray')
        emitBridgePush('app:update-run', { supported: true, canInstallHere: true, run: null })
        expect(useUpdateRunStore.getState().run).toEqual(run)
        expect(harness.pairApi.updates.getRun).toHaveBeenCalledTimes(2)
    })

    it('preserves an inbound invite that arrives between cluster snapshot fetch and store initialization', async () => {
        let resolveNodes!: (value: { nodes: Record<string, never>; fetchedNodes: boolean }) => void
        const nodesBarrier = new Promise<{ nodes: Record<string, never>; fetchedNodes: boolean }>(
            resolve => {
                resolveNodes = resolve
            }
        )

        const harness = createWindowHarness({
            nodesGetInitial: () => nodesBarrier
        })
        vi.stubGlobal('window', {
            pairApi: harness.pairApi,
            windowApi: harness.windowApi
        })
        const overview = harness.createBrowserWindow({ visible: true, minimized: false })
        mocks.windows = [overview.win]

        const bootPromise = connectAndInitialize('overview')

        // Wait until cluster.getInitial() has completed and init is parked awaiting nodes.getInitial().
        await vi.waitFor(() => {
            expect(harness.pairApi.cluster.getInitial).toHaveBeenCalledTimes(1)
        })

        const invite = pendingInviteFixture('inv-bootstrap-race')
        emitBridgePush('cluster:pending-invites-changed', [invite])
        emitBridgePush('cluster:invite-received', invite)

        resolveNodes({ nodes: {}, fetchedNodes: true })
        await bootPromise

        expect(useClusterInvitationsStore.getState().pendingInvites).toEqual([invite])
        expect(useClusterInvitationsStore.getState().activeInviteId).toBe('inv-bootstrap-race')
    })
})
