// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, expect, it, vi } from 'vitest'
import { emitBridgePush } from '@/electron/service-bridge/broadcaster'
import type { JsonObject, JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import { currentAppInfo } from '@/electron/updater/app-info'

vi.mock('electron', () => ({ BrowserWindow: { getAllWindows: () => [] } }))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))
vi.mock('@/electron/service-bridge/broadcaster', () => ({ emitBridgePush: vi.fn() }))

const state = getModularBridgeState()
const peer = {
    hostUuid: 'peer',
    identityVerification: 'verified',
    trusted: true,
    name: 'peer-computer',
    ipAddress: '192.0.2.1',
    port: 14318,
    lastSeen: 1798646400
}
const app = { version: '1.4.0', latestVersion: '1.5.0', updateStep: 'downloading' }

function snapshot(...nodes: JsonObject[]): void {
    state.handleNotification({
        source: 'broker',
        method: 'discovery:nodes-changed',
        params: { nodes }
    })
}

function proxy(port = 11434): void {
    state.handleNotification({
        source: 'proxy',
        method: 'node/updated',
        params: {
            id: 'peer',
            host: 'peer-computer',
            ip: '192.0.2.1',
            port
        }
    })
}

beforeEach(() => {
    snapshot()
    state.handleNotification({
        source: 'proxy',
        method: 'node/removed',
        params: { id: peer.hostUuid }
    })
    vi.clearAllMocks()
})

it('projects a verified report to NodeItem and preserves it through a proxy overlay', () => {
    snapshot({ ...peer, app })
    expect(state.getNodesInitial().nodes.peer).toMatchObject({ port: 14318, app })
    proxy()
    expect(state.getNodesInitial().nodes.peer).toMatchObject({ port: 11434, app })
})

it('keeps the remote update fields of a verified report', () => {
    const report = {
        version: '1.4.0',
        updateStep: 'failed',
        remoteUpdates: true,
        requestId: '0123456789abcdef'.repeat(2),
        stepReason: 'busy'
    }
    snapshot({ ...peer, app: report })
    expect(state.getNodesInitial().nodes.peer.app).toEqual(report)
})

it.each<JsonValue>([
    null,
    [],
    false,
    {},
    { version: 123 },
    { version: '1.04.0' },
    { version: '1.4.0\n' },
    { version: '12345678901234567890123456789.4.0' },
    { version: '1.4.0', latestVersion: '2.0.0-preview' },
    { version: '1.4.0', latestVersion: false },
    { version: '1.4.0', updateStep: null },
    { version: '1.4.0', updateStep: 'checking' },
    { version: '1.4.0', remoteUpdates: 'yes' },
    { version: '1.4.0', requestId: 'short' },
    { version: '1.4.0', updateStep: 'failed', stepReason: 'bored' },
    { version: '1.4.0', updateStep: 'installing', stepReason: 'busy' }
])('drops malformed report %j without dropping the node', invalid => {
    snapshot({ ...peer, app: invalid })
    expect(state.getNodesInitial().nodes.peer).toMatchObject({ name: 'peer-computer' })
    expect(state.getNodesInitial().nodes.peer.app).toBeUndefined()
})

it('normalizes empty optional fields like the Go record', () => {
    snapshot({ ...peer, app: { version: '0.4.0', latestVersion: '', updateStep: '' } })
    expect(state.getNodesInitial().nodes.peer.app).toEqual({ version: '0.4.0' })
})

it('ignores reports on unverified and manual rows', () => {
    snapshot(
        { ...peer, app, identityVerification: 'unverified', peerRecordId: 'preview:peer' },
        { ...peer, app, identityVerification: 'manual', peerRecordId: 'manual:peer' }
    )
    expect(state.getNodesInitial().nodes['preview:peer'].app).toBeUndefined()
    expect(state.getNodesInitial().nodes['manual:peer'].app).toBeUndefined()
})

it('pushes an app-only change but not duplicate values', () => {
    snapshot({ ...peer, app })
    vi.mocked(emitBridgePush).mockClear()
    snapshot({ ...peer, app: { ...app } })
    expect(emitBridgePush).not.toHaveBeenCalled()
    const next = { ...app, latestVersion: '1.6.0' }
    snapshot({ ...peer, app: next })
    expect(emitBridgePush).toHaveBeenCalledWith(
        'nodes:upsert',
        expect.objectContaining({ app: next })
    )
})

it('clears a report on an app-less broker row even with a proxy overlay', () => {
    snapshot({ ...peer, app })
    proxy()
    snapshot(peer)
    expect(state.getNodesInitial().nodes.peer.port).toBe(11434)
    expect(state.getNodesInitial().nodes.peer.app).toBeUndefined()
    proxy(11435)
    expect(state.getNodesInitial().nodes.peer.port).toBe(11435)
    expect(state.getNodesInitial().nodes.peer.app).toBeUndefined()
})

it('does not let proxy events retain or resurrect a withdrawn broker report', () => {
    snapshot({ ...peer, app })
    proxy()
    expect(state.getNodesInitial().nodes.peer).toMatchObject({ port: 11434, app })
    snapshot()
    expect(state.getNodesInitial().nodes.peer).toBeUndefined()
    proxy()
    expect(state.getNodesInitial().nodes.peer).toBeUndefined()
    snapshot(peer)
    expect(state.getNodesInitial().nodes.peer.app).toBeUndefined()
})

it.each<JsonValue>([false, null, 'true', 1, [true], { value: true }])(
    'ignores a non-literal appUnreported value %j',
    value => {
        snapshot({ ...peer, appUnreported: value })
        expect(state.getNodesInitial().nodes.peer).toMatchObject({ name: peer.name })
        expect(state.getNodesInitial().nodes.peer.appUnreported).toBeUndefined()
    }
)

it('ignores the unreported signal when a record is present or the row is not verified', () => {
    snapshot(
        { ...peer, app, appUnreported: true },
        {
            ...peer,
            appUnreported: true,
            identityVerification: 'unverified',
            peerRecordId: 'preview:peer'
        },
        {
            ...peer,
            appUnreported: true,
            identityVerification: 'manual',
            peerRecordId: 'manual:peer'
        },
        { ...peer, appUnreported: true, identityVerification: 'local', hostUuid: 'self' }
    )
    const nodes = state.getNodesInitial().nodes
    expect(nodes.peer.app).toEqual(app)
    for (const id of ['peer', 'preview:peer', 'manual:peer', 'self']) {
        expect(nodes[id].appUnreported).toBeUndefined()
    }
})

it('pushes changes to the unreported signal without pushing duplicate values', () => {
    snapshot(peer)
    vi.mocked(emitBridgePush).mockClear()
    snapshot({ ...peer, appUnreported: true })
    expect(emitBridgePush).toHaveBeenCalledWith(
        'nodes:upsert',
        expect.objectContaining({ appUnreported: true })
    )
    vi.mocked(emitBridgePush).mockClear()
    snapshot({ ...peer, appUnreported: true })
    expect(emitBridgePush).not.toHaveBeenCalled()
    snapshot(peer)
    expect(emitBridgePush).toHaveBeenCalledWith(
        'nodes:upsert',
        expect.not.objectContaining({ appUnreported: true })
    )
})

it('preserves the unreported signal across proxy events until the broker projection drops it', () => {
    snapshot({ ...peer, appUnreported: true })
    proxy()
    expect(state.getNodesInitial().nodes.peer).toMatchObject({ port: 11434, appUnreported: true })
    snapshot(peer)
    proxy(11435)
    const node = state.getNodesInitial().nodes.peer
    expect(node.port).toBe(11435)
    expect(node.appUnreported).toBeUndefined()
})

it('clears the unreported signal at the end of a broker lifetime', () => {
    snapshot({ ...peer, appUnreported: true })
    expect(state.getNodesInitial().nodes.peer).toHaveProperty('appUnreported', true)
    const cleared = state.clearBrokerAppInfo()
    expect(cleared.map(node => node.id)).toEqual([peer.hostUuid])
    expect(cleared[0].appUnreported).toBeUndefined()
    proxy()
    const node = state.getNodesInitial().nodes.peer
    expect(node.port).toBe(11434)
    expect(node.appUnreported).toBeUndefined()
})

// One test: the singleton keeps its self ID, so only the last step may set it.
it('uses this app’s own record for self and ignores a local or self wire record or signal', () => {
    snapshot({ ...peer, app, identityVerification: 'local', hostUuid: 'self' })
    expect(state.getSelfId()).toBeNull()
    expect(state.getNodesInitial().nodes.self.app).toEqual(currentAppInfo())

    const alias = { ...peer, hostUuid: 'alias' }
    snapshot({ ...alias, appUnreported: true })
    expect(state.getNodesInitial().nodes.alias).toHaveProperty('appUnreported', true)
    state.setSelfId('alias')
    const reprojected = state.getNodesInitial().nodes.alias
    expect(reprojected.app).toEqual(currentAppInfo())
    expect(reprojected.appUnreported).toBeUndefined()

    snapshot(alias)
    vi.mocked(emitBridgePush).mockClear()
    // A parsed record or signal would change the cached row and push it.
    snapshot({ ...alias, appUnreported: true })
    snapshot({ ...alias, app })
    expect(emitBridgePush).not.toHaveBeenCalledWith('nodes:upsert', expect.anything())
})
