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

import { emitBridgePush } from '@/electron/service-bridge/broadcaster'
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

    it('delivers invites and terminal transitions to minimized or hidden renderers without a resync', () => {
        const hidden = fakeWindow({ visible: false })
        const minimized = fakeWindow({ visible: true, minimized: true })
        mocks.windows = [hidden, minimized]
        const events: string[] = []
        const unsub = subscribePush(event => events.push(event.channel))
        try {
            emitBridgePush('cluster:invite-received', {
                inviteId: 'inv',
                fromNodeId: 'sender',
                fromNodeUuid: 'uuid',
                fromNodeName: 'Sender',
                toNodeId: null,
                clusterId: 'cluster',
                clusterFriendlyName: 'Home',
                pin: null,
                state: 'pending',
                reason: '',
                createdAt: 1,
                respondedAt: null
            })
            emitBridgePush('errors:update', [])
            emitBridgePush('engines:state-changed', { nodeId: 'local', engineType: 'ollama' })
            emitBridgePush('metrics:update', {
                id: 'local',
                current: {
                    timestamp: 1,
                    cpuUtilization: 0,
                    memoryUsage: 0,
                    gpuUtilization: [],
                    gpuVramUsage: [],
                    sensors: null
                },
                historical: []
            })
            expect(events).toEqual([
                'cluster:invite-received',
                'errors:update',
                'engines:state-changed',
                'metrics:update'
            ])
            for (const window of mocks.windows) {
                expect(window.webContents.send.mock.calls.map(call => call[1].channel)).toEqual(
                    events.slice(0, 3)
                )
            }
        } finally {
            unsub()
        }
    })
})
