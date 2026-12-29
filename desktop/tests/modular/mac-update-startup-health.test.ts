// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterAll, expect, it, vi } from 'vitest'
import '@/electron/main'
import type { WorkerStatus } from '@/shared/types/workers'

const mocks = vi.hoisted(() => {
    const startup = { ready: async () => {} }
    const app = {
        isPackaged: true,
        getPath: () => '/unused-test-data',
        getVersion: () => '1.4.1',
        requestSingleInstanceLock: () => true,
        on: vi.fn(),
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
        connect: vi.fn(),
        confirm: vi.fn(async (read: () => Promise<WorkerStatus[]>) => {
            await read()
        })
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
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))
vi.mock('@/electron/window-shortcuts', () => ({}))
vi.mock('@/electron/tray', () => ({ initTray: vi.fn() }))
vi.mock('@/shared/utils/log', () => ({ createStructuredLogger: () => ({ error: vi.fn() }) }))
vi.mock('@/electron/config/ui-config', () => ({ loadUiConfig: vi.fn() }))
vi.mock('@/shared/utils/platform', () => ({ currentPlatform: () => 'darwin' }))
vi.mock('@/electron/path', () => ({ migrateAppData: vi.fn() }))
vi.mock('@/electron/services/mac-privilege-service', () => ({ macPrivilege: {} }))
vi.mock('@/electron/services/mac-helper-setup', () => ({ runMacHelperSetup: vi.fn() }))
vi.mock('@/electron/ipc', () => ({ registerAllIpc: vi.fn() }))
vi.mock('@/electron/connector', () => ({ initializeConnector: mocks.connect }))
vi.mock('@/electron/updater', () => ({ initializeUpdater: vi.fn() }))
vi.mock('@/electron/updater/mac-recovery', () => ({
    handleUnfinishedUpdate: () => 'continue',
    confirmUpdateWhenHealthy: mocks.confirm,
    reportUpdateOutcome: vi.fn()
}))
vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => ({ readWorkersSnapshot: mocks.readWorkers })
}))
vi.mock('@/electron/nvpair-command', () => ({ ensureNvpairOnPath: vi.fn() }))
vi.mock('@/electron/app-data-wipe-orchestrator', () => ({}))
vi.mock('@/electron/inference-demo', () => ({}))
vi.mock('@/electron/event-loop-monitor', () => ({ startEventLoopMonitor: vi.fn() }))

afterAll(() => vi.restoreAllMocks())

it('never starts confirmation if initializeConnector rejects', async () => {
    mocks.connect.mockRejectedValueOnce(new Error('connector startup failed'))
    await mocks.startup.ready()
    expect(mocks.connect).toHaveBeenCalledOnce()
    expect(mocks.confirm).not.toHaveBeenCalled()
    expect(mocks.readWorkers).not.toHaveBeenCalled()
})

it('does not read workers for confirmation until initializeConnector succeeds', async () => {
    let connected = () => {}
    mocks.connect.mockImplementationOnce(
        () =>
            new Promise<void>(resolve => {
                connected = resolve
            })
    )
    const startup = mocks.startup.ready()
    expect(mocks.connect).toHaveBeenCalledOnce()
    expect(mocks.confirm).not.toHaveBeenCalled()
    connected()
    await startup
    expect(mocks.confirm).toHaveBeenCalledOnce()
    expect(mocks.readWorkers).toHaveBeenCalledOnce()
})
