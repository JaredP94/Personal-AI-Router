// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ipcRenderer } from 'electron'
import {
    JsonRpcSubprocess,
    type JsonObject,
    type JsonValue
} from '@/electron/service-bridge/json-rpc-subprocess'
import { pairTransport } from '@/preload/api/pair-transport.api'
import type { ServiceBridgeInvokeRequest } from '@/shared/types/service-bridge'
import { createEngineApi } from '@/ui/api/engine-api'
import NodeEngineSettings from '@/ui/components/NodeList/NodeEngineSettings'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { handleServiceBridgeInvoke } from '@/electron/service-bridge/empty-handlers'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import { emitBridgePush } from '@/electron/service-bridge/broadcaster'

vi.mock('electron', () => ({
    app: { isPackaged: false, getAppPath: () => process.cwd() },
    BrowserWindow: { getAllWindows: () => [] },
    ipcRenderer: { invoke: vi.fn(), on: vi.fn(), removeListener: vi.fn() }
}))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))
vi.mock('@/ui/components/BackendRow/BackendRow', () => ({ BackendRow: () => null }))
vi.mock('@/electron/config/ui-config', () => ({ isFirstRun: () => false }))
vi.mock('@/electron/model-hub', () => ({ getEngineHubModels: vi.fn() }))
vi.mock('@/electron/service-bridge/broadcaster', () => ({ emitBridgePush: vi.fn() }))

const supervisor = getModularSupervisor()
const localView = '80798645-5e45-4caa-bb71-20aa4b0cf665'
const replacementView = '3b48ee38-ee04-4fe3-9273-fa73787c524b'
const open = (viewId = localView) => {
    expect(typeof api.setInspectionView).toBe('function')
    return api.setInspectionView({ viewId, action: 'open' })
}
const refresh = (viewId = localView) => api.setInspectionView({ viewId, action: 'refresh' })
const close = (viewId = localView) => api.setInspectionView({ viewId, action: 'close' })
const api = createEngineApi(pairTransport)
const method = 'broker:inspect-engine-updates'
const instance = '12345678-1234-4abc-8abc-123456789abc'
const otherInstance = 'abcdef12-1234-4abc-8abc-123456789abc'

function snapshot(generation = 1, revision = 1, instanceId = instance) {
    const entries: JsonObject[] = [
        { engine: 'ollama', state: 'unknown', reason: 'no-proof', bundleVersion: 'v0.40.15' },
        { engine: 'llamacpp', state: 'not-installed', reason: 'absent', bundleVersion: 'b123' },
        { engine: 'lmstudio', state: 'blocked', reason: 'guidance-only' },
        { engine: 'omlx', state: 'blocked', reason: 'vendor-managed' }
    ]
    return { generation, revision, instanceId, entries }
}

function deferred() {
    let resolve = (_reply: JsonValue): void => {
        throw new Error('no resolver')
    }
    const promise = new Promise<JsonValue>(done => {
        resolve = done
    })
    return { promise, resolve }
}

async function flush() {
    for (let i = 0; i < 20; i++) await Promise.resolve()
}

function lastInspection() {
    return vi
        .mocked(emitBridgePush)
        .mock.calls.filter(([channel]) => channel === 'engines:inspection')
        .at(-1)?.[1]
}

let seq = 0n
function notify(name: string, params: JsonValue, epoch = 'one', source = 'broker') {
    supervisor['handleNotification']({ method: name, params, source, epoch, seq: ++seq })
}

function source(generation: number, ready: boolean) {
    notify('broker:engine-updates-source', { generation, ready })
}

function changed(result: JsonValue) {
    notify('broker:engine-updates-changed', result)
}

let reads: (() => Promise<JsonValue>)[]
let subscribe: () => Promise<JsonValue>
const calls: { method: string; params?: JsonValue }[] = []

describe('desktop local engine inspection', () => {
    beforeEach(() => {
        calls.length = 0
        reads = []
        subscribe = async () => ({ subscribed: true })
        const event = {
            sender: ipcRenderer,
            ports: [],
            defaultPrevented: false,
            preventDefault: () => {}
        }
        vi.mocked(emitBridgePush)
            .mockReset()
            .mockImplementation((channel, payload) => {
                vi.mocked(ipcRenderer.on).mock.lastCall?.[1](event, { channel, payload })
            })
        vi.mocked(ipcRenderer.invoke).mockImplementation(
            async (_ipc, request: ServiceBridgeInvokeRequest) => ({
                success: true,
                data: await handleServiceBridgeInvoke(request.channel, request.payload)
            })
        )
        vi.spyOn(supervisor, 'hasProcess').mockReturnValue(true)
        // Keep unrelated epoch recovery out of this fixture, not epoch observation.
        supervisor['hydratedObservation'] = supervisor['epochObservation'] + 1
        notify('heartbeat', {})
        supervisor['hydratedObservation'] = supervisor['epochObservation']
        vi.spyOn(supervisor, 'callProcess').mockImplementation(async (_name, rpc, params) => {
            calls.push({ method: rpc, params })
            if (rpc === 'engine:subscribe') return subscribe()
            if (rpc === method) return reads.shift()?.() ?? snapshot()
            return {}
        })
        vi.spyOn(supervisor, 'sendProcess').mockImplementation((_name, rpc, params) => {
            calls.push({ method: rpc, params })
        })
        vi.spyOn(supervisor, 'reportError').mockImplementation(() => {})
    })

    afterEach(async () => {
        await close()
        await close(replacementView)
        supervisor['invalidateEpochRecovery']()
        vi.restoreAllMocks()
    })

    it.each(['ollama', 'llamacpp'])(
        'refuses a stale %s update without lifecycle RPCs',
        async engineType => {
            const state = getModularBridgeState()
            vi.spyOn(state, 'getSelfId').mockReturnValue('self')
            for (const nodeId of ['self', 'peer']) {
                const stale = JSON.stringify({ command: 'update', engineType, nodeId })
                await handleServiceBridgeInvoke('engine:command', JSON.parse(stale))
            }
            expect(calls.length).toBe(0)
        }
    )

    it('delivers inspection frames without copying their bodies into service logs', () => {
        const broker = new JsonRpcSubprocess('broker', 'unused')
        const logged = vi.fn()
        const delivered = vi.fn()
        const reply = vi.fn()
        broker.on('log', logged)
        broker.on('notification', delivered)
        broker['pending'].set(1, { method, resolve: reply, reject: vi.fn() })
        broker['handleStdout'](JSON.stringify({ jsonrpc: '2.0', id: 1, result: snapshot() }))
        broker['handleStdout'](JSON.stringify({ jsonrpc: '2.0', id: 1, result: snapshot() }))
        broker['handleStdout'](
            JSON.stringify({
                jsonrpc: '2.0',
                method: 'broker:engine-updates-source',
                params: { generation: 1, ready: true },
                epoch: 'one',
                seq: 1
            })
        )
        expect(reply.mock.calls.length).toBe(1)
        expect(delivered.mock.calls.length).toBe(1)
        expect(logged.mock.calls.length).toBe(0)
    })

    it('subscribes before a target-free local read; manual refresh is read only', async () => {
        const ack = deferred()
        subscribe = () => ack.promise
        await open()
        expect(calls.map(call => call.method)).toEqual(['engine:subscribe'])
        ack.resolve({ subscribed: true })
        await flush()
        expect(calls[1]).toEqual({ method, params: {} })
        expect(lastInspection()).toMatchObject({
            viewId: localView,
            status: 'ready',
            entries: snapshot().entries
        })
        await refresh()
        await flush()
        expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method, method])
    })

    it('does not read after refused subscription and resubscribes on explicit retry', async () => {
        subscribe = async () => ({ subscribed: false })
        await open()
        await flush()
        expect(calls.map(call => call.method)).toEqual(['engine:subscribe'])
        expect(lastInspection()).toMatchObject({ status: 'unavailable' })
        subscribe = async () => ({ subscribed: true })
        await refresh()
        await flush()
        expect(calls.map(call => call.method)).toEqual([
            'engine:subscribe',
            'engine:subscribe',
            method
        ])
        expect(lastInspection()).toMatchObject({ status: 'ready' })
    })

    it('buffers only the newest matching push during hydration and ignores stale and raw events', async () => {
        const pending = deferred()
        reads.push(() => pending.promise)
        await open()
        await flush()
        const updated = snapshot(1, 4)
        updated.entries[0].bundleVersion = 'v1.0.0'
        changed(updated)
        changed(snapshot(1, 2))
        pending.resolve(snapshot())
        await flush()
        expect(lastInspection()).toMatchObject({ entries: updated.entries })
        changed(snapshot(1, 3))
        changed(snapshot(1, 5, otherInstance))
        notify('engine:updates-changed', snapshot(1, 6))
        notify('broker:engine-updates-changed', snapshot(1, 7), 'one', 'engine-manager')
        expect(lastInspection()).toMatchObject({ entries: updated.entries })
        expect(calls.length).toBe(2)
    })

    it.each(['before', 'after'])(
        'hydrates once when reactivation lands %s the pending subscription ack',
        async activation => {
            const ack = deferred()
            subscribe = () => ack.promise
            await open()
            source(1, false)
            expect(lastInspection()).toMatchObject({ status: 'unavailable' })
            expect(calls.map(call => call.method)).toEqual(['engine:subscribe'])
            if (activation === 'before') source(2, true)
            expect(calls.map(call => call.method)).toEqual(['engine:subscribe'])

            reads.push(async () => snapshot(2))
            ack.resolve({ subscribed: true })
            await flush()
            if (activation === 'after') {
                expect(calls.map(call => call.method)).toEqual(['engine:subscribe'])
                source(2, true)
                await flush()
            }
            expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method])
            expect(lastInspection()).toMatchObject({ status: 'ready' })
        }
    )

    it('ignores a mismatched instance during refresh once the source is established', async () => {
        await open()
        await flush()
        const pending = deferred()
        reads.push(() => pending.promise)
        await refresh()
        changed(snapshot(1, 9, otherInstance))
        const next = snapshot(1, 3)
        next.entries[0].bundleVersion = 'v1.2.3'
        changed(next)
        pending.resolve(snapshot(1, 2))
        await flush()
        expect(lastInspection()).toMatchObject({ status: 'ready', entries: next.entries })
    })

    it('fences an older response on a newer full event without projecting its identity', async () => {
        const pending = deferred()
        const next = snapshot(2, 1, otherInstance)
        next.entries[0].bundleVersion = 'v1.2.3'
        reads.push(
            () => pending.promise,
            async () => next
        )
        await open()
        await flush()
        changed(next)
        expect(lastInspection()).toMatchObject({ status: 'checking' })
        pending.resolve(snapshot())
        await flush()
        expect(lastInspection()).toMatchObject({ status: 'ready', entries: next.entries })
        expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method, method])
    })

    it.each([
        ['path-like text', '/fixture/local/bin'],
        ['URL-like text', 'https://example.invalid/fixture'],
        ['digest-like text', 'a'.repeat(64)],
        ['free text', 'synthetic renderer text'],
        ['uppercase UUID', localView.toUpperCase()],
        ['wrong UUID version', '80798645-5e45-5caa-bb71-20aa4b0cf665'],
        ['wrong UUID variant', '80798645-5e45-4caa-7b71-20aa4b0cf665'],
        ['trailing whitespace', `${localView}\n`]
    ])('ignores %s as a renderer view ID', async (_label, invalidView) => {
        await open()
        await flush()
        const before = vi.mocked(emitBridgePush).mock.calls.length
        await open(invalidView)
        await refresh(invalidView)
        await close(invalidView)
        await flush()
        expect(vi.mocked(emitBridgePush).mock.calls.length).toBe(before)
        expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method])

        const next = snapshot(1, 2)
        next.entries[0].bundleVersion = 'v1.2.3'
        changed(next)
        expect(lastInspection()).toMatchObject({
            viewId: localView,
            status: 'ready',
            entries: next.entries
        })
    })

    it('does not open inspection when a stale renderer supplies an explicit target', async () => {
        await handleServiceBridgeInvoke(
            'engines:inspection-view',
            JSON.parse(JSON.stringify({ action: 'open', viewId: localView, nodeId: 'peer' }))
        )
        await flush()
        expect(calls.length).toBe(0)
    })

    it('clears on retirement and coalesces one hydration when retry activates a source', async () => {
        await open()
        await flush()
        source(2, false)
        expect(lastInspection()).toMatchObject({ status: 'unavailable' })
        expect(calls.length).toBe(2)
        const retry = deferred()
        reads.push(
            () => retry.promise,
            async () => snapshot(3, 1, otherInstance)
        )
        await refresh()
        source(3, true)
        retry.resolve(snapshot(3, 1, otherInstance))
        await flush()
        expect(lastInspection()).toMatchObject({ status: 'ready' })
        expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method, method, method])
    })

    it('discards a pending local read after closing or switching the view', async () => {
        const old = deferred()
        reads.push(
            () => old.promise,
            async () => snapshot(2)
        )
        await open()
        await flush()
        await close()
        await open(replacementView)
        await flush()
        old.resolve(snapshot(3))
        await flush()
        expect(lastInspection()).toMatchObject({ viewId: replacementView, status: 'ready' })
        const oldReady = vi.mocked(emitBridgePush).mock.calls.some(([channel, value]) => {
            if (channel !== 'engines:inspection' || !value || typeof value !== 'object')
                return false
            return (
                'viewId' in value &&
                value.viewId === localView &&
                'status' in value &&
                value.status === 'ready'
            )
        })
        expect(oldReady).toBe(false)
    })

    it('fails closed on malformed data and on an unavailable inspection RPC', async () => {
        await open()
        await flush()
        changed({ ...snapshot(1, 2), entries: [{ engine: 'ollama', bundleVersion: 'invalid' }] })
        expect(lastInspection()).toMatchObject({ status: 'unavailable' })
        reads.push(async () => {
            throw new Error('method not found')
        })
        await refresh()
        await flush()
        expect(lastInspection()).toMatchObject({ status: 'unavailable' })
        expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method, method])
    })

    it('renders local facts with Refresh only, and drops facts when collapsed or on a peer', async () => {
        vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
        vi.stubGlobal('pairApi', { engines: api })
        useConnectionStore.setState({ selfId: 'local' })
        const element = document.createElement('div')
        const root = createRoot(element)
        try {
            const render = (nodeId: string, inspectionActive: boolean) =>
                act(async () => {
                    root.render(createElement(NodeEngineSettings, { nodeId, inspectionActive }))
                })
            await render('local', false)
            expect(calls.length).toBe(0)
            await render('local', true)
            expect(element.textContent).toContain('Installed build unknown (no recorded artifact)')
            expect(element.textContent).toContain('PAIR includes v0.40.15')
            const buttons = [...element.querySelectorAll('button')]
            expect(buttons.map(button => button.textContent)).toEqual(['Refresh'])
            expect(element.querySelectorAll('a').length).toBe(0)
            await act(async () => buttons[0].click())
            expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method, method])
            await render('local', false)
            expect(element.textContent).not.toContain('PAIR includes')
            await render('local', true)
            expect(calls.map(call => call.method)).toEqual([
                'engine:subscribe',
                method,
                method,
                'engine:subscribe',
                method
            ])
            await render('peer', true)
            expect(element.textContent).not.toContain('PAIR includes')
            expect(element.querySelectorAll('button').length).toBe(0)
        } finally {
            await act(async () => root.unmount())
            useConnectionStore.setState({ selfId: null })
            vi.unstubAllGlobals()
        }
    })

    it('reopens a never-established renderer view after an IPC rejection', async () => {
        vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
        vi.stubGlobal('pairApi', { engines: api })
        useConnectionStore.setState({ selfId: 'local' })
        vi.mocked(ipcRenderer.invoke).mockRejectedValueOnce(new Error('fixture bridge unavailable'))
        const element = document.createElement('div')
        const root = createRoot(element)
        try {
            await act(async () => {
                root.render(
                    createElement(NodeEngineSettings, { nodeId: 'local', inspectionActive: true })
                )
            })
            expect(element.textContent).toContain('Engine inspection unavailable')
            expect(calls).toEqual([])
            await act(async () => {
                const refresh = element.querySelector('button')
                refresh?.click()
                refresh?.click()
            })
            expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method])
            expect(element.textContent).toContain('PAIR includes v0.40.15')
            await act(async () => element.querySelector('button')?.click())
            expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method, method])
        } finally {
            await act(async () => root.unmount())
            useConnectionStore.setState({ selfId: null })
            vi.unstubAllGlobals()
        }
    })

    it('retires the active renderer view on page teardown without React cleanup', async () => {
        vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
        vi.stubGlobal('pairApi', { engines: api })
        useConnectionStore.setState({ selfId: 'local' })
        const root = createRoot(document.createElement('div'))
        try {
            await act(async () => {
                root.render(
                    createElement(NodeEngineSettings, { nodeId: 'local', inspectionActive: true })
                )
            })
            await act(async () => {
                window.dispatchEvent(new Event('pagehide'))
                source(2, true)
            })
            expect(calls.map(call => call.method)).toEqual(['engine:subscribe', method])
        } finally {
            await act(async () => root.unmount())
            useConnectionStore.setState({ selfId: null })
            vi.unstubAllGlobals()
        }
    })

    it('clears pending facts on disconnect and resubscribes in the new epoch', async () => {
        const pending = deferred()
        const current = snapshot(1, 1, otherInstance)
        current.entries[0].bundleVersion = 'v2.0.0'
        const old = snapshot(9, 99)
        old.entries[0].bundleVersion = 'v9.0.0'
        reads.push(
            () => pending.promise,
            async () => current
        )
        await open()
        await flush()
        supervisor['invalidateEpochRecovery']()
        expect(lastInspection()).toMatchObject({ status: 'unavailable' })
        supervisor['hydratedObservation'] = supervisor['epochObservation'] + 1
        notify('heartbeat', {}, 'two')
        await flush()
        expect(lastInspection()).toMatchObject({ status: 'ready', entries: current.entries })
        pending.resolve(old)
        await flush()
        expect(lastInspection()).toMatchObject({ status: 'ready', entries: current.entries })
        expect(calls.map(call => call.method)).toEqual([
            'engine:subscribe',
            method,
            'engine:subscribe',
            method
        ])
    })
})
