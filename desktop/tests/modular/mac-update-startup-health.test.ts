// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import fs from 'fs'
import os from 'os'
import path from 'path'
import { afterAll, afterEach, beforeEach, expect, it, vi } from 'vitest'
import '@/electron/main'
import type { WorkerStatus } from '@/shared/types/workers'
import type { ConnectorStatus } from '@/shared/types/ipc-channels'

const mocks = vi.hoisted(() => {
    const startup: { ready: () => Promise<void>; data: string; status: ConnectorStatus } = {
        ready: async () => {},
        data: '/unused-test-data',
        status: 'connecting'
    }
    const listeners = new Map<string, (event: { preventDefault: () => void }) => void>()
    const app = {
        isPackaged: true,
        getPath: () => startup.data,
        getVersion: () => '1.4.1',
        requestSingleInstanceLock: () => true,
        on: (event: string, listener: (event: { preventDefault: () => void }) => void) =>
            listeners.set(event, listener),
        commandLine: { appendSwitch: vi.fn() },
        whenReady: () => ({
            then: (ready: () => Promise<void>) => {
                startup.ready = ready
            }
        })
    }
    const on = process.on.bind(process)
    vi.spyOn(process, 'on').mockImplementation((event, listener) => {
        if (event === 'SIGINT' || event === 'SIGTERM' || event === 'exit') return process
        return on(event, listener)
    })
    const readWorkers = vi.fn(async (): Promise<WorkerStatus[]> => [])
    return {
        startup,
        app,
        readWorkers,
        listeners,
        startRemoteUpdates: vi.fn(),
        stopRemoteUpdates: vi.fn(),
        connect: vi.fn(),
        confirm: vi.fn<(read: () => Promise<WorkerStatus[]>) => Promise<void>>()
    }
})

vi.mock('electron', () => ({
    app: mocks.app,
    session: {
        defaultSession: {
            setPermissionRequestHandler: vi.fn(),
            webRequest: { onHeadersReceived: vi.fn() }
        }
    }
}))
vi.mock('@electron-toolkit/utils', () => ({
    is: { dev: false },
    electronApp: { setAppUserModelId: vi.fn() }
}))
vi.mock('@/electron/csp', () => ({}))
vi.mock('@/electron/application-icon-menu', () => ({ registerApplicationIconMenu: vi.fn() }))
vi.mock('@/electron/window', () => ({
    createOverviewWindow: vi.fn(),
    overviewHasMounted: () => true
}))
vi.mock('electron-log', () => ({ default: { warn: vi.fn() } }))
vi.mock('@/electron/window-shortcuts', () => ({}))
vi.mock('@/electron/tray', () => ({ initTray: vi.fn(), destroyTray: vi.fn() }))
vi.mock('@/shared/utils/log', () => ({
    createStructuredLogger: () => ({ info: vi.fn(), error: vi.fn() })
}))
vi.mock('@/electron/config/ui-config', () => ({ loadUiConfig: vi.fn() }))
vi.mock('@/shared/utils/platform', () => ({ currentPlatform: () => 'darwin' }))
vi.mock('@/electron/path', () => ({ migrateAppData: vi.fn() }))
vi.mock('@/electron/services/mac-privilege-service', () => ({ macPrivilege: {} }))
vi.mock('@/electron/services/mac-helper-setup', () => ({ runMacHelperSetup: vi.fn() }))
vi.mock('@/electron/ipc', () => ({ registerAllIpc: vi.fn() }))
vi.mock('@/electron/connector', () => ({
    initializeConnector: mocks.connect,
    getConnectorStatus: () => mocks.startup.status,
    // Never settles, so that quitting does not exit the test process.
    destroyConnector: () => new Promise(() => {})
}))
vi.mock('@/electron/updater/remote-update', () => ({
    initializeRemoteUpdates: mocks.startRemoteUpdates,
    stopRemoteUpdates: mocks.stopRemoteUpdates
}))
vi.mock('@/electron/updater', () => ({ initializeUpdater: vi.fn() }))
vi.mock('@/electron/updater/mac-recovery', () => ({
    handleUnfinishedUpdate: () => 'continue',
    confirmUpdateWhenHealthy: mocks.confirm,
    reportUpdateOutcome: vi.fn()
}))
vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => ({
        readWorkersSnapshot: mocks.readWorkers,
        setUpdateRequestHandler: vi.fn()
    })
}))
vi.mock('@/electron/nvpair-command', () => ({ ensureNvpairOnPath: vi.fn() }))
vi.mock('@/electron/app-data-wipe-orchestrator', () => ({
    isAppDataWipeScheduled: () => false
}))
vi.mock('@/electron/inference-demo', () => ({ stopInferenceDemo: vi.fn() }))
vi.mock('@/electron/event-loop-monitor', () => ({ startEventLoopMonitor: vi.fn() }))

const platform = Object.getOwnPropertyDescriptor(process, 'platform')
const arch = Object.getOwnPropertyDescriptor(process, 'arch')
const execPath = Object.getOwnPropertyDescriptor(process, 'execPath')
const id = '0123456789abcdef'
const fixed = ['scanner', 'proxy', 'node-info', 'settings']
const marker = () => path.join(mocks.startup.data, 'app-update', 'confirmed.json')
const workers: WorkerStatus[] = fixed.map(name => ({
    name,
    state: 'running',
    healthy: true,
    attempts: 0,
    restartOnHang: name !== 'proxy',
    since: 'now'
}))

beforeEach(async () => {
    vi.clearAllMocks()
    const actual = await vi.importActual<typeof import('@/electron/updater/mac-recovery')>(
        '@/electron/updater/mac-recovery'
    )
    mocks.confirm.mockImplementation(actual.confirmUpdateWhenHealthy)
    vi.useFakeTimers()
    Object.defineProperty(process, 'platform', { value: 'darwin' })
    Object.defineProperty(process, 'arch', { value: 'arm64' })
    Object.defineProperty(process, 'execPath', {
        value: '/Applications/PAIR.app/Contents/MacOS/PAIR'
    })
    mocks.startup.data = fs.mkdtempSync(path.join(os.tmpdir(), 'pair-startup-'))
    mocks.startup.status = 'connecting'
    mocks.readWorkers.mockResolvedValue(workers)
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
    vi.useRealTimers()
    if (platform) Object.defineProperty(process, 'platform', platform)
    if (arch) Object.defineProperty(process, 'arch', arch)
    if (execPath) Object.defineProperty(process, 'execPath', execPath)
    fs.rmSync(mocks.startup.data, { recursive: true, force: true })
})

afterAll(() => vi.restoreAllMocks())

it.skipIf(platform?.value === 'win32')(
    'starts confirmation once after a 15s timeout and confirms a broker ready at 16s',
    async () => {
        const connector = Promise.withResolvers<void>()
        mocks.connect.mockReturnValueOnce(connector.promise)
        const startup = mocks.startup.ready()
        await vi.advanceTimersByTimeAsync(15_000)
        expect(mocks.confirm).not.toHaveBeenCalled()
        mocks.startup.status = 'reconnecting'
        connector.reject(new Error('connector startup timed out'))
        await startup
        expect(mocks.confirm).toHaveBeenCalledOnce()
        expect(mocks.readWorkers).not.toHaveBeenCalled()
        expect(fs.existsSync(marker())).toBe(false)
        await vi.advanceTimersByTimeAsync(1_000)
        mocks.startup.status = 'connected'
        await vi.advanceTimersByTimeAsync(1_000)
        expect(mocks.confirm).toHaveBeenCalledOnce()
        expect(mocks.readWorkers).toHaveBeenCalledOnce()
        expect(JSON.parse(fs.readFileSync(marker(), 'utf8'))).toEqual({ id, version: '1.4.1' })
    }
)

it.skipIf(platform?.value === 'win32')(
    'never confirms a broker that stays disconnected after startup fails',
    async () => {
        mocks.startup.status = 'disconnected'
        mocks.connect.mockRejectedValueOnce(new Error('connector startup failed'))
        await mocks.startup.ready()
        await vi.advanceTimersByTimeAsync(120_000)
        expect(mocks.confirm).toHaveBeenCalledOnce()
        expect(mocks.readWorkers).not.toHaveBeenCalled()
        expect(fs.existsSync(marker())).toBe(false)
    }
)

it.skipIf(platform?.value === 'win32')(
    'discards a healthy snapshot if the connector drops while reading',
    async () => {
        mocks.startup.status = 'connected'
        mocks.connect.mockResolvedValueOnce(undefined)
        const snapshot = Promise.withResolvers<WorkerStatus[]>()
        mocks.readWorkers.mockReturnValueOnce(snapshot.promise)
        await mocks.startup.ready()
        expect(mocks.confirm).toHaveBeenCalledOnce()
        expect(mocks.readWorkers).toHaveBeenCalledOnce()
        mocks.startup.status = 'reconnecting'
        snapshot.resolve(workers)
        await vi.advanceTimersByTimeAsync(0)
        expect(fs.existsSync(marker())).toBe(false)
        mocks.startup.status = 'connected'
        await vi.advanceTimersByTimeAsync(2_000)
        expect(fs.existsSync(marker())).toBe(true)
    }
)

it('takes remote update requests before the broker starts, and stops on quit', async () => {
    mocks.startup.status = 'connected'
    mocks.connect.mockResolvedValueOnce(undefined)
    await mocks.startup.ready()
    expect(mocks.startRemoteUpdates).toHaveBeenCalledBefore(mocks.connect)
    expect(mocks.stopRemoteUpdates).not.toHaveBeenCalled()
    mocks.listeners.get('before-quit')?.({ preventDefault: vi.fn() })
    expect(mocks.stopRemoteUpdates).toHaveBeenCalledOnce()
})
