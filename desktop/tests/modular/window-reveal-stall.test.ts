// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

/**
 * A renderer whose `file://` navigation never completes emits no `did-finish-load`,
 * no `did-fail-load` and no `render-process-gone` — nothing paints and nothing
 * reports an error. Revealing that window puts its bare black `backgroundColor`
 * on screen with no way for the user to read, act on, or recover from it, so the
 * reveal must wait for content and the stalled load must be retried.
 */

const mocks = vi.hoisted(() => {
    type Listener = (...args: unknown[]) => void

    class FakeEmitter {
        private listeners = new Map<string, Listener[]>()

        on(event: string, listener: Listener): this {
            const existing = this.listeners.get(event) ?? []
            existing.push(listener)
            this.listeners.set(event, existing)
            return this
        }

        once(event: string, listener: Listener): this {
            return this.on(event, listener)
        }

        emit(event: string, ...args: unknown[]): void {
            for (const listener of [...(this.listeners.get(event) ?? [])]) listener(...args)
        }
    }

    let nextContentsId = 1
    class FakeWebContents extends FakeEmitter {
        id = nextContentsId++
        send = vi.fn()
        setWindowOpenHandler = vi.fn()
        getURL = vi.fn(() => 'file:///index.html')
        isDestroyed = vi.fn(() => false)
    }

    class FakeBrowserWindow extends FakeEmitter {
        static instances: FakeBrowserWindow[] = []

        static getAllWindows(): FakeBrowserWindow[] {
            return FakeBrowserWindow.instances
        }

        webContents = new FakeWebContents()
        show = vi.fn()
        focus = vi.fn()
        loadFile = vi.fn(() => Promise.resolve())
        loadURL = vi.fn(() => Promise.resolve())
        isMaximized = vi.fn(() => false)
        isDestroyed = vi.fn(() => false)

        constructor() {
            super()
            FakeBrowserWindow.instances.push(this)
        }
    }

    return {
        BrowserWindow: FakeBrowserWindow,
        logged: [] as { level: string; sublevel?: string; message: string }[]
    }
})

vi.mock('electron', () => ({
    BrowserWindow: mocks.BrowserWindow,
    nativeImage: { createFromPath: () => ({}) }
}))

vi.mock('@electron-toolkit/utils', () => ({ is: { dev: false } }))

vi.mock('@/electron/open-external', () => ({ openExternalSafe: vi.fn() }))

vi.mock('@/shared/utils/log', () => {
    const record =
        (level: string) =>
        (payload: { sublevel?: string; message: string }): void => {
            mocks.logged.push({ level, ...payload })
        }
    return {
        createStructuredLogger: () => ({
            info: record('info'),
            warn: record('warn'),
            error: record('error'),
            verbose: record('verbose')
        })
    }
})

import { createOverviewWindow, markOverviewReady, showOverviewMessage } from '@/electron/window'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import type { OverviewMessage } from '@/shared/types/overview'

/** The reveal reasons recorded so far, in order. */
function shownReasons(): string[] {
    return mocks.logged
        .filter(entry => entry.message.includes('window shown via'))
        .map(entry => entry.message.replace(/^.*window shown via (\S+).*$/, '$1'))
}

function stallErrors(): string[] {
    return mocks.logged
        .filter(entry => entry.level === 'error' && entry.sublevel === 'renderer-stall')
        .map(entry => entry.message)
}

function openOverview(): InstanceType<typeof mocks.BrowserWindow> {
    createOverviewWindow()
    const window = mocks.BrowserWindow.instances.at(-1)
    if (!window) throw new Error('createOverviewWindow did not create a window')
    return window
}

describe('overview window reveal', () => {
    beforeEach(() => {
        vi.useFakeTimers()
        mocks.BrowserWindow.instances = []
        mocks.logged.length = 0
    })

    afterEach(() => {
        // Releases the module-level overview reference so the next test opens a
        // fresh window instead of focusing this one.
        for (const window of mocks.BrowserWindow.instances) window.emit('closed')
        vi.useRealTimers()
    })

    it('acknowledges a background notice only after sending it to a ready Overview', () => {
        const first = openOverview()
        const message = { id: 'test-update', title: 'Application update', body: 'Update complete.' }
        const delivered = vi.fn()
        // A closed, not-yet-ready window does not consume the notice.
        showOverviewMessage({ ...message, kind: 'update' }, delivered)
        first.emit('closed')
        expect(first.focus).not.toHaveBeenCalled()
        expect(first.webContents.send).not.toHaveBeenCalled()
        expect(delivered).not.toHaveBeenCalled()
        const next = openOverview()
        expect(next.webContents.send).not.toHaveBeenCalled()
        expect(delivered).not.toHaveBeenCalled()
        markOverviewReady(first.webContents.id)
        expect(next.webContents.send).not.toHaveBeenCalled()
        markOverviewReady(next.webContents.id)
        markOverviewReady(next.webContents.id)
        expect(next.webContents.send).toHaveBeenCalledExactlyOnceWith('overview:command', {
            type: 'message',
            message: { ...message, kind: 'update' }
        })
        expect(delivered).toHaveBeenCalledOnce()
        expect(delivered.mock.invocationCallOrder[0]).toBeGreaterThan(
            next.webContents.send.mock.invocationCallOrder[0]
        )
        expect(next.focus).not.toHaveBeenCalled()
    })

    it.each(['cancelled', 'aborted', 'failed subframe'])(
        'delivers commands after a %s navigation',
        outcome => {
            const { webContents } = openOverview()
            markOverviewReady(webContents.id)
            const url = 'https://example.test/'
            webContents.emit('did-start-navigation', {
                url,
                isMainFrame: true,
                isSameDocument: false
            })
            if (outcome === 'cancelled') {
                const preventDefault = vi.fn()
                webContents.emit('will-navigate', { preventDefault }, url)
                expect(preventDefault).toHaveBeenCalledOnce()
            } else {
                const aborted = outcome === 'aborted'
                webContents.emit(
                    'did-fail-load',
                    {},
                    aborted ? -3 : -2,
                    aborted ? 'ERR_ABORTED' : 'ERR_FAILED',
                    url,
                    aborted
                )
            }
            const message: OverviewMessage = {
                id: 'failed-navigation',
                kind: 'update',
                title: 'Update',
                body: 'Done.'
            }
            const delivered = vi.fn()
            try {
                showOverviewMessage(message, delivered)
                expect(webContents.send).toHaveBeenCalledExactlyOnceWith('overview:command', {
                    type: 'message',
                    message
                })
                expect(delivered).toHaveBeenCalledOnce()
            } finally {
                // Do not leave this command in the shared queue if the assertion fails.
                markOverviewReady(webContents.id)
            }
        }
    )

    it('queues a notice after a main-frame error until the next page reports ready', () => {
        const { webContents } = openOverview()
        markOverviewReady(webContents.id)
        const url = 'file:///index.html'
        // The error page replaces Overview without a did-navigate event.
        webContents.emit('did-fail-load', {}, -2, 'ERR_FAILED', url, true)
        const message: OverviewMessage = {
            id: 'after-main-frame-error',
            kind: 'update',
            title: 'Update',
            body: 'Done.'
        }
        const delivered = vi.fn()
        try {
            showOverviewMessage(message, delivered)
            expect(webContents.send).not.toHaveBeenCalled()
            expect(delivered).not.toHaveBeenCalled()
            webContents.emit('did-navigate', {}, url, 200, 'OK')
            markOverviewReady(webContents.id)
            markOverviewReady(webContents.id)
            expect(webContents.send).toHaveBeenCalledExactlyOnceWith('overview:command', {
                type: 'message',
                message
            })
            expect(delivered).toHaveBeenCalledOnce()
        } finally {
            markOverviewReady(webContents.id)
        }
    })

    it('queues commands after reload commits and stays ready after load completion', () => {
        const { webContents } = openOverview()
        markOverviewReady(webContents.id)
        const url = 'file:///index.html'
        // A main-frame commit replaces the ready document even when its URL is unchanged.
        webContents.emit('did-navigate', {}, url, 200, 'OK')
        const message: OverviewMessage = {
            id: 'reloaded',
            kind: 'update',
            title: 'Update',
            body: 'Done.'
        }
        const delivered = vi.fn()
        showOverviewMessage(message, delivered)
        expect(webContents.send).not.toHaveBeenCalled()
        expect(delivered).not.toHaveBeenCalled()
        markOverviewReady(webContents.id)
        expect(webContents.send).toHaveBeenCalledExactlyOnceWith('overview:command', {
            type: 'message',
            message
        })
        expect(delivered).toHaveBeenCalledOnce()
        webContents.emit('dom-ready')
        webContents.emit('did-finish-load')
        webContents.emit('did-stop-loading')
        webContents.emit('did-navigate-in-page', {}, `${url}#overview`, true)
        showOverviewMessage({ ...message, id: 'after-load' })
        expect(webContents.send).toHaveBeenNthCalledWith(2, 'overview:command', {
            type: 'message',
            message: { ...message, id: 'after-load' }
        })
    })

    it('queues commands after the renderer process goes away', () => {
        const { webContents } = openOverview()
        markOverviewReady(webContents.id)
        webContents.emit('render-process-gone', {}, { reason: 'killed', exitCode: 1 })
        const message: OverviewMessage = {
            id: 'after-crash',
            kind: 'update',
            title: 'Update',
            body: 'Done.'
        }
        showOverviewMessage(message)
        expect(webContents.send).not.toHaveBeenCalled()
        markOverviewReady(webContents.id)
        expect(webContents.send).toHaveBeenCalledExactlyOnceWith('overview:command', {
            type: 'message',
            message
        })
    })

    it('keeps an unpainted window hidden when the fallback timer elapses', () => {
        const window = openOverview()

        vi.advanceTimersByTime(4000)

        expect(window.show).not.toHaveBeenCalled()
        expect(shownReasons()).toEqual([])
    })

    it('reveals a window whose renderer loaded before the fallback timer', () => {
        const window = openOverview()

        vi.advanceTimersByTime(1000)
        window.webContents.emit('did-finish-load')
        vi.advanceTimersByTime(3000)

        expect(window.show).toHaveBeenCalledOnce()
        expect(shownReasons()).toEqual(['fallback-timer'])
    })

    it('reveals as soon as a slow load lands after the fallback timer', () => {
        const window = openOverview()

        vi.advanceTimersByTime(4000)
        expect(window.show).not.toHaveBeenCalled()

        window.webContents.emit('did-finish-load')

        expect(window.show).toHaveBeenCalledOnce()
        expect(shownReasons()).toEqual(['renderer-loaded'])
    })

    it('reveals immediately on ready-to-show and stops watching for a stall', () => {
        const window = openOverview()

        window.emit('ready-to-show')

        expect(shownReasons()).toEqual(['ready-to-show'])

        vi.advanceTimersByTime(60_000)

        expect(window.loadFile).toHaveBeenCalledTimes(1)
        expect(stallErrors()).toEqual([])
    })

    it('does not retry the load of a renderer that finished loading', () => {
        const window = openOverview()

        window.webContents.emit('did-finish-load')
        vi.advanceTimersByTime(60_000)

        expect(window.loadFile).toHaveBeenCalledTimes(1)
        expect(stallErrors()).toEqual([])
    })

    it('retries a stalled load, and reveals it unpainted only as a last resort', () => {
        const window = openOverview()

        expect(window.loadFile).toHaveBeenCalledTimes(1)

        vi.advanceTimersByTime(10_000)
        expect(window.loadFile).toHaveBeenCalledTimes(2)
        expect(window.show).not.toHaveBeenCalled()

        vi.advanceTimersByTime(10_000)
        expect(window.loadFile).toHaveBeenCalledTimes(3)
        expect(window.show).not.toHaveBeenCalled()

        vi.advanceTimersByTime(10_000)
        expect(window.loadFile).toHaveBeenCalledTimes(3)
        expect(shownReasons()).toEqual(['renderer-stalled'])
        expect(stallErrors()).toHaveLength(3)
    })

    it('reveals a retried renderer that eventually loads', () => {
        const window = openOverview()

        vi.advanceTimersByTime(10_000)
        expect(window.loadFile).toHaveBeenCalledTimes(2)

        window.webContents.emit('did-finish-load')

        expect(shownReasons()).toEqual(['renderer-loaded'])

        vi.advanceTimersByTime(60_000)
        expect(window.loadFile).toHaveBeenCalledTimes(2)
    })
})

describe('Overview inspection lifetime', () => {
    const supervisor = getModularSupervisor()
    const inspect = 'broker:inspect-engine-updates'
    const oldView = '924304ad-0095-4186-8514-d06f3bf9b05f'
    const replacementView = '67060cf0-aad5-43a9-b5e7-d5d4f15c3437'
    const requests: string[] = []

    function ready(generation: number) {
        supervisor['handleNotification']({
            source: 'broker',
            method: 'broker:engine-updates-source',
            epoch: 'inspection',
            params: { generation, ready: true }
        })
    }

    function skipUnrelatedRecovery() {
        supervisor['hydratedObservation'] = supervisor['epochObservation'] + 1
    }

    beforeEach(() => {
        vi.useFakeTimers()
        requests.length = 0
        mocks.BrowserWindow.instances = []
        vi.spyOn(supervisor, 'hasProcess').mockReturnValue(true)
        vi.spyOn(supervisor, 'callProcess').mockImplementation(async (_name, method) => {
            requests.push(method)
            return method === 'engine:subscribe' ? { subscribed: true } : undefined
        })
        skipUnrelatedRecovery()
        supervisor.noteEpoch('inspection')
    })

    afterEach(() => {
        supervisor.setInspectionView({ action: 'close', viewId: oldView })
        supervisor.setInspectionView({ action: 'close', viewId: replacementView })
        supervisor['invalidateEpochRecovery']()
        for (const window of mocks.BrowserWindow.instances) window.emit('closed')
        vi.restoreAllMocks()
        vi.useRealTimers()
    })

    it.each(['render-process-gone', 'destroyed', 'closed'])(
        'does not hydrate from ready or epoch after %s without renderer cleanup',
        async event => {
            const window = openOverview()
            supervisor.setInspectionView({ action: 'open', viewId: oldView })
            await vi.advanceTimersByTimeAsync(0)
            expect(requests).toEqual(['engine:subscribe', inspect])

            if (event === 'closed') window.emit(event)
            else window.webContents.emit(event, {}, { reason: 'killed', exitCode: 1 })
            ready(1)
            await vi.advanceTimersByTimeAsync(0)
            skipUnrelatedRecovery()
            supervisor.noteEpoch('inspection-reconnected')
            await vi.advanceTimersByTimeAsync(0)
            expect(requests).toEqual(['engine:subscribe', inspect])
        }
    )

    it('drops the retired lease without clearing a replacement window when old events arrive', async () => {
        const old = openOverview()
        supervisor.setInspectionView({ action: 'open', viewId: oldView })
        await vi.advanceTimersByTimeAsync(0)

        old.isDestroyed.mockReturnValue(true)
        const next = openOverview()
        expect(next).not.toBe(old)
        ready(1)
        await vi.advanceTimersByTimeAsync(0)
        expect(requests).toEqual(['engine:subscribe', inspect])

        supervisor.setInspectionView({ action: 'open', viewId: replacementView })
        await vi.advanceTimersByTimeAsync(0)
        old.webContents.emit('render-process-gone', {}, { reason: 'killed', exitCode: 1 })
        old.webContents.emit('destroyed')
        old.emit('closed')
        expect(openOverview()).toBe(next)
        ready(2)
        await vi.advanceTimersByTimeAsync(0)
        expect(requests).toEqual([
            'engine:subscribe',
            inspect,
            'engine:subscribe',
            inspect,
            inspect
        ])
    })
})
