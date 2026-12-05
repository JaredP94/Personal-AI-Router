// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from 'vitest'

interface FakeWindow {
    isDestroyed: () => boolean
    isVisible: () => boolean
    isMinimized: () => boolean
    webContents: {
        isDestroyed: () => boolean
        send: ReturnType<typeof vi.fn>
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

import { emitBridgePush, flushHiddenWindowIfStale } from '@/electron/service-bridge/broadcaster'
import { subscribePush } from '@/electron/service-bridge/push-bus'

function fakeWindow(options: { visible: boolean; minimized?: boolean }): FakeWindow {
    return {
        isDestroyed: () => false,
        isVisible: () => options.visible,
        isMinimized: () => options.minimized ?? false,
        webContents: {
            isDestroyed: () => false,
            send: vi.fn()
        }
    }
}

describe('broadcaster hidden/minimized window gating', () => {
    beforeEach(() => {
        mocks.windows = []
    })

    it('drops IPC pushes to hidden and minimized windows while keeping push-bus active', () => {
        const visible = fakeWindow({ visible: true })
        const hidden = fakeWindow({ visible: false })
        const minimized = fakeWindow({ visible: true, minimized: true })
        mocks.windows = [visible, hidden, minimized]

        const busChannels: string[] = []
        const unsub = subscribePush(event => busChannels.push(event.channel))

        try {
            emitBridgePush('nodes:remove', 'node-1')
            emitBridgePush('discovery:nodes-changed', [])
            emitBridgePush('workers:update', [])

            expect(visible.webContents.send).toHaveBeenCalledTimes(3)
            expect(hidden.webContents.send).not.toHaveBeenCalled()
            expect(minimized.webContents.send).not.toHaveBeenCalled()
            expect(busChannels).toEqual([
                'nodes:remove',
                'discovery:nodes-changed',
                'workers:update'
            ])
        } finally {
            unsub()
        }
    })

    it('sends a single state:request-refresh when a stale hidden window becomes visible', () => {
        const hidden = fakeWindow({ visible: false })
        const clean = fakeWindow({ visible: true })
        mocks.windows = [hidden, clean]

        emitBridgePush('nodes:remove', 'node-1')
        expect(hidden.webContents.send).not.toHaveBeenCalled()
        expect(clean.webContents.send).toHaveBeenCalledTimes(1)

        // Clean window receives no extra refresh.
        flushHiddenWindowIfStale(clean)
        expect(clean.webContents.send).toHaveBeenCalledTimes(1)

        // Stale hidden window receives one state:request-refresh, then clears.
        flushHiddenWindowIfStale(hidden)
        expect(hidden.webContents.send).toHaveBeenCalledTimes(1)
        expect(hidden.webContents.send).toHaveBeenCalledWith('service-bridge:push', {
            channel: 'state:request-refresh',
            payload: undefined
        })

        flushHiddenWindowIfStale(hidden)
        expect(hidden.webContents.send).toHaveBeenCalledTimes(1)
    })
})
