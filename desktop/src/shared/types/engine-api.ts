// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Engine command and initial state types for the frontend API.
 *
 * Commands generally fire-and-forget. Local llama.cpp delete waits for its
 * acknowledgement so the installed cache can refresh. Errors arrive via
 * errors:update push events.
 * All state flows via push events, not command responses.
 */
import type { EngineStatusData, EngineType } from '@/shared/types/engines'
import type { EngineModels, EngineProgress } from '@/shared/types/engines'
import type { JsonValue } from '@/shared/types/json'

export interface EngineRepairRequest {
    engineType: EngineType
}

export interface EngineRepairResult {
    engine: string
    outcome: 'not_needed' | 'done' | 'restart_needed' | 'reinstall'
    restart_first?: boolean
    message: string
    status: Record<string, JsonValue>
}

export interface EngineIntentStatus {
    state: 'ok' | 'damaged' | 'unsafe' | 'unsupported' | 'unreadable'
    canReset: boolean
    message?: string
}

export interface EngineIntentResetResult {
    reset: boolean
    message: string
}

export interface EngineInspectionEntry {
    engine: 'ollama' | 'llamacpp' | 'lmstudio' | 'omlx'
    state:
        | 'blocked'
        | 'external'
        | 'not-installed'
        | 'unknown'
        | 'current'
        | 'newer-than-bundle'
        | 'available'
    reason:
        | 'unsupported'
        | 'guidance-only'
        | 'vendor-managed'
        | 'override'
        | 'busy'
        | 'unstable'
        | 'unreadable'
        | 'unsafe'
        | 'recovery-pending'
        | 'ownership-changed'
        | 'withdrawn'
        | 'archive-verification-required'
        | 'unreviewed'
        | 'repack'
        | 'not-owned'
        | 'absent'
        | 'no-proof'
        | 'unmapped'
        | 'same-artifact'
        | 'no-downgrade'
        | 'reviewed-newer'
    installedVersion?: string
    bundleVersion?: string
}

export type EngineInspectionView =
    | { viewId: string; status: 'checking' | 'unavailable' }
    | { viewId: string; status: 'ready'; entries: readonly EngineInspectionEntry[] }

export interface EngineInspectionViewAction {
    viewId: string
    action: 'open' | 'refresh' | 'close'
}

/**
 * One normalized model row returned by an engine-owned hub source (Ollama
 * library scrape, LM Studio community catalog). The Electron-main model-hub
 * module normalizes each upstream registry into this shape so the renderer
 * maps it to a display row without per-engine JSON parsing. `id`/`name` carry
 * the pull-ready identifier the engine's `pull_model` action expects.
 */
export interface EngineHubModel {
    id: string
    name: string
    author: string
    url: string
    size?: number
    downloads: number
    likes: number
    /** ISO timestamp of the model's last update. */
    updatedAt: string
    tags: string[]
    family?: string
    parameterSize?: string
}

/** Response for the `engine:search-hub` channel. */
export interface EngineHubSearchResponse {
    models: EngineHubModel[]
}

/**
 * Response for the `engine:lookup-hub-model` channel. `null` means the name is
 * not available, whether because it does not exist, the engine has no registry
 * to ask, or that registry could not be reached.
 */
export interface EngineHubLookupResponse {
    model: EngineHubModel | null
}

export interface DownloadedModel {
    id: string
    file: string
    size: number
    sha256: string
}

/** Engine command discriminator. */
export type EngineCommandType =
    | 'toggle'
    | 'install'
    | 'installAll'
    | 'uninstall'
    | 'setPorts'
    | 'pullModel'
    | 'cancelModelPull'
    | 'loadModel'
    | 'unloadModel'
    | 'deleteModel'
    | 'setModelExpiry'

/** Payload for engine commands sent from the UI. */
export interface EngineCommandPayload {
    command: EngineCommandType
    engineType: EngineType
    nodeId: string
    model?: string
    opId?: string
    /**
     * `setPorts` only. The engine HTTP server port to apply. Omitted when the
     * server port did not change so the bridge sends only what the user edited.
     */
    enginePort?: number
    /**
     * `setPorts` only. The proxy listen port to apply. Omitted when the proxy
     * port did not change. When both ports change the bridge orders the
     * transaction so the engine and proxy never fight over a port (incl. swaps).
     */
    proxyPort?: number
    expiry?: string
}

/** Canonical engine state snapshot sent on connect/reconnect. */
export interface EngineStateSnapshot {
    statuses: EngineStatusData[]
    models: EngineModels[]
    activeProgress: EngineProgress[]
}

/** Patch stream for durable engine state keyed by node and engine. */
export interface EngineStatePatch {
    nodeId: string
    engineType: EngineType
    status?: EngineStatusData
    models?: EngineModels
}

export type EngineInitialState = EngineStateSnapshot
