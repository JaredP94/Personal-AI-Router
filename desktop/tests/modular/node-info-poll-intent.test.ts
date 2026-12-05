// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
    MODULAR_NODE_INFO_BATTERY_IDLE_POLL_INTERVAL_MS,
    MODULAR_NODE_INFO_BATTERY_UNFOCUSED_POLL_INTERVAL_MS,
    MODULAR_NODE_INFO_IDLE_POLL_INTERVAL_MS,
    MODULAR_NODE_INFO_POLL_INTERVAL_MS,
    MODULAR_NODE_INFO_UNFOCUSED_POLL_INTERVAL_MS
} from '@/shared/constants/modular-runtime'
import type { getModularBridgeState } from '@/electron/service-bridge/modular-state'

type BridgeState = ReturnType<typeof getModularBridgeState>

/**
 * One Electron window as the poller reads it: Electron's own `BrowserWindow` is
 * four predicates for this decision, and a tray-only session is an empty list.
 */
interface FakeWindow {
    isDestroyed: () => boolean
    isVisible: () => boolean
    isMinimized: () => boolean
    isFocused: () => boolean
}

const mocks = vi.hoisted(() => {
    const windows: FakeWindow[] = []
    const handlers = new Map<string, Set<() => void>>()
    const state = {
        state: {
            getNodeInfoPollTargets: vi.fn<BridgeState['getNodeInfoPollTargets']>(),
            mergeNodeInfoResponse: vi.fn<BridgeState['mergeNodeInfoResponse']>()
        },
        windows,
        windowQueryFailed: false,
        onBattery: false,
        powerMonitor: {
            on: (event: string, listener: () => void) => {
                let set = handlers.get(event)
                if (!set) {
                    set = new Set()
                    handlers.set(event, set)
                }
                set.add(listener)
            },
            removeListener: (event: string, listener: () => void) => {
                handlers.get(event)?.delete(listener)
            },
            emit: (event: string) => {
                for (const listener of [...(handlers.get(event) ?? [])]) listener()
            },
            removeAllListeners: () => {
                handlers.clear()
            },
            isOnBatteryPower: () => state.onBattery
        }
    }
    return state
})

vi.mock('electron', () => ({
    BrowserWindow: {
        getAllWindows: () => {
            if (mocks.windowQueryFailed) throw new Error('BrowserWindow unavailable')
            return mocks.windows
        }
    },
    powerMonitor: mocks.powerMonitor
}))

vi.mock('@/electron/service-bridge/modular-state', () => ({
    getModularBridgeState: () => mocks.state
}))

vi.mock('@/shared/utils/log', () => ({
    createStructuredLogger: () => ({
        info: () => {},
        warn: () => {},
        error: () => {},
        verbose: () => {}
    })
}))

import {
    rescheduleNodeInfoPoller,
    startNodeInfoPoller,
    stopNodeInfoPoller
} from '@/electron/service-bridge/node-info-poller'

const fetchMock = vi.fn<typeof fetch>()

function shown(): FakeWindow {
    return {
        isDestroyed: () => false,
        isVisible: () => true,
        isMinimized: () => false,
        isFocused: () => true
    }
}

function unfocused(): FakeWindow {
    return {
        isDestroyed: () => false,
        isVisible: () => true,
        isMinimized: () => false,
        isFocused: () => false
    }
}

function hidden(): FakeWindow {
    return {
        isDestroyed: () => false,
        isVisible: () => false,
        isMinimized: () => false,
        isFocused: () => false
    }
}

function minimized(): FakeWindow {
    return {
        isDestroyed: () => false,
        isVisible: () => true,
        isMinimized: () => true,
        isFocused: () => false
    }
}

/** The `X-NVPAIR-Poll` header of one recorded fetch. */
function pollHeaderOf(init: RequestInit | undefined): string {
    const headers = init?.headers
    if (!headers || Array.isArray(headers) || headers instanceof Headers) return ''
    return headers['X-NVPAIR-Poll'] ?? ''
}

/**
 * Start the poller against the current window list and report every poll intent
 * it sent. A visible window also means the faster two-second cadence, so the test
 * reads one tick rather than waiting for an interval.
 */
async function pollIntents(): Promise<string[]> {
    startNodeInfoPoller()
    await vi.advanceTimersByTimeAsync(0)
    const intents = fetchMock.mock.calls.map(([, init]) => pollHeaderOf(init))
    stopNodeInfoPoller()
    fetchMock.mockClear()
    return intents
}

// What the desktop tells node-info is what node-info's GPU sampling spends: a
// `foreground` poll renews the two-second interactive lease, so sending it with
// no window in front of the user keeps the hardware collector at full rate for a
// UI nobody is looking at. A tray-only session has no windows at all, which is
// the case that was being reported as "visible".
describe('node info poll intent', () => {
    beforeEach(() => {
        vi.useFakeTimers()
        vi.stubGlobal('fetch', fetchMock)
        fetchMock.mockReset()
        fetchMock.mockImplementation(() =>
            Promise.resolve(new Response(JSON.stringify({ hostUuid: 'uuid-a' }), { status: 200 }))
        )
        mocks.state.getNodeInfoPollTargets.mockReturnValue([
            { id: 'uuid-a', hosts: ['127.0.0.1'], port: 14318 }
        ])
        mocks.windows = []
        mocks.windowQueryFailed = false
        mocks.onBattery = false
        mocks.powerMonitor.removeAllListeners()
    })

    afterEach(() => {
        stopNodeInfoPoller()
        vi.unstubAllGlobals()
        vi.useRealTimers()
    })

    it('reads in the background with no window at all, as in a tray-only session', async () => {
        expect(await pollIntents()).toEqual(['background'])
    })

    it('reads in the background while the overview window is hidden', async () => {
        mocks.windows = [hidden()]
        expect(await pollIntents()).toEqual(['background'])
    })

    it('reads in the background while the overview window is visible but unfocused', async () => {
        mocks.windows = [unfocused()]
        expect(await pollIntents()).toEqual(['background'])
    })

    it('reads in the foreground while the overview window is focused', async () => {
        mocks.windows = [shown()]
        expect(await pollIntents()).toEqual(['foreground'])
    })

    it('reads in the foreground while the tray popup is shown and focused', async () => {
        // The tray popup is a real BrowserWindow; hidden it is only a renderer
        // kept warm, so the shown focused window is the one that counts.
        mocks.windows = [hidden(), shown()]
        expect(await pollIntents()).toEqual(['foreground'])
    })

    it('reads in the background while every window is minimized', async () => {
        mocks.windows = [minimized()]
        expect(await pollIntents()).toEqual(['background'])
    })

    it('reads in the background when the window list cannot be read', async () => {
        // A window query that throws says nothing about the user watching the
        // UI, and a wrong `foreground` costs the hardware collector its backoff.
        mocks.windowQueryFailed = true
        expect(await pollIntents()).toEqual(['background'])
    })

    it('reads in the background for a destroyed window still listed', async () => {
        mocks.windows = [
            {
                isDestroyed: () => true,
                isVisible: () => true,
                isMinimized: () => false,
                isFocused: () => true
            }
        ]
        expect(await pollIntents()).toEqual(['background'])
    })

    it('uses 2s focused, 15s unfocused, and 30s hidden cadences and reschedules on blur', async () => {
        mocks.windows = [shown()]
        startNodeInfoPoller()
        await vi.advanceTimersByTimeAsync(0)
        expect(fetchMock).toHaveBeenCalledTimes(1)

        await vi.advanceTimersByTimeAsync(MODULAR_NODE_INFO_POLL_INTERVAL_MS)
        expect(fetchMock).toHaveBeenCalledTimes(2)

        // Transition to unfocused (e.g. Stage Manager): reschedule without firing immediately
        mocks.windows = [unfocused()]
        rescheduleNodeInfoPoller()
        await vi.advanceTimersByTimeAsync(MODULAR_NODE_INFO_POLL_INTERVAL_MS)
        expect(fetchMock).toHaveBeenCalledTimes(2)

        await vi.advanceTimersByTimeAsync(
            MODULAR_NODE_INFO_UNFOCUSED_POLL_INTERVAL_MS - MODULAR_NODE_INFO_POLL_INTERVAL_MS
        )
        expect(fetchMock).toHaveBeenCalledTimes(3)
        expect(pollHeaderOf(fetchMock.mock.calls[2][1])).toBe('background')

        // Transition to hidden: 30s idle cadence
        mocks.windows = [hidden()]
        rescheduleNodeInfoPoller()
        await vi.advanceTimersByTimeAsync(MODULAR_NODE_INFO_UNFOCUSED_POLL_INTERVAL_MS)
        expect(fetchMock).toHaveBeenCalledTimes(3)

        await vi.advanceTimersByTimeAsync(
            MODULAR_NODE_INFO_IDLE_POLL_INTERVAL_MS - MODULAR_NODE_INFO_UNFOCUSED_POLL_INTERVAL_MS
        )
        expect(fetchMock).toHaveBeenCalledTimes(4)
        expect(pollHeaderOf(fetchMock.mock.calls[3][1])).toBe('background')
    })

    it('drops focused polling to hidden background on lock-screen and wakes immediately on unlock', async () => {
        mocks.windows = [shown()]
        startNodeInfoPoller()
        await vi.advanceTimersByTimeAsync(0)
        expect(fetchMock).toHaveBeenCalledTimes(1)
        expect(pollHeaderOf(fetchMock.mock.calls[0][1])).toBe('foreground')

        mocks.powerMonitor.emit('lock-screen')
        await vi.advanceTimersByTimeAsync(MODULAR_NODE_INFO_POLL_INTERVAL_MS)
        expect(fetchMock).toHaveBeenCalledTimes(1)

        await vi.advanceTimersByTimeAsync(
            MODULAR_NODE_INFO_IDLE_POLL_INTERVAL_MS - MODULAR_NODE_INFO_POLL_INTERVAL_MS
        )
        expect(fetchMock).toHaveBeenCalledTimes(2)
        expect(pollHeaderOf(fetchMock.mock.calls[1][1])).toBe('background')

        mocks.powerMonitor.emit('unlock-screen')
        await vi.advanceTimersByTimeAsync(0)
        expect(fetchMock).toHaveBeenCalledTimes(3)
        expect(pollHeaderOf(fetchMock.mock.calls[2][1])).toBe('foreground')
    })

    it('widens unfocused and hidden polling on battery while keeping focused at 2s', async () => {
        mocks.onBattery = true
        mocks.windows = [shown()]
        startNodeInfoPoller()
        await vi.advanceTimersByTimeAsync(0)
        expect(fetchMock).toHaveBeenCalledTimes(1)

        await vi.advanceTimersByTimeAsync(MODULAR_NODE_INFO_POLL_INTERVAL_MS)
        expect(fetchMock).toHaveBeenCalledTimes(2)

        mocks.windows = [unfocused()]
        mocks.powerMonitor.emit('on-battery')
        await vi.advanceTimersByTimeAsync(MODULAR_NODE_INFO_UNFOCUSED_POLL_INTERVAL_MS)
        expect(fetchMock).toHaveBeenCalledTimes(2)
        await vi.advanceTimersByTimeAsync(
            MODULAR_NODE_INFO_BATTERY_UNFOCUSED_POLL_INTERVAL_MS -
                MODULAR_NODE_INFO_UNFOCUSED_POLL_INTERVAL_MS
        )
        expect(fetchMock).toHaveBeenCalledTimes(3)

        mocks.windows = [hidden()]
        rescheduleNodeInfoPoller()
        await vi.advanceTimersByTimeAsync(MODULAR_NODE_INFO_IDLE_POLL_INTERVAL_MS)
        expect(fetchMock).toHaveBeenCalledTimes(3)
        await vi.advanceTimersByTimeAsync(
            MODULAR_NODE_INFO_BATTERY_IDLE_POLL_INTERVAL_MS -
                MODULAR_NODE_INFO_IDLE_POLL_INTERVAL_MS
        )
        expect(fetchMock).toHaveBeenCalledTimes(4)
    })

    it('halts polling on system suspend and resumes cleanly on wake', async () => {
        mocks.windows = [shown()]
        startNodeInfoPoller()
        await vi.advanceTimersByTimeAsync(0)
        expect(fetchMock).toHaveBeenCalledTimes(1)

        mocks.powerMonitor.emit('suspend')
        await vi.advanceTimersByTimeAsync(MODULAR_NODE_INFO_BATTERY_IDLE_POLL_INTERVAL_MS * 2)
        expect(fetchMock).toHaveBeenCalledTimes(1)

        mocks.powerMonitor.emit('resume')
        await vi.advanceTimersByTimeAsync(0)
        expect(fetchMock).toHaveBeenCalledTimes(2)
        expect(pollHeaderOf(fetchMock.mock.calls[1][1])).toBe('foreground')
    })
})
