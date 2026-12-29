// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import fs from 'fs'
import os from 'os'
import path from 'path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { WorkerStatus } from '@/shared/types/workers'

const mocks = vi.hoisted(() => {
    type EventArg = string | number | boolean | object
    type Listener = (...args: EventArg[]) => void

    class FakeEmitter {
        private listeners = new Map<string, Listener[]>()

        on(event: string, listener: Listener): this {
            this.listeners.set(event, [...(this.listeners.get(event) ?? []), listener])
            return this
        }

        once(event: string, listener: Listener): this {
            return this.on(event, listener)
        }

        emit(event: string, ...args: EventArg[]): void {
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

    return { BrowserWindow: FakeBrowserWindow, data: '/unused-test-data' }
})

vi.mock('electron', () => ({
    BrowserWindow: mocks.BrowserWindow,
    nativeImage: { createFromPath: () => ({}) },
    app: { isPackaged: true, getPath: () => mocks.data, getVersion: () => '1.4.1' }
}))
vi.mock('@electron-toolkit/utils', () => ({ is: { dev: false } }))
vi.mock('@/electron/open-external', () => ({ openExternalSafe: vi.fn() }))
vi.mock('electron-log', () => ({ default: { warn: vi.fn() } }))
vi.mock('@/shared/utils/log', () => ({
    createStructuredLogger: () => ({
        info: vi.fn(),
        warn: vi.fn(),
        error: vi.fn(),
        verbose: vi.fn()
    })
}))

const platform = Object.getOwnPropertyDescriptor(process, 'platform')
const arch = Object.getOwnPropertyDescriptor(process, 'arch')
const execPath = Object.getOwnPropertyDescriptor(process, 'execPath')
const id = '0123456789abcdef'
const fixed = ['scanner', 'proxy', 'node-info', 'settings']
const marker = () => path.join(mocks.data, 'app-update', 'confirmed.json')
const healthy = (): WorkerStatus[] =>
    fixed.map(name => ({
        name,
        state: 'running',
        healthy: true,
        attempts: 0,
        restartOnHang: name !== 'proxy',
        since: 'now'
    }))

async function load() {
    const windows = await vi.importActual<typeof import('@/electron/window')>('@/electron/window')
    const { confirmUpdateWhenHealthy } = await vi.importActual<
        typeof import('@/electron/updater/mac-recovery')
    >('@/electron/updater/mac-recovery')
    windows.createOverviewWindow()
    const window = mocks.BrowserWindow.instances.at(-1)
    if (!window) throw new Error('createOverviewWindow did not create a window')
    return { ...windows, confirmUpdateWhenHealthy, window }
}

beforeEach(() => {
    // The mounted flag lives as long as the process, so each test gets its own.
    vi.resetModules()
    vi.useFakeTimers()
    mocks.BrowserWindow.instances = []
    Object.defineProperty(process, 'platform', { value: 'darwin' })
    Object.defineProperty(process, 'arch', { value: 'arm64' })
    Object.defineProperty(process, 'execPath', {
        value: '/Applications/PAIR.app/Contents/MacOS/PAIR'
    })
    mocks.data = fs.mkdtempSync(path.join(os.tmpdir(), 'pair-mounted-'))
    fs.mkdirSync(path.dirname(marker()), { mode: 0o700 })
    fs.writeFileSync(
        path.join(path.dirname(marker()), 'record.json'),
        JSON.stringify({
            schema: 1,
            id,
            step: 'confirming',
            reason: '',
            fromVersion: '1.4.0',
            toVersion: '1.4.1',
            installedApp: '/Applications/PAIR.app',
            stagedApp: `/Applications/.PAIR-update-${id}.app`,
            requiredWorkers: fixed,
            oldApp: { inode: '7', created: '1' },
            newApp: { inode: '8', created: '2' }
        })
    )
})

afterEach(() => {
    for (const window of mocks.BrowserWindow.instances) window.emit('closed')
    vi.useRealTimers()
    if (platform) Object.defineProperty(process, 'platform', platform)
    if (arch) Object.defineProperty(process, 'arch', arch)
    if (execPath) Object.defineProperty(process, 'execPath', execPath)
    fs.rmSync(mocks.data, { recursive: true, force: true })
})

describe.skipIf(platform?.value === 'win32')('confirmation needs a mounted Overview', () => {
    it('does not confirm healthy workers when Overview never reports ready', async () => {
        const { confirmUpdateWhenHealthy, markOverviewReady, window } = await load()
        const confirming = confirmUpdateWhenHealthy(async () => healthy())
        // Only the current Overview counts as the sender.
        markOverviewReady(window.webContents.id + 1000)
        await vi.advanceTimersByTimeAsync(122_000)
        await confirming
        expect(fs.existsSync(marker())).toBe(false)
    })

    it('does not confirm when the page failed to load', async () => {
        const { confirmUpdateWhenHealthy, window } = await load()
        window.webContents.emit('did-fail-load', {}, -6, 'ERR_FILE_NOT_FOUND', 'file:///', true)
        const confirming = confirmUpdateWhenHealthy(async () => healthy())
        await vi.advanceTimersByTimeAsync(122_000)
        await confirming
        expect(fs.existsSync(marker())).toBe(false)
    })

    it('confirms when Overview reports ready late but in time', async () => {
        const { confirmUpdateWhenHealthy, markOverviewReady, window } = await load()
        const confirming = confirmUpdateWhenHealthy(async () => healthy())
        await vi.advanceTimersByTimeAsync(110_000)
        expect(fs.existsSync(marker())).toBe(false)
        markOverviewReady(window.webContents.id)
        await vi.advanceTimersByTimeAsync(2_000)
        await confirming
        expect(fs.existsSync(marker())).toBe(true)
    })

    it.each(['closed', 'reloaded'])(
        'confirms after a ready Overview is %s before the workers are healthy',
        async change => {
            const { confirmUpdateWhenHealthy, markOverviewReady, window } = await load()
            let workers: WorkerStatus[] = []
            const confirming = confirmUpdateWhenHealthy(async () => workers)
            markOverviewReady(window.webContents.id)
            if (change === 'closed') window.emit('closed')
            else window.webContents.emit('did-navigate')
            workers = healthy()
            await vi.advanceTimersByTimeAsync(2_000)
            await confirming
            expect(fs.existsSync(marker())).toBe(true)
        }
    )

    it('does not confirm a ready Overview while a worker is unhealthy', async () => {
        const { confirmUpdateWhenHealthy, markOverviewReady, window } = await load()
        markOverviewReady(window.webContents.id)
        const confirming = confirmUpdateWhenHealthy(async () => healthy().slice(1))
        await vi.advanceTimersByTimeAsync(122_000)
        await confirming
        expect(fs.existsSync(marker())).toBe(false)
    })
})
