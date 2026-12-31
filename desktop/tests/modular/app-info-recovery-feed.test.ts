// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { EventEmitter } from 'events'
import { expect, it, vi } from 'vitest'
import pkg from '@/../package.json'
import { checkForUpdates, initializeUpdater } from '@/electron/updater'
import { currentAppInfo, reportMacUpdateEnd } from '@/electron/updater/app-info'
import type { MacUpdateRecord } from '@/electron/updater/mac-update-files'
import { DEFAULT_UPDATE_BASE_URL } from '@/shared/utils/update-feed'

const mocks = vi.hoisted(() => ({
    makeEmitter: (): EventEmitter => new EventEmitter(),
    check: vi.fn<() => Promise<void>>(),
    readHistory: vi.fn<() => MacUpdateRecord | null>(),
    readPending: vi.fn<() => string | null>()
}))
const events = mocks.makeEmitter()
vi.mock('electron', () => ({
    app: { isPackaged: true, getPath: () => '/unused' },
    BrowserWindow: { getAllWindows: () => [] }
}))
vi.mock('electron-log', () => ({ default: { info: vi.fn(), warn: vi.fn(), error: vi.fn() } }))
vi.mock('electron-updater', () => ({
    default: {
        autoUpdater: {
            on: (event: string, listener: (...args: object[]) => void) =>
                events.on(event, listener),
            checkForUpdates: mocks.check,
            setFeedURL: vi.fn()
        }
    }
}))
vi.mock('@/electron/connector', () => ({ destroyConnector: vi.fn() }))
vi.mock('@/electron/window', () => ({ showOverviewMessage: vi.fn() }))
vi.mock('@/electron/updater/update-notification', () => ({ notifyUpdateAvailable: vi.fn() }))
vi.mock('@/electron/updater/mac-install', () => ({ installMacUpdate: vi.fn() }))
vi.mock('@/electron/updater/mac-stage', () => ({
    macStageHost: vi.fn(),
    checkMacLocation: vi.fn()
}))
vi.mock('@/electron/updater/mac-download', () => ({
    MacUpdateError: class extends Error {},
    cleanOldMacDmgs: vi.fn(),
    downloadMacRelease: vi.fn(),
    getMacUpdatesDir: vi.fn(),
    macReleaseFrom: (info: { version: string }) => info,
    verifiedCachedDmg: vi.fn()
}))
vi.mock('@/electron/updater/pending-update-store', () => ({
    readPendingUpdateVersion: mocks.readPending,
    writePendingUpdateVersion: vi.fn(),
    clearPendingUpdate: vi.fn()
}))
vi.mock('@/electron/updater/mac-update-files', async importOriginal => ({
    ...(await importOriginal<typeof import('@/electron/updater/mac-update-files')>()),
    readUpdateRecord: mocks.readHistory
}))

// Dedicated file: this app-info instance has never consumed a feed result.
it('uses the recovered target until the first successful feed result, not after it', async () => {
    const version = pkg.version
    const target = '90071992547409931.0.0'
    const later = '90071992547409932.0.0'
    const record: MacUpdateRecord = {
        schema: 1,
        id: '0000000000000001',
        step: 'undone',
        reason: 'interrupted',
        fromVersion: version,
        toVersion: target,
        installedApp: '/Applications/PAIR.app',
        stagedApp: '/Applications/.PAIR-update-0000000000000001.app',
        requiredWorkers: []
    }
    vi.useFakeTimers()
    vi.stubGlobal('__PAIR_UPDATE_BASE_URL__', DEFAULT_UPDATE_BASE_URL)
    vi.stubGlobal(
        'process',
        Object.create(process, {
            platform: { value: 'darwin' },
            arch: { value: 'arm64' }
        })
    )
    try {
        const cached = '1.4.0'
        mocks.readPending.mockReturnValue(cached)
        mocks.readHistory.mockReturnValue(record)
        initializeUpdater()
        expect(currentAppInfo()).toEqual({ version, latestVersion: target, updateStep: 'failed' })

        // A cached/downloaded report is not proof that a feed check succeeded.
        events.emit('update-downloaded', { version: cached })
        mocks.check.mockRejectedValueOnce(new Error('initial check failed'))
        await checkForUpdates()
        expect(currentAppInfo()).toEqual({ version, latestVersion: target, updateStep: 'failed' })

        // The target was withdrawn. Recovery remains failed but no longer supplies a version.
        events.emit('update-not-available', { version })
        expect(currentAppInfo()).toEqual({ version, latestVersion: version, updateStep: 'failed' })
        // A different failed record settling after the feed also cannot replace its result.
        reportMacUpdateEnd({ ...record, id: '0000000000000002' })
        expect(currentAppInfo()).toEqual({ version, latestVersion: version, updateStep: 'failed' })
        events.emit('update-available', { version: later })
        expect(currentAppInfo()).toEqual({ version, latestVersion: later, updateStep: 'failed' })
        mocks.check.mockRejectedValueOnce(new Error('later check failed'))
        await checkForUpdates()
        expect(currentAppInfo()).toEqual({ version, latestVersion: later, updateStep: 'failed' })
    } finally {
        vi.unstubAllGlobals()
        vi.useRealTimers()
    }
})
