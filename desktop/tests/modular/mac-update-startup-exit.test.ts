// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterAll, expect, it, vi } from 'vitest'
import '@/electron/main'

const mocks = vi.hoisted(() => {
    const events: string[] = []
    return {
        events,
        handle: (data: string, version: string) => {
            events.push('recover', data, version)
            return 'exit'
        },
        app: {
            isPackaged: true,
            getVersion: () => '1.4.1',
            getPath: () => '/unused-test-data',
            requestSingleInstanceLock: vi.fn(() => {
                mocks.events.push('lock')
                return true
            }),
            exit: vi.fn(() => {
                mocks.events.push('exit')
            }),
            quit: () => events.push('quit'),
            on: (event: string) => events.push(`on:${event}`),
            whenReady: () => {
                events.push('ready')
                const on = process.on.bind(process)
                vi.spyOn(process, 'on').mockImplementation((event, listener) => {
                    if (event === 'SIGINT' || event === 'SIGTERM' || event === 'exit')
                        return process
                    return on(event, listener)
                })
                return new Promise<void>(() => {})
            },
            commandLine: { appendSwitch: vi.fn() }
        },
        loop: () => events.push('monitor'),
        migrate: () => events.push('migrate'),
        load: () => events.push('load'),
        init: () => events.push('init'),
        confirm: () => events.push('confirm'),
        report: () => events.push('report')
    }
})

vi.mock('electron', () => ({ app: mocks.app }))
vi.mock('@electron-toolkit/utils', () => ({ is: { dev: false }, electronApp: {} }))
vi.mock('@/electron/csp', () => ({}))
vi.mock('@/electron/application-icon-menu', () => ({}))
vi.mock('@/electron/window', () => ({}))
vi.mock('@/electron/window-shortcuts', () => ({}))
vi.mock('@/electron/tray', () => ({}))
vi.mock('@/shared/utils/log', () => ({ createStructuredLogger: () => ({}) }))
vi.mock('@/electron/config/ui-config', () => ({ loadUiConfig: mocks.load }))
vi.mock('@/shared/utils/platform', () => ({ currentPlatform: () => 'darwin' }))
vi.mock('@/electron/path', () => ({ migrateAppData: mocks.migrate }))
vi.mock('@/electron/services/mac-privilege-service', () => ({}))
vi.mock('@/electron/services/mac-helper-setup', () => ({}))
vi.mock('@/electron/ipc', () => ({}))
vi.mock('@/electron/connector', () => ({ initializeConnector: mocks.init }))
vi.mock('@/electron/updater', () => ({}))
vi.mock('@/electron/updater/mac-recovery', () => ({
    handleUnfinishedUpdate: mocks.handle,
    confirmUpdateWhenHealthy: mocks.confirm,
    reportUpdateOutcome: mocks.report
}))
vi.mock('@/electron/service-bridge/modular-supervisor', () => ({}))
vi.mock('@/electron/nvpair-command', () => ({}))
vi.mock('@/electron/app-data-wipe-orchestrator', () => ({}))
vi.mock('@/electron/inference-demo', () => ({}))
vi.mock('@/electron/event-loop-monitor', () => ({ startEventLoopMonitor: mocks.loop }))

afterAll(() => vi.restoreAllMocks())

it('does not continue startup after a recovery exit, even when app.exit returns', () => {
    expect(mocks.events).toEqual(['lock', 'recover', '/unused-test-data', '1.4.1', 'exit'])
})
