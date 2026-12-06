// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'

interface FakeWindow {
    isDestroyed: () => boolean
    isVisible: () => boolean
    isMinimized: () => boolean
}

const mocks = vi.hoisted(() => ({
    windows: [] as FakeWindow[],
    warnings: [] as string[]
}))

vi.mock('electron', () => ({
    BrowserWindow: {
        getAllWindows: () => mocks.windows
    }
}))

vi.mock('@/shared/utils/log', () => ({
    createStructuredLogger: () => ({
        info: vi.fn(),
        warn: (payload: { message?: string }) => {
            if (payload.message) mocks.warnings.push(payload.message)
        },
        error: vi.fn(),
        verbose: vi.fn()
    })
}))

import { startEventLoopMonitor } from '@/electron/event-loop-monitor'

function visibleWindow(): FakeWindow {
    return {
        isDestroyed: () => false,
        isVisible: () => true,
        isMinimized: () => false
    }
}

function hiddenWindow(): FakeWindow {
    return {
        isDestroyed: () => false,
        isVisible: () => false,
        isMinimized: () => false
    }
}

describe('event loop monitor adaptive cadence', () => {
    beforeAll(() => {
        vi.useFakeTimers()
        vi.setSystemTime(100_000)
    })

    beforeEach(() => {
        mocks.warnings = []
    })

    afterAll(() => {
        vi.clearAllTimers()
        vi.useRealTimers()
    })

    it('samples at 500ms while a window is visible and 2000ms while hidden', async () => {
        const setTimeoutSpy = vi.spyOn(globalThis, 'setTimeout')

        mocks.windows = [visibleWindow()]
        startEventLoopMonitor()
        expect(setTimeoutSpy).toHaveBeenLastCalledWith(expect.any(Function), 500)

        await vi.advanceTimersByTimeAsync(500)
        expect(mocks.warnings).toEqual([])

        mocks.windows = [hiddenWindow()]
        await vi.advanceTimersByTimeAsync(500)
        expect(setTimeoutSpy).toHaveBeenLastCalledWith(expect.any(Function), 2_000)

        await vi.advanceTimersByTimeAsync(2_000)
        expect(mocks.warnings).toEqual([])
        setTimeoutSpy.mockRestore()
    })

    it('reports stalls of at least 1000ms in both active and hidden modes', async () => {
        // Pending timer from previous step is 2000ms; transition back to visible first.
        mocks.windows = [visibleWindow()]
        await vi.advanceTimersByTimeAsync(2_000)
        expect(mocks.warnings).toEqual([])

        // Simulate a 1250ms stall during the active 500ms tick.
        vi.setSystemTime(Date.now() + 1_250)
        await vi.advanceTimersByTimeAsync(500)
        expect(mocks.warnings).toEqual(['Main process event loop blocked for 1250ms'])

        // Next tick switches to hidden (2000ms) and simulates a 1400ms stall.
        mocks.windows = []
        await vi.advanceTimersByTimeAsync(500)
        vi.setSystemTime(Date.now() + 1_400)
        await vi.advanceTimersByTimeAsync(2_000)
        expect(mocks.warnings).toEqual([
            'Main process event loop blocked for 1250ms',
            'Main process event loop blocked for 1400ms'
        ])
    })
})
