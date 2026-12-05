// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { Invite } from '@/shared/types/cluster'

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

    it('delivers invites and terminal transitions to minimized or hidden renderers while gating only metrics:update vs visible windows', () => {
        const hidden = fakeWindow({ visible: false })
        const minimized = fakeWindow({ visible: true, minimized: true })
        const visible = fakeWindow({ visible: true, minimized: false })
        mocks.windows = [hidden, minimized, visible]
        const events: string[] = []
        const unsub = subscribePush(event => events.push(event.channel))
        try {
            const invite: Invite = {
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
            }
            emitBridgePush('cluster:pending-invites-changed', [invite])
            emitBridgePush('cluster:invite-received', invite)
            emitBridgePush('errors:update', [])
            emitBridgePush('engines:state-changed', { nodeId: 'local', engineType: 'ollama' })
            emitBridgePush('engines:settings-changed', {
                nodeId: 'local',
                engine: 'ollama',
                revision: 2,
                appliedRevision: 2,
                sequence: 2,
                epoch: 'ep-1',
                settings: { serverPort: 11434, proxyPort: 11435, launchText: '' },
                effectiveServerPort: 11434,
                effectiveProxyPort: 11435,
                running: true,
                adopted: false,
                editable: true,
                reason: '',
                format: 'raw',
                phase: 'succeeded',
                error: '',
                requestId: 'req-1'
            })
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
                'cluster:pending-invites-changed',
                'cluster:invite-received',
                'errors:update',
                'engines:state-changed',
                'engines:settings-changed',
                'metrics:update'
            ])
            for (const window of [hidden, minimized]) {
                expect(window.webContents.send.mock.calls.map(call => call[1].channel)).toEqual(
                    events.slice(0, 5)
                )
            }
            expect(visible.webContents.send.mock.calls.map(call => call[1].channel)).toEqual(events)
        } finally {
            unsub()
        }
    })
})
