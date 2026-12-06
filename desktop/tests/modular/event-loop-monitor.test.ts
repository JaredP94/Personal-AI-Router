// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from 'vitest'

interface FakeWindow {
    isDestroyed: () => boolean
    isVisible: () => boolean
    isMinimized: () => boolean
    isFocused: () => boolean
}

const mocks = vi.hoisted(() => {
    const windows: FakeWindow[] = []
    const warnings: string[] = []
    return { windows, warnings }
})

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

function focusedWindow(): FakeWindow {
    return {
        isDestroyed: () => false,
        isVisible: () => true,
        isMinimized: () => false,
        isFocused: () => true
    }
}

function unfocusedWindow(): FakeWindow {
    return { ...focusedWindow(), isFocused: () => false }
}

function hiddenWindow(): FakeWindow {
    return { ...unfocusedWindow(), isVisible: () => false }
}

describe('event loop monitor adaptive cadence', () => {
    afterEach(() => {
        vi.restoreAllMocks()
        vi.clearAllTimers()
        vi.useRealTimers()
    })

    it('adapts to focus and reports stalls of at least 1000ms at each cadence', async () => {
        vi.useFakeTimers()
        const setTimeoutSpy = vi.spyOn(globalThis, 'setTimeout')
        mocks.windows = [focusedWindow()]
        startEventLoopMonitor()

        for (const { window, interval } of [
            { window: focusedWindow(), interval: 500 },
            { window: unfocusedWindow(), interval: 2_000 },
            { window: hiddenWindow(), interval: 2_000 }
        ]) {
            mocks.windows = [window]
            await vi.advanceTimersToNextTimerAsync()
            expect(setTimeoutSpy).toHaveBeenLastCalledWith(expect.any(Function), interval)

            mocks.warnings.length = 0
            vi.setSystemTime(Date.now() + 999)
            await vi.advanceTimersByTimeAsync(interval)
            expect(mocks.warnings).toEqual([])
            vi.setSystemTime(Date.now() + 1_000)
            await vi.advanceTimersByTimeAsync(interval)
            expect(mocks.warnings).toEqual(['Main process event loop blocked for 1000ms'])
        }
    })
})
