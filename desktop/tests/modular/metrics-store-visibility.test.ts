// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { NodeItemMetrics } from '@/shared/types/metrics'
import { useMetricsStore } from '@/ui/stores/metrics.store'

describe('metrics store window scoping and visibility gating', () => {
    let hidden = false
    let getRouting: ReturnType<typeof vi.fn>
    let getNodeMetrics: ReturnType<typeof vi.fn>
    let emitUpdate: (metrics: NodeItemMetrics) => void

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
                    onNodeMetrics: () => () => {},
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
        useMetricsStore.getState().cleanup()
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
        useMetricsStore.getState().initialize()
        expect(getRouting).toHaveBeenCalledTimes(1)
        expect(getNodeMetrics).toHaveBeenCalledTimes(1)

        hidden = true
        await vi.advanceTimersByTimeAsync(15_000)
        expect(getNodeMetrics).toHaveBeenCalledTimes(1)

        hidden = false
        document.dispatchEvent(new Event('visibilitychange'))
        expect(getNodeMetrics).toHaveBeenCalledTimes(2)

        await vi.advanceTimersByTimeAsync(5_000)
        expect(getNodeMetrics).toHaveBeenCalledTimes(3)
    })
})
