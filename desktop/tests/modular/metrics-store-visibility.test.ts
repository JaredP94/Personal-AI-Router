// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { NodeInferenceMetricsSnapshot, NodeItemMetrics } from '@/shared/types/metrics'
import { useMetricsStore } from '@/ui/stores/metrics.store'

const totals = {
    requests: 1,
    prefillTokens: 10,
    decodeTokens: 5,
    cachedTokens: 0,
    prefillMs: 100,
    decodeMs: 500,
    ttftMs: 120,
    ttftRequests: 1,
    tokenRequests: 1,
    prefillRequests: 1,
    decodeRequests: 1
}
const zeroRates = { prefillTokensPerSecond: 0, decodeTokensPerSecond: 0, meanTtftMs: 0 }

function snapshot(rates = zeroRates): NodeInferenceMetricsSnapshot {
    return {
        nodes: [{ nodeId: 'node-1', rates, totals, models: [{ model: 'test-model', totals }] }]
    }
}

describe('metrics store window scoping and visibility gating', () => {
    let hidden = false
    let getRouting: ReturnType<typeof vi.fn>
    let getNodeMetrics: ReturnType<typeof vi.fn>
    let emitUpdate: (metrics: NodeItemMetrics) => void

    let pushNodeMetrics: (value: NodeInferenceMetricsSnapshot) => void

    function setHidden(value: boolean): void {
        hidden = value
        document.dispatchEvent(new Event('visibilitychange'))
    }

    beforeEach(() => {
        vi.useFakeTimers()
        hidden = false
        Object.defineProperty(document, 'hidden', {
            configurable: true,
            get: () => hidden
        })
        getRouting = vi.fn().mockResolvedValue([])
        getNodeMetrics = vi.fn().mockResolvedValue({ nodes: [] })
        emitUpdate = () => {}

        vi.stubGlobal('window', {
            pairApi: {
                metrics: {
                    onRoutingUpdate: () => () => {},
                    getRouting,
                    onNodeMetrics: (cb: (value: NodeInferenceMetricsSnapshot) => void) => {
                        pushNodeMetrics = cb
                        return () => {}
                    },
                    getNodeMetrics,
                    onUpdate: (cb: (metrics: NodeItemMetrics) => void) => {
                        emitUpdate = cb
                        return () => {}
                    }
                },
                nodes: {
                    onRemove: () => () => {}
                }
            }
        })
        useMetricsStore.setState({ nodeInferenceMetrics: new Map() })
    })

    afterEach(() => {
        useMetricsStore.getState().cleanup()
        vi.unstubAllGlobals()
        vi.useRealTimers()
    })

    it('skips inference RPC polling in tray mode while still updating radial nodeMetrics', async () => {
        useMetricsStore.getState().initialize({ includeInferenceMetrics: false })

        await vi.advanceTimersByTimeAsync(15_000)
        useMetricsStore.getState().clearAll()

        expect(getRouting).not.toHaveBeenCalled()
        expect(getNodeMetrics).not.toHaveBeenCalled()

        emitUpdate({
            id: 'node-1',
            current: {
                timestamp: 1000,
                cpuUtilization: 12,
                memoryUsage: 24,
                gpuUtilization: [{ id: 'gpu-0', value: 30 }],
                gpuVramUsage: [{ id: 'gpu-0', value: 40, sharedUsed: null }],
                sensors: null
            },
            historical: []
        })
        expect(useMetricsStore.getState().nodeMetrics.get('node-1')?.cpuUtilization[0].value).toBe(
            12
        )
    })

    it('pauses the 5s inference metrics poll while document.hidden and refreshes on show', async () => {
        getNodeMetrics.mockResolvedValue(snapshot({ ...zeroRates, meanTtftMs: 120 }))
        useMetricsStore.getState().initialize()
        await vi.advanceTimersByTimeAsync(0)
        expect(getRouting).toHaveBeenCalledTimes(1)
        expect(getNodeMetrics).toHaveBeenCalledTimes(1)

        setHidden(true)
        expect(vi.getTimerCount()).toBe(0)
        await vi.advanceTimersByTimeAsync(15_000)
        expect(getNodeMetrics).toHaveBeenCalledTimes(1)

        setHidden(false)
        expect(getNodeMetrics).toHaveBeenCalledTimes(2)

        await vi.advanceTimersByTimeAsync(5_000)
        expect(getNodeMetrics).toHaveBeenCalledTimes(3)
    })

    it.each([
        ['empty', { nodes: [] }],
        ['zero-rate', snapshot()]
    ] satisfies [string, NodeInferenceMetricsSnapshot][])(
        'does not poll or refetch a loaded %s snapshot on show',
        async (_name, initial) => {
            getNodeMetrics.mockResolvedValue(initial)
            useMetricsStore.getState().initialize()
            await vi.advanceTimersByTimeAsync(15_000)
            expect(getNodeMetrics).toHaveBeenCalledTimes(1)
            setHidden(true)
            setHidden(false)
            expect(getNodeMetrics).toHaveBeenCalledTimes(1)
        }
    )

    it('ignores a stale in-flight getNodeMetrics response that resolves after a newer push', async () => {
        let resolveRead!: (value: NodeInferenceMetricsSnapshot) => void
        getNodeMetrics.mockReturnValueOnce(
            new Promise<NodeInferenceMetricsSnapshot>(resolve => {
                resolveRead = resolve
            })
        )
        useMetricsStore.getState().initialize()
        const pushed = snapshot({ ...zeroRates, decodeTokensPerSecond: 12 })
        pushNodeMetrics(pushed)
        const { generation } = useMetricsStore.getState()

        resolveRead(snapshot())
        await vi.advanceTimersByTimeAsync(0)
        expect(useMetricsStore.getState().nodeInferenceMetrics.get('node-1')).toEqual(
            pushed.nodes[0]
        )
        expect(useMetricsStore.getState().generation).toBe(generation)
    })

    it('does not bump generation for an identical snapshot', async () => {
        getNodeMetrics.mockResolvedValue(snapshot())
        useMetricsStore.getState().initialize()
        await vi.advanceTimersByTimeAsync(0)
        const { generation } = useMetricsStore.getState()
        pushNodeMetrics(structuredClone(snapshot()))
        expect(useMetricsStore.getState().generation).toBe(generation)
    })

    it.each([
        { ...zeroRates, prefillTokensPerSecond: 10 },
        { ...zeroRates, decodeTokensPerSecond: 12 },
        { ...zeroRates, meanTtftMs: 120 }
    ])('polls after a push with rates %o until the rates decay to zero', async rates => {
        useMetricsStore.getState().initialize()
        await vi.advanceTimersByTimeAsync(0)
        const active = snapshot(rates)
        getNodeMetrics.mockResolvedValueOnce(active).mockResolvedValue(snapshot())
        pushNodeMetrics(active)
        await vi.advanceTimersByTimeAsync(5_000)
        expect(getNodeMetrics).toHaveBeenCalledTimes(2)
        await vi.advanceTimersByTimeAsync(5_000)
        expect(getNodeMetrics).toHaveBeenCalledTimes(3)
        expect(useMetricsStore.getState().nodeInferenceMetrics.get('node-1')?.rates).toEqual(
            zeroRates
        )
        await vi.advanceTimersByTimeAsync(15_000)
        expect(getNodeMetrics).toHaveBeenCalledTimes(3)
    })

    it('retries a failed initial read on show but not after recovery', async () => {
        getNodeMetrics
            .mockRejectedValueOnce(new Error('broker unavailable'))
            .mockResolvedValue(snapshot())
        useMetricsStore.getState().initialize()
        await vi.advanceTimersByTimeAsync(0)
        setHidden(true)
        setHidden(false)
        expect(getNodeMetrics).toHaveBeenCalledTimes(2)
        await vi.advanceTimersByTimeAsync(0)
        expect(useMetricsStore.getState().nodeInferenceMetrics.has('node-1')).toBe(true)
        setHidden(true)
        setHidden(false)
        expect(getNodeMetrics).toHaveBeenCalledTimes(2)
    })

    it('retries on show if the clearAll refresh fails', async () => {
        getNodeMetrics.mockResolvedValueOnce(snapshot())
        useMetricsStore.getState().initialize()
        await vi.advanceTimersByTimeAsync(0)
        expect(useMetricsStore.getState().nodeInferenceMetrics.has('node-1')).toBe(true)

        const fresh = snapshot({ ...zeroRates, prefillTokensPerSecond: 10 })
        getNodeMetrics
            .mockRejectedValueOnce(new Error('broker unavailable'))
            .mockResolvedValue(fresh)
        useMetricsStore.getState().clearAll()
        await vi.advanceTimersByTimeAsync(0)
        expect(getNodeMetrics).toHaveBeenCalledTimes(2)
        expect(useMetricsStore.getState().nodeInferenceMetrics.size).toBe(0)

        setHidden(true)
        setHidden(false)
        await vi.advanceTimersByTimeAsync(0)
        expect(getNodeMetrics).toHaveBeenCalledTimes(3)
        expect(useMetricsStore.getState().nodeInferenceMetrics.get('node-1')).toEqual(
            fresh.nodes[0]
        )
    })

    it('does not restart polling if an active read resolves after cleanup', async () => {
        getNodeMetrics.mockResolvedValue(snapshot({ ...zeroRates, meanTtftMs: 120 }))
        useMetricsStore.getState().initialize()
        useMetricsStore.getState().cleanup()
        await vi.advanceTimersByTimeAsync(15_000)
        expect(getNodeMetrics).toHaveBeenCalledTimes(1)
    })
})
