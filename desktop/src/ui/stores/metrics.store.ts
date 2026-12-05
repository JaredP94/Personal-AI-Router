// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { create } from 'zustand'
import type { RoutingMetrics } from '@/shared/types/routing-metrics'
import type {
    InferenceMetricsTotals,
    NodeInferenceMetrics,
    NodeInferenceMetricsSnapshot,
    NodeItemMetrics,
    NodeSensors
} from '@/shared/types/metrics'
import type { PerformanceMetric } from '@/ui/types/types'

const MAX_DATA_POINTS = 60

/**
 * How often the store re-reads the per-node inference metrics snapshot.
 *
 * The broker pushes the snapshot only when a measurement was recorded, and
 * the rates it computes are windowed: a node's rate decays towards zero as
 * its 60-second window empties, and that decay is never pushed because
 * nothing was measured. A push-only client therefore shows the last pushed
 * rate until the next completion — a stale number presented as a current
 * one.
 *
 * While the document is visible and any rate is positive, re-read the
 * broker's current snapshot every five seconds. Once rates reach zero,
 * the next measurement push is enough to start the interval again.
 */
const NODE_METRICS_REFRESH_MS = 5_000

interface GpuMetricsHistory {
    id: string
    data: PerformanceMetric[]
}

interface GpuMemoryMetricsHistory extends GpuMetricsHistory {
    sharedUsed: PerformanceMetric[] // bytes, not percentage
}

export interface NodeMetricsHistory {
    gpuUtilization: GpuMetricsHistory[]
    gpuVramUsage: GpuMemoryMetricsHistory[]
    cpuUtilization: PerformanceMetric[]
    memoryUsage: PerformanceMetric[]
    sensors: NodeSensors | null
}

interface MetricsInitializeOptions {
    includeInferenceMetrics?: boolean
}

interface MetricsStore {
    routingMetrics: RoutingMetrics[]
    nodeMetrics: Map<string, NodeMetricsHistory>
    /**
     * The latest per-node inference metrics, keyed by node id. The values are
     * the broker's own: the desktop never counts, filters or aggregates
     * across them, and never owns a windowed rate. The only figures it
     * derives are per-record ratios of two reported values, and every one of
     * them is labelled with the window it covers.
     */
    nodeInferenceMetrics: Map<string, NodeInferenceMetrics>
    generation: number
    initialize: (options?: MetricsInitializeOptions) => void
    clearAll: () => void
    cleanup: () => void
}

let unsubs: Array<() => void> = []
let nodeMetricsTimer: ReturnType<typeof setInterval> | null = null
let inferenceMetricsEnabled = true
let initialNodeMetricsLoaded = false
let metricsSession = 0

function pushMetric(arr: PerformanceMetric[], value: number | null, timestamp: number): void {
    if (arr.length >= MAX_DATA_POINTS) {
        arr.shift()
    }
    arr.push({ timestamp, value })
}

/** Key a per-node inference metrics snapshot by node id. */
function toNodeInferenceMetrics(
    snapshot: NodeInferenceMetricsSnapshot
): Map<string, NodeInferenceMetrics> {
    const map = new Map<string, NodeInferenceMetrics>()
    for (const node of snapshot.nodes) {
        map.set(node.nodeId, node)
    }
    return map
}

function hasDecayingRates(map: Map<string, NodeInferenceMetrics>): boolean {
    for (const { rates } of map.values()) {
        if (
            rates.prefillTokensPerSecond > 0 ||
            rates.decodeTokensPerSecond > 0 ||
            rates.meanTtftMs > 0
        ) {
            return true
        }
    }
    return false
}

function totalsEqual(a: InferenceMetricsTotals, b: InferenceMetricsTotals): boolean {
    return (
        a.requests === b.requests &&
        a.prefillTokens === b.prefillTokens &&
        a.decodeTokens === b.decodeTokens &&
        a.cachedTokens === b.cachedTokens &&
        a.prefillMs === b.prefillMs &&
        a.decodeMs === b.decodeMs &&
        a.ttftMs === b.ttftMs &&
        a.ttftRequests === b.ttftRequests &&
        a.tokenRequests === b.tokenRequests &&
        a.prefillRequests === b.prefillRequests &&
        a.decodeRequests === b.decodeRequests
    )
}

function nodeInferenceMetricsEqual(
    prev: Map<string, NodeInferenceMetrics>,
    next: Map<string, NodeInferenceMetrics>
): boolean {
    if (prev.size !== next.size) return false
    for (const [id, node] of next) {
        const previous = prev.get(id)
        if (
            !previous ||
            !totalsEqual(previous.totals, node.totals) ||
            previous.rates.prefillTokensPerSecond !== node.rates.prefillTokensPerSecond ||
            previous.rates.decodeTokensPerSecond !== node.rates.decodeTokensPerSecond ||
            previous.rates.meanTtftMs !== node.rates.meanTtftMs ||
            previous.models.length !== node.models.length
        ) {
            return false
        }
        for (const [i, model] of node.models.entries()) {
            const before = previous.models[i]
            if (before.model !== model.model || !totalsEqual(before.totals, model.totals)) {
                return false
            }
        }
    }
    return true
}

function clearNodeMetricsTimer(): void {
    if (nodeMetricsTimer !== null) {
        clearInterval(nodeMetricsTimer)
        nodeMetricsTimer = null
    }
}

function syncNodeMetricsTimer(): void {
    if (
        inferenceMetricsEnabled &&
        !(typeof document !== 'undefined' && document.hidden) &&
        hasDecayingRates(useMetricsStore.getState().nodeInferenceMetrics)
    ) {
        nodeMetricsTimer ??= setInterval(readNodeMetrics, NODE_METRICS_REFRESH_MS)
    } else {
        clearNodeMetricsTimer()
    }
}

/**
 * Store a per-node inference metrics snapshot. A push replaces the whole map
 * — the broker's snapshot is a state synchronization, not a delta.
 */
function applyNodeMetrics(snapshot: NodeInferenceMetricsSnapshot): void {
    const next = toNodeInferenceMetrics(snapshot)
    initialNodeMetricsLoaded = true
    if (!nodeInferenceMetricsEqual(useMetricsStore.getState().nodeInferenceMetrics, next)) {
        useMetricsStore.setState(state => ({
            nodeInferenceMetrics: next,
            generation: state.generation + 1
        }))
    }
    syncNodeMetricsTimer()
}

/**
 * Re-read the per-node inference metrics snapshot from the broker. A failed
 * read keeps the last snapshot: an empty one would read as "this node never
 * served anything".
 */
function readNodeMetrics(): void {
    if (typeof window === 'undefined' || !window.pairApi) return
    const session = metricsSession
    void window.pairApi.metrics
        .getNodeMetrics()
        .then(snapshot => {
            // Ignore reads invalidated by a push, clear, cleanup, or reinitialization.
            if (session === metricsSession) applyNodeMetrics(snapshot)
        })
        .catch(() => {})
}

export const useMetricsStore = create<MetricsStore>((set, get) => ({
    routingMetrics: [],
    nodeMetrics: new Map(),
    nodeInferenceMetrics: new Map(),
    generation: 0,

    clearAll: () => {
        metricsSession++
        initialNodeMetricsLoaded = false
        clearNodeMetricsTimer()
        set({
            nodeMetrics: new Map(),
            nodeInferenceMetrics: new Map(),
            generation: get().generation + 1
        })
        // Restore the broker's current snapshot without waiting for another measurement.
        if (inferenceMetricsEnabled) readNodeMetrics()
    },

    initialize: (options?: MetricsInitializeOptions) => {
        unsubs.forEach(u => u())
        unsubs = []
        metricsSession++
        initialNodeMetricsLoaded = false
        clearNodeMetricsTimer()

        inferenceMetricsEnabled = options?.includeInferenceMetrics ?? true
        if (!window.pairApi) return

        if (inferenceMetricsEnabled) {
            let receivedRoutingUpdate = false
            unsubs.push(
                window.pairApi.metrics.onRoutingUpdate(routingMetrics => {
                    receivedRoutingUpdate = true
                    set({ routingMetrics })
                })
            )
            void window.pairApi.metrics
                .getRouting()
                .then(routingMetrics => {
                    if (!receivedRoutingUpdate) set({ routingMetrics })
                })
                .catch(() => {})

            unsubs.push(
                window.pairApi.metrics.onNodeMetrics(snapshot => {
                    metricsSession++
                    applyNodeMetrics(snapshot)
                })
            )
            readNodeMetrics()

            if (typeof document !== 'undefined') {
                const onVisibilityChange = (): void => {
                    if (document.hidden) {
                        clearNodeMetricsTimer()
                    } else if (
                        !initialNodeMetricsLoaded ||
                        hasDecayingRates(get().nodeInferenceMetrics)
                    ) {
                        readNodeMetrics()
                        syncNodeMetricsTimer()
                    }
                }
                document.addEventListener('visibilitychange', onVisibilityChange)
                unsubs.push(() =>
                    document.removeEventListener('visibilitychange', onVisibilityChange)
                )
            }
        }

        unsubs.push(
            window.pairApi.nodes.onRemove((nodeId: string) => {
                const map = get().nodeMetrics
                if (map.has(nodeId)) {
                    map.delete(nodeId)
                    set({ generation: get().generation + 1 })
                }
            }),
            window.pairApi.metrics.onUpdate((metrics: NodeItemMetrics) => {
                const map = get().nodeMetrics
                let history = map.get(metrics.id)

                if (!history) {
                    history = {
                        gpuUtilization: [],
                        gpuVramUsage: [],
                        cpuUtilization: [],
                        memoryUsage: [],
                        sensors: null
                    }
                    map.set(metrics.id, history)
                }

                const lastTs = history.cpuUtilization[history.cpuUtilization.length - 1]?.timestamp
                if (lastTs === metrics.current.timestamp) return

                const ts = metrics.current.timestamp
                history.sensors = metrics.current.sensors

                for (const gpu of metrics.current.gpuUtilization) {
                    let entry = history.gpuUtilization.find(h => h.id === gpu.id)
                    if (!entry) {
                        entry = { id: gpu.id, data: [] }
                        history.gpuUtilization.push(entry)
                    }
                    pushMetric(entry.data, gpu.value, ts)
                }

                for (const gpu of metrics.current.gpuVramUsage) {
                    let entry = history.gpuVramUsage.find(h => h.id === gpu.id)
                    if (!entry) {
                        entry = { id: gpu.id, data: [], sharedUsed: [] }
                        history.gpuVramUsage.push(entry)
                    }
                    pushMetric(entry.data, gpu.value, ts)
                    pushMetric(entry.sharedUsed, gpu.sharedUsed, ts)
                }

                pushMetric(history.cpuUtilization, metrics.current.cpuUtilization, ts)
                pushMetric(history.memoryUsage, metrics.current.memoryUsage, ts)

                map.set(metrics.id, { ...history })
                set({ generation: get().generation + 1 })
            })
        )
    },

    cleanup: () => {
        unsubs.forEach(u => u())
        unsubs = []
        inferenceMetricsEnabled = true
        metricsSession++
        initialNodeMetricsLoaded = false
        clearNodeMetricsTimer()
    }
}))
