// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import GpuRadialChartSvg, { type RadialMetric } from '@/ui/components/GpuRadialChartSvg'

let container: HTMLDivElement
let root: ReturnType<typeof createRoot>
let rafQueue: FrameRequestCallback[]
let nextRafId: number

function metric(value: number | null, label = 'Usage'): RadialMetric {
    return { value, color: '#76b900', shown: true, label }
}

async function renderMetrics(metrics: RadialMetric[]): Promise<void> {
    await act(async () => {
        root.render(createElement(GpuRadialChartSvg, { metrics }))
    })
}

async function flushNextFrame(): Promise<void> {
    const callbacks = rafQueue.splice(0, rafQueue.length)
    await act(async () => {
        for (const callback of callbacks) callback(16)
    })
}

describe('GpuRadialChartSvg focus gating and compositor optimization', () => {
    beforeEach(() => {
        vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
        rafQueue = []
        nextRafId = 1
        vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => {
            rafQueue.push(cb)
            return nextRafId++
        })
        vi.stubGlobal('cancelAnimationFrame', vi.fn())
        container = document.createElement('div')
        document.body.append(container)
        root = createRoot(container)
    })

    afterEach(async () => {
        await act(async () => root.unmount())
        container.remove()
        vi.restoreAllMocks()
        vi.unstubAllGlobals()
    })

    it('schedules zero animation frames when values are unchanged', async () => {
        vi.spyOn(document, 'hasFocus').mockReturnValue(true)

        await renderMetrics([metric(40)])
        expect(rafQueue).toHaveLength(0)

        await renderMetrics([metric(40)])
        expect(rafQueue).toHaveLength(0)
        expect(container.querySelector('title')?.textContent).toBe('Usage 40%')
    })

    it('snaps immediately with zero animation frames when the window is unfocused', async () => {
        vi.spyOn(document, 'hasFocus').mockReturnValue(false)

        await renderMetrics([metric(10)])
        await renderMetrics([metric(80)])

        expect(rafQueue).toHaveLength(0)
        expect(container.querySelector('title')?.textContent).toBe('Usage 80%')
    })

    it('animates via requestAnimationFrame when focused and delta exceeds settle threshold', async () => {
        vi.spyOn(document, 'hasFocus').mockReturnValue(true)

        await renderMetrics([metric(10)])
        expect(rafQueue).toHaveLength(0)

        await renderMetrics([metric(80)])
        expect(rafQueue).toHaveLength(1)

        await flushNextFrame()
        expect(container.querySelector('title')?.textContent).toBe('Usage 31%')
    })

    it('skips requestAnimationFrame when delta is within settle threshold even while focused', async () => {
        vi.spyOn(document, 'hasFocus').mockReturnValue(true)

        await renderMetrics([metric(50)])
        await renderMetrics([metric(50.4)])

        expect(rafQueue).toHaveLength(0)
    })

    it('renders value paths without SVG blur filters or glow masks', async () => {
        vi.spyOn(document, 'hasFocus').mockReturnValue(true)

        await renderMetrics([metric(65)])

        expect(container.querySelector('filter')).toBeNull()
        expect(container.querySelector('feGaussianBlur')).toBeNull()
        expect(container.querySelector('path')).not.toBeNull()
        expect(container.querySelector('title')?.textContent).toBe('Usage 65%')
    })
})
