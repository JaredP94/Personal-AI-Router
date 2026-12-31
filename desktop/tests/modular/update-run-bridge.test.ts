// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { JsonValue } from '@/shared/types/json'
import {
    JsonRpcSubprocess,
    type JsonRpcNotification
} from '@/electron/service-bridge/json-rpc-subprocess'

const host = vi.hoisted(() => ({ supported: true, canInstallHere: true }))

vi.mock('electron', () => ({
    app: { isPackaged: false, getAppPath: () => process.cwd() },
    BrowserWindow: { getAllWindows: () => [] }
}))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))
vi.mock('@/shared/utils/log', () => ({
    createStructuredLogger: () => ({
        info: vi.fn(),
        warn: vi.fn(),
        error: vi.fn(),
        verbose: vi.fn()
    })
}))
vi.mock('@/electron/config/ui-config', () => ({ isFirstRun: () => false }))
vi.mock('@/electron/service-bridge/broadcaster', () => ({ emitBridgePush: vi.fn() }))
vi.mock('@/electron/service-bridge/node-info-poller', () => ({
    startNodeInfoPoller: vi.fn(),
    stopNodeInfoPoller: vi.fn()
}))
vi.mock('@/electron/updater/mac-update-files', async importOriginal => ({
    ...(await importOriginal<typeof import('@/electron/updater/mac-update-files')>()),
    canStartRemoteUpdates: () => host.supported,
    canAcceptRemoteUpdates: () => host.canInstallHere
}))

import { emitBridgePush } from '@/electron/service-bridge/broadcaster'
import { handleServiceBridgeInvoke } from '@/electron/service-bridge/empty-handlers'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'

const ID = '0123456789abcdef0123456789abcdef'
const node = { nodeId: 'studio', name: 'Studio Mac', state: 'updating', reason: '' }
const good = { id: ID, version: '1.5.0', nodes: [node], finished: false }
const done = { ...good, nodes: [{ ...node, state: 'updated' }], finished: true }

let calls: [string, JsonValue | undefined][]
let responses: Record<string, () => Promise<JsonValue | undefined>>

function notify(method: string, params: JsonValue, epoch = 'A', source = 'broker') {
    const notification: JsonRpcNotification = { source, method, params, epoch }
    getModularSupervisor()['handleNotification'](notification)
}

const view = () => handleServiceBridgeInvoke('app:get-update-run', undefined)
const current = async () => (await view()).run
const start = (nodes: string[], version: string) =>
    handleServiceBridgeInvoke('app:update-nodes', { nodes, version })
const flush = async () => {
    for (let i = 0; i < 50; i++) await Promise.resolve()
}
const sent = (method: string) => calls.filter(([m]) => m === method)

beforeEach(async () => {
    await getModularSupervisor().stop()
    getModularSupervisor()['shuttingDown'] = false
    getModularSupervisor()['brokerReady'] = true
    getModularSupervisor()['brokerHydrationDone'] = true
    host.supported = true
    host.canInstallHere = true
    calls = []
    responses = {}
    getModularSupervisor()['callProcess'] = (_name, method, params?) => {
        calls.push([method, params])
        const handler = responses[method]
        if (handler) return handler()
        const fallback: JsonValue = method === 'app:get-update-run' ? { run: null } : {}
        return Promise.resolve(fallback)
    }
    notify('heartbeat', {})
    await flush()
    calls = []
    vi.mocked(emitBridgePush).mockClear()
})

afterEach(async () => {
    vi.restoreAllMocks()
    await getModularSupervisor().stop()
})

describe('update run in the main process', () => {
    it('pushes each notification and answers with it', async () => {
        notify('app:update-run', good)
        expect(await view()).toEqual({ supported: true, canInstallHere: true, run: good })
        expect(emitBridgePush).toHaveBeenCalledExactlyOnceWith('app:update-run', {
            supported: true,
            canInstallHere: true,
            run: good
        })
    })

    it('changes no node', async () => {
        notify('app:update-run', good)
        expect(vi.mocked(emitBridgePush).mock.calls.map(([channel]) => channel)).toEqual([
            'app:update-run'
        ])
    })

    it.each<[string, JsonValue]>([
        ['not an object', 'run'],
        ['a bad id', { ...good, id: 'x' }],
        ['a bad version', { ...good, version: 'v1.5' }],
        ['no nodes', { ...good, nodes: [] }],
        ['finished as text', { ...good, finished: 'false' }],
        ['an unknown state', { ...good, nodes: [{ ...node, state: 'done' }] }],
        ['a numeric reason', { ...good, nodes: [{ ...node, reason: 1 }] }],
        ['no node id', { ...good, nodes: [{ ...node, nodeId: '' }] }],
        ['a numeric name', { ...good, nodes: [{ ...node, name: 2 }] }]
    ])('drops a run with %s and keeps the last good one', async (_what, bad) => {
        notify('app:update-run', good)
        vi.mocked(emitBridgePush).mockClear()
        notify('app:update-run', bad)
        expect(await current()).toEqual(good)
        expect(emitBridgePush).not.toHaveBeenCalled()
    })

    it.each([
        ['an auxiliary source', 'scanner', 'A'],
        ['a broker notification without an epoch', 'broker', '']
    ])('ignores %s', async (_description, source, epoch) => {
        notify('app:update-run', good)
        vi.mocked(emitBridgePush).mockClear()
        notify('app:update-run', done, epoch, source)
        expect(await current()).toEqual(good)
        expect(emitBridgePush).not.toHaveBeenCalled()
    })

    it('asks for the run when the broker announces ready in the current epoch', async () => {
        responses['app:get-update-run'] = () => Promise.resolve({ run: good })
        notify('app:ready', {})
        await flush()
        expect(sent('app:get-update-run')).toHaveLength(1)
        expect(await current()).toEqual(good)
    })

    it('keeps a newer notification over a late answer', async () => {
        let resolve: (value: JsonValue) => void = () => {}
        responses['app:get-update-run'] = () => new Promise(r => (resolve = r))
        const read = getModularSupervisor()['readUpdateRun']()
        notify('app:update-run', done)
        resolve({ run: good })
        await read
        expect(await current()).toEqual(done)
    })

    it('clears the run on a new epoch before the new read has answered', async () => {
        const reply = Promise.withResolvers<JsonValue>()
        responses['app:get-update-run'] = () => reply.promise
        notify('app:update-run', good)
        notify('heartbeat', {}, 'B')
        expect(await current()).toBeNull()
        expect(emitBridgePush).toHaveBeenCalledWith('app:update-run', {
            supported: true,
            canInstallHere: true,
            run: null
        })
        await flush()
        expect(sent('app:get-update-run')).toHaveLength(1)
        reply.resolve({ run: done })
        await flush()
        expect(await current()).toEqual(done)
    })

    it('clears the run on explicit stop', async () => {
        notify('app:update-run', good)
        await getModularSupervisor().stop()
        expect(await current()).toBeNull()
    })

    it.each(['exit', 'unresponsive'])(
        'clears the run on a broker %s event before cleanup',
        async event => {
            const supervisor = getModularSupervisor()
            const child = new JsonRpcSubprocess('broker', '/fixture-never-started')
            const launch = vi.spyOn(supervisor, 'start').mockImplementation(() => {
                throw new Error('Test must never launch a process')
            })
            vi.spyOn(supervisor, 'stop').mockResolvedValue(undefined)
            supervisor['silenceRetryAvailable'] = false
            supervisor['processes'].set('broker', child)
            supervisor['attachChildHandlers'](child)
            notify('app:update-run', good)
            if (event === 'exit') child.emit('exit', { source: 'broker', code: 1 })
            else child.emit('unresponsive', { source: 'broker' })
            expect(await current()).toBeNull()
            await flush()
            expect(launch).not.toHaveBeenCalled()
        }
    )

    it('starts a run once and takes the answer as the run', async () => {
        responses['app:update-nodes'] = () => Promise.resolve(good)
        expect(await start(['studio', 'self'], '1.5.0')).toBe(true)
        expect(sent('app:update-nodes')).toEqual([
            ['app:update-nodes', { nodes: ['studio', 'self'], version: '1.5.0' }]
        ])
        expect(await current()).toEqual(good)
    })

    it('does not let the start answer replace a newer notification', async () => {
        responses['app:update-nodes'] = () => {
            notify('app:update-run', done)
            return Promise.resolve(good)
        }
        await start(['studio'], '1.5.0')
        expect(await current()).toEqual(done)
    })

    it('answers false when the broker refuses, and reads the run again', async () => {
        responses['app:update-nodes'] = () => Promise.reject(new Error('another run'))
        expect(await start(['studio'], '1.5.0')).toBe(false)
        expect(sent('app:get-update-run')).toHaveLength(1)
    })

    it.each<[string, string[], string]>([
        ['no nodes', [], '1.5.0'],
        ['an empty ID', [''], '1.5.0'],
        ['a repeated ID', ['a', 'a'], '1.5.0'],
        ['a huge ID', ['a'.repeat(500)], '1.5.0'],
        ['a bad version', ['a'], '1.5']
    ])('refuses a start with %s', async (_what, nodes, version) => {
        expect(await start(nodes, version)).toBe(false)
        expect(calls).toEqual([])
    })

    it.each([
        ['no payload', undefined],
        ['nodes not an array', { nodes: 'studio', version: '1.5.0' }],
        ['a non-string version', { nodes: ['studio'], version: 15 }]
    ])(
        'rejects a malformed IPC payload with %s before asking the supervisor',
        async (_why, payload) => {
            const begin = vi.spyOn(getModularSupervisor(), 'startUpdateRun')
            // IPC delivers runtime values regardless of the TypeScript contract.
            await expect(
                Reflect.apply(handleServiceBridgeInvoke, null, ['app:update-nodes', payload])
            ).resolves.toBe(false)
            expect(begin).not.toHaveBeenCalled()
            expect(calls).toEqual([])
        }
    )

    it('refuses self outside Applications without refusing a peer', async () => {
        host.canInstallHere = false
        vi.spyOn(getModularBridgeState(), 'getSelfId').mockReturnValue('self')
        expect.soft(await view()).toMatchObject({ supported: true, canInstallHere: false })
        expect.soft(await start(['studio', 'self'], '1.5.0')).toBe(false)
        expect.soft(calls).toEqual([])
        expect(await start(['studio'], '1.5.0')).toBe(true)
    })

    it('refuses a start where unsupported and says so to the window', async () => {
        host.supported = false
        expect(await start(['studio'], '1.5.0')).toBe(false)
        expect(calls).toEqual([])
        expect((await view()).supported).toBe(false)
    })
})

it.each([
    ['darwin', 'arm64', true, true],
    ['darwin', 'x64', true, false],
    ['darwin', 'arm64', false, false],
    ['win32', 'arm64', true, false]
])('on %s %s, packaged %s: controls %s', async (platform, arch, isPackaged, expected) => {
    const { canStartRemoteUpdates } = await vi.importActual<
        typeof import('@/electron/updater/mac-update-files')
    >('@/electron/updater/mac-update-files')
    const { app } = await import('electron')
    const before = { platform: process.platform, arch: process.arch }
    Object.defineProperty(process, 'platform', { value: platform })
    Object.defineProperty(process, 'arch', { value: arch })
    Object.assign(app, { isPackaged })
    try {
        expect(canStartRemoteUpdates()).toBe(expected)
    } finally {
        Object.defineProperty(process, 'platform', { value: before.platform })
        Object.defineProperty(process, 'arch', { value: before.arch })
        Object.assign(app, { isPackaged: false })
    }
})
