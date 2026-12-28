// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Engine command API -- fire-and-forget commands + push event subscriptions.
 *
 * Commands are void (fire-and-forget). Errors arrive via errors:update push events.
 * All state flows via push events, not command responses.
 */
import type { PreloadServiceTransport as ServiceTransport } from '@/shared/types/service-bridge'
import type {
    EngineHubLookupResponse,
    EngineHubSearchResponse,
    EngineInitialState,
    EngineRepairResult,
    EngineIntentStatus,
    EngineIntentResetResult,
    EngineInspectionView,
    EngineInspectionViewAction,
    EngineStatePatch,
    EngineCommandPayload
} from '@/shared/types/engine-api'
import type { EngineProgress, EngineType } from '@/shared/types/engines'
import { usePendingActionsStore } from '@/ui/stores/pending-actions.store'
import type {
    EngineSettingsTarget,
    EngineSettingsRequest,
    EngineSettingsSnapshot,
    EngineSettingsPreview,
    EngineSettingsReceipt
} from '@/shared/types/engine-settings'

import type {
    LoadProfileTarget,
    LoadProfileRequest,
    LoadProfileSnapshot,
    LoadProfilePreview
} from '@/shared/types/load-profile'

export interface IEngineApi {
    getLoadProfile(target: LoadProfileTarget): Promise<LoadProfileSnapshot>
    previewLoadProfile(request: LoadProfileRequest): Promise<LoadProfilePreview>
    applyLoadProfile(request: LoadProfileRequest): Promise<LoadProfileSnapshot>
    getSettings(target: EngineSettingsTarget): Promise<EngineSettingsSnapshot>
    previewSettings(request: EngineSettingsRequest): Promise<EngineSettingsPreview>
    applySettings(request: EngineSettingsRequest): Promise<EngineSettingsReceipt>
    onSettingsChanged(callback: (snapshot: EngineSettingsSnapshot) => void): () => void
    onSettingsDisconnected(callback: (target: { nodeId: string }) => void): () => void

    /** Fetch initial engine status, models and progress. */
    getInitialState(): Promise<EngineInitialState>
    repair(engineType: EngineType): Promise<EngineRepairResult>
    getIntentStatus(): Promise<EngineIntentStatus>
    resetIntent(): Promise<EngineIntentResetResult>
    setInspectionView(action: EngineInspectionViewAction): Promise<null>
    onInspection(callback: (view: EngineInspectionView) => void): () => void

    /** Start or stop an engine process on a node. */
    toggle(engineType: EngineType, nodeId: string): void
    /** Install an engine on a node. */
    install(engineType: EngineType, nodeId: string): void
    /** Uninstall an engine from a node without removing downloaded models. */
    uninstall(engineType: EngineType, nodeId: string): void
    /**
     * Apply the engine server port and/or proxy port on a node in one safe
     * transaction. Pass only the ports that changed; the bridge orders the
     * operations so the engine and proxy never collide (including a full swap).
     */
    setPorts(
        engineType: EngineType,
        nodeId: string,
        ports: { enginePort?: number; proxyPort?: number }
    ): void
    /** Pull (download) a model on a node. */
    pullModel(engineType: EngineType, nodeId: string, model: string): void
    /** Ask an engine to stop this transfer; confirmation arrives via progress. */
    cancelModelPull(engineType: EngineType, nodeId: string, model: string, opId: string): void
    /** Load a model into memory on a node. */
    loadModel(engineType: EngineType, nodeId: string, model: string): void
    /** Unload a model from memory on a node. */
    unloadModel(engineType: EngineType, nodeId: string, model: string): void
    /** Delete a downloaded model from a node. */
    deleteModel(engineType: EngineType, nodeId: string, model: string): Promise<void>
    /** Set the model keep-alive expiry duration on a node. */
    setModelExpiry(engineType: EngineType, nodeId: string, model: string, expiry: string): void
    /** Search the model registry/hub for available models. */
    searchHub(engineType: EngineType, query?: string): Promise<EngineHubSearchResponse>
    downloadedModels(nodeId: string): Promise<import('@/shared/types/engine-api').DownloadedModel[]>
    /** Resolve one exact model name the hub catalog does not list. */
    lookupHubModel(engineType: EngineType, name: string): Promise<EngineHubLookupResponse>

    /** Durable engine state changed. Prefer this for new renderer state. */
    onStateChanged(callback: (patch: EngineStatePatch) => void): () => void
    /** Engine operation progress update (pull, install, etc.). */
    onProgress(callback: (progress: EngineProgress) => void): () => void
    /** An engine progress entry was removed (operation completed). */
    onProgressRemove(callback: (key: string) => void): () => void
}

function fireCommand(transport: ServiceTransport, payload: EngineCommandPayload): void {
    // Optimistically flip the clicked control to a "working"/disabled state so
    // the user gets immediate feedback even when the backend push lags (esp.
    // remote nodes). The entry clears itself on the superseding push / timeout.
    usePendingActionsStore.getState().begin(payload)
    transport.invoke('engine:command', payload).catch(() => {})
}

export function createEngineApi(transport: ServiceTransport): IEngineApi {
    return {
        getLoadProfile: target => transport.invoke('engines:get-load-profile', target),
        previewLoadProfile: request => transport.invoke('engines:preview-load-profile', request),
        applyLoadProfile: request => transport.invoke('engines:apply-load-profile', request),
        getSettings: target => transport.invoke('engines:get-settings', target),
        previewSettings: request => transport.invoke('engines:preview-settings', request),
        applySettings: request => transport.invoke('engines:apply-settings', request),
        onSettingsChanged: callback =>
            transport.subscribePush('engines:settings-changed', callback),
        onSettingsDisconnected: callback =>
            transport.subscribePush('engines:settings-disconnected', callback),
        getInitialState: () => transport.invoke('engines:get-initial'),
        repair: engineType => transport.invoke('engines:repair', { engineType }),
        getIntentStatus: () => transport.invoke('engines:intent-status'),
        resetIntent: () => transport.invoke('engines:reset-intent'),
        setInspectionView: action => transport.invoke('engines:inspection-view', action),
        onInspection: cb => transport.subscribePush('engines:inspection', cb),

        cancelModelPull: (engineType, nodeId, model, opId) =>
            fireCommand(transport, { command: 'cancelModelPull', engineType, nodeId, model, opId }),
        toggle: (engineType, nodeId) =>
            fireCommand(transport, { command: 'toggle', engineType, nodeId }),
        install: (engineType, nodeId) =>
            fireCommand(transport, { command: 'install', engineType, nodeId }),
        uninstall: (engineType, nodeId) =>
            fireCommand(transport, { command: 'uninstall', engineType, nodeId }),
        setPorts: (engineType, nodeId, ports) =>
            fireCommand(transport, {
                command: 'setPorts',
                engineType,
                nodeId,
                enginePort: ports.enginePort,
                proxyPort: ports.proxyPort
            }),
        pullModel: (engineType, nodeId, model) =>
            fireCommand(transport, { command: 'pullModel', engineType, nodeId, model }),
        loadModel: (engineType, nodeId, model) =>
            fireCommand(transport, { command: 'loadModel', engineType, nodeId, model }),
        unloadModel: (engineType, nodeId, model) =>
            fireCommand(transport, { command: 'unloadModel', engineType, nodeId, model }),
        deleteModel: async (engineType, nodeId, model) => {
            if (engineType !== 'llamacpp') {
                fireCommand(transport, { command: 'deleteModel', engineType, nodeId, model })
                return
            }
            const payload: EngineCommandPayload = {
                command: 'deleteModel',
                engineType,
                nodeId,
                model
            }
            usePendingActionsStore.getState().begin(payload)
            try {
                await transport.invoke('engine:command', payload)
            } finally {
                usePendingActionsStore.getState().completeModelAction(nodeId, engineType, model)
            }
        },
        setModelExpiry: (engineType, nodeId, model, expiry) =>
            fireCommand(transport, {
                command: 'setModelExpiry',
                engineType,
                nodeId,
                model,
                expiry
            }),
        searchHub: (engineType, query) =>
            transport.invoke('engine:search-hub', { engineType, query }),
        downloadedModels: nodeId => transport.invoke('engine:downloaded-models', { nodeId }),
        lookupHubModel: (engineType, name) =>
            transport.invoke('engine:lookup-hub-model', { engineType, name }),

        onStateChanged: cb => transport.subscribePush('engines:state-changed', cb),
        onProgress: cb => transport.subscribePush('engines:progress-changed', cb),
        onProgressRemove: cb =>
            transport.subscribePush('engines:progress-cleared', ({ key }) => cb(key))
    }
}
