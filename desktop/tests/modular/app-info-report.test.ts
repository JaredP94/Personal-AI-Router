// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { EventEmitter } from 'events'
import fs from 'fs'
import os from 'os'
import path from 'path'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { emitBridgePush } from '@/electron/service-bridge/broadcaster'
import { JsonRpcSubprocess, type JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import {
    checkForUpdates,
    downloadUpdate,
    initializeUpdater,
    quitAndInstallUpdate
} from '@/electron/updater'
import * as appInfo from '@/electron/updater/app-info'
import { reportUpdateOutcome } from '@/electron/updater/mac-recovery'
import type { MacUpdateRecord } from '@/electron/updater/mac-update-files'
import {
    MODULAR_RUNTIME_BINARIES,
    modularBinaryFileName
} from '@/shared/constants/modular-binaries'
import { currentPlatform } from '@/shared/utils/platform'
import { compareAppVersions } from '@/shared/utils/app-version-state'
import { DEFAULT_UPDATE_BASE_URL } from '@/shared/utils/update-feed'
import pkg from '@/../package.json'

const mocks = vi.hoisted(() => ({
    directory: '',
    packaged: true,
    createEmitter: (): EventEmitter => new EventEmitter(),
    check: vi.fn<() => Promise<void>>(),
    download: vi.fn<() => Promise<void>>(),
    install: vi.fn<() => Promise<void>>(),
    readRecord: vi.fn<(directory: string) => MacUpdateRecord | null>(),
    markerMatches: vi.fn(() => false),
    warn: vi.fn(),
    showOverviewMessage: vi.fn()
}))
const updaterEvents = mocks.createEmitter()

vi.mock('electron', () => ({
    app: {
        get isPackaged() {
            return mocks.packaged
        },
        getAppPath: () => mocks.directory,
        getPath: () => mocks.directory
    },
    BrowserWindow: { getAllWindows: () => [] }
}))
vi.mock('electron-log', () => ({ default: { info: vi.fn(), warn: vi.fn(), error: vi.fn() } }))
vi.mock('electron-updater', () => ({
    default: {
        autoUpdater: {
            on: (event: string, listener: (...args: object[]) => void) =>
                updaterEvents.on(event, listener),
            checkForUpdates: mocks.check,
            downloadUpdate: mocks.download,
            quitAndInstall: vi.fn(),
            setFeedURL: vi.fn()
        }
    }
}))
vi.mock('@/shared/utils/log', () => ({
    createStructuredLogger: () => ({
        info: vi.fn(),
        warn: mocks.warn,
        error: vi.fn(),
        verbose: vi.fn()
    })
}))
vi.mock('@/electron/connector', () => ({ destroyConnector: vi.fn().mockResolvedValue(undefined) }))
vi.mock('@/electron/config/ui-config', () => ({ isFirstRun: () => false }))
vi.mock('@/electron/window', () => ({ showOverviewMessage: mocks.showOverviewMessage }))
vi.mock('@/electron/updater/update-notification', () => ({ notifyUpdateAvailable: vi.fn() }))
vi.mock('@/electron/updater/mac-stage', () => ({
    macStageHost: vi.fn(),
    checkMacLocation: vi.fn()
}))
vi.mock('@/electron/updater/mac-install', () => ({
    installMacUpdate: mocks.install,
    workersReady: vi.fn()
}))
vi.mock('@/electron/updater/mac-download', () => ({
    MacUpdateError: class extends Error {},
    cleanOldMacDmgs: vi.fn(),
    downloadMacRelease: mocks.download,
    getMacUpdatesDir: vi.fn(),
    macReleaseFrom: (info: { version: string }) => info,
    verifiedCachedDmg: vi.fn()
}))
vi.mock('@/electron/updater/pending-update-store', () => ({
    readPendingUpdateVersion: () => null,
    writePendingUpdateVersion: vi.fn(),
    clearPendingUpdate: vi.fn()
}))
vi.mock('@/electron/updater/mac-update-files', async importOriginal => ({
    ...(await importOriginal<typeof import('@/electron/updater/mac-update-files')>()),
    readUpdateRecord: mocks.readRecord,
    markerMatches: mocks.markerMatches,
    writeUpdateMarker: vi.fn()
}))
vi.mock('@/electron/service-bridge/broadcaster', () => ({ emitBridgePush: vi.fn() }))
vi.mock('@/electron/service-bridge/node-info-poller', () => ({
    startNodeInfoPoller: vi.fn(),
    stopNodeInfoPoller: vi.fn()
}))

const VERSION = pkg.version
const NEXT = '90071992547409931.0.0'
const LATER = '90071992547409932.0.0'
const supervisor = getModularSupervisor()
const state = getModularBridgeState()
const brokers: JsonRpcSubprocess[] = []
const appCalls: Array<{ broker: JsonRpcSubprocess; params: JsonValue | undefined }> = []
const calls: string[] = []
let sendInfo: () => Promise<JsonValue>
let historyId = 0

function deferred() {
    let resolve: (value: JsonValue) => void = () => {}
    let reject: (error: Error) => void = () => {}
    const promise = new Promise<JsonValue>((pass, fail) => {
        resolve = pass
        reject = fail
    })
    return { promise, resolve, reject }
}

async function drain(): Promise<void> {
    for (let i = 0; i < 100; i++) await Promise.resolve()
}

function ready(): JsonRpcSubprocess {
    supervisor.start()
    const broker = brokers.at(-1)
    if (!broker) throw new Error('Missing broker fixture')
    broker.emit('notification', { source: 'broker', method: 'app:ready' })
    return broker
}

function setPlatform(platform: NodeJS.Platform): void {
    vi.stubGlobal(
        'process',
        Object.create(process, {
            platform: { value: platform },
            arch: { value: 'arm64' },
            resourcesPath: { get: () => mocks.directory }
        })
    )
}

function emit(event: string, info: object = {}): void {
    updaterEvents.emit(event, info)
}

function available(version = NEXT): void {
    emit('update-available', { version })
}

function usableRecord(step: string, toVersion = NEXT): MacUpdateRecord {
    const id = (++historyId).toString(16).padStart(16, '0')
    return {
        schema: 1,
        id,
        step,
        reason: 'interrupted',
        fromVersion: '0.0.0',
        toVersion,
        installedApp: '/Applications/PAIR.app',
        stagedApp: `/Applications/.PAIR-update-${id}.app`,
        requiredWorkers: []
    }
}

beforeEach(async () => {
    vi.useFakeTimers()
    vi.stubGlobal('__PAIR_UPDATE_BASE_URL__', DEFAULT_UPDATE_BASE_URL)
    setPlatform('linux')
    mocks.directory = fs.mkdtempSync(path.join(os.tmpdir(), 'pair-app-info-'))
    mocks.packaged = true
    mocks.check.mockReset().mockResolvedValue(undefined)
    mocks.download.mockReset().mockResolvedValue(undefined)
    mocks.install.mockReset().mockResolvedValue(undefined)
    mocks.readRecord.mockReset().mockReturnValue(null)
    mocks.markerMatches.mockReset().mockReturnValue(false)
    sendInfo = () => Promise.resolve({ ok: true })
    brokers.length = appCalls.length = calls.length = 0
    vi.spyOn(JsonRpcSubprocess.prototype, 'start').mockImplementation(function (
        this: JsonRpcSubprocess
    ) {
        brokers.push(this)
    })
    vi.spyOn(JsonRpcSubprocess.prototype, 'stop').mockResolvedValue(undefined)
    vi.spyOn(JsonRpcSubprocess.prototype, 'call').mockImplementation(function (
        this: JsonRpcSubprocess,
        rpc: string,
        params?: JsonValue
    ) {
        calls.push(rpc)
        if (rpc === 'app:set-info') {
            appCalls.push({ broker: this, params })
            return sendInfo()
        }
        return Promise.resolve(undefined)
    })
    const binDir = path.join(mocks.directory, 'cli-bin')
    fs.mkdirSync(binDir)
    for (const binary of MODULAR_RUNTIME_BINARIES) {
        fs.writeFileSync(
            path.join(binDir, modularBinaryFileName(binary.baseName, currentPlatform())),
            ''
        )
    }
    updaterEvents.removeAllListeners()
    initializeUpdater()
    await downloadUpdate()
    emit('update-downloaded', { version: VERSION })
    emit('update-not-available', { version: VERSION })
    vi.clearAllMocks()
})

afterEach(async () => {
    await supervisor.stop()
    vi.restoreAllMocks()
    vi.useRealTimers()
    vi.unstubAllGlobals()
    fs.rmSync(mocks.directory, { recursive: true, force: true })
})

it('reports idle, checking, available, not-available, downloading, downloaded and installing', async () => {
    appInfo.reportUpdaterStatus({
        phase: 'idle',
        currentVersion: VERSION,
        latestVersion: null,
        error: null,
        downloadPercent: null
    })
    expect(appInfo.currentAppInfo()).toEqual({ version: VERSION })
    emit('checking-for-update')
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
    available()
    expect(appInfo.currentAppInfo()).toEqual({ version: VERSION, latestVersion: NEXT })
    const download = downloadUpdate()
    expect(appInfo.currentAppInfo().updateStep).toBe('downloading')
    await download
    emit('update-downloaded', { version: NEXT })
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
    const install = quitAndInstallUpdate()
    expect(appInfo.currentAppInfo().updateStep).toBe('installing')
    await install
    emit('update-not-available', { version: VERSION })
    expect(appInfo.currentAppInfo()).toEqual({ version: VERSION, latestVersion: VERSION })
})

it('keeps latest after a failed check and leaves invalid latest versions out', async () => {
    available()
    mocks.check.mockRejectedValueOnce(new Error('check failed'))
    await checkForUpdates()
    expect(appInfo.currentAppInfo()).toEqual({ version: VERSION, latestVersion: NEXT })
    available('2.0.0-preview')
    expect(appInfo.currentAppInfo()).toEqual({ version: VERSION })
})

it('keeps a failed download across checks, clears on retry, and resends failure to a restarted broker', async () => {
    ready()
    await drain()
    available()
    mocks.download.mockRejectedValueOnce(new Error('download failure'))
    await downloadUpdate()
    expect(appInfo.currentAppInfo().updateStep).toBe('failed')
    emit('checking-for-update')
    expect(appInfo.currentAppInfo().updateStep).toBe('failed')
    mocks.check.mockRejectedValueOnce(new Error('check failure'))
    await checkForUpdates()
    expect(appInfo.currentAppInfo()).toEqual({
        version: VERSION,
        latestVersion: NEXT,
        updateStep: 'failed'
    })
    available(LATER)
    expect(appInfo.currentAppInfo()).toEqual({
        version: VERSION,
        latestVersion: LATER,
        updateStep: 'failed'
    })
    await drain()
    await supervisor.stop()
    const broker = ready()
    await drain()
    expect(appCalls.at(-1)).toEqual({ broker, params: appInfo.currentAppInfo() })
    const retry = downloadUpdate()
    expect(appInfo.currentAppInfo().updateStep).toBe('downloading')
    await retry
    emit('update-downloaded', { version: LATER })
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
})

it('reports macOS download and install failures despite returning to available and downloaded', async () => {
    setPlatform('darwin')
    available(LATER)
    mocks.download.mockRejectedValueOnce(new Error('download failure'))
    await downloadUpdate()
    expect(appInfo.currentAppInfo().updateStep).toBe('failed')
    await downloadUpdate()
    mocks.install.mockRejectedValueOnce(new Error('install failure'))
    await quitAndInstallUpdate()
    expect(appInfo.currentAppInfo().updateStep).toBe('failed')
    mocks.install.mockRejectedValueOnce(new Error('install failure'))
    const retry = quitAndInstallUpdate()
    expect(appInfo.currentAppInfo().updateStep).toBe('installing')
    await retry
})

it.each(['undone', 'aborted', 'needs-attention'])(
    'reports terminal %s before the first send',
    async step => {
        setPlatform('darwin')
        mocks.readRecord.mockReturnValue(usableRecord(step))
        initializeUpdater()
        ready()
        expect(appCalls[0]?.params).toEqual({
            version: VERSION,
            latestVersion: NEXT,
            updateStep: 'failed'
        })
        await drain()
    }
)

it.each([
    'already running',
    'older target',
    'unreadable',
    'unfinished',
    'confirmed',
    'unpackaged',
    'not macOS'
])('does not report failure for %s history', scenario => {
    if (scenario !== 'not macOS') setPlatform('darwin')
    if (scenario === 'unpackaged') mocks.packaged = false
    const step =
        scenario === 'unfinished' ? 'prepared' : scenario === 'confirmed' ? 'confirmed' : 'undone'
    const target =
        scenario === 'already running' ? VERSION : scenario === 'older target' ? '0.0.0' : NEXT
    mocks.readRecord.mockReturnValue(usableRecord(step, target))
    if (scenario === 'unreadable')
        mocks.readRecord.mockImplementation(() => {
            throw new Error('unreadable')
        })
    initializeUpdater()
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
    if (scenario === 'unpackaged' || scenario === 'not macOS')
        expect(mocks.readRecord).not.toHaveBeenCalled()
})

it('publishes a later terminal outcome even when its notice is acknowledged', async () => {
    setPlatform('darwin')
    const record = usableRecord('prepared')
    mocks.readRecord.mockReturnValue(record)
    ready()
    reportUpdateOutcome()
    await drain()
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
    mocks.readRecord.mockReturnValue({ ...record, step: 'undone' })
    mocks.markerMatches.mockReturnValue(true)
    await vi.advanceTimersByTimeAsync(1000)
    expect(mocks.showOverviewMessage).not.toHaveBeenCalled()
    expect(appCalls.at(-1)?.params).toEqual({
        version: VERSION,
        latestVersion: NEXT,
        updateStep: 'failed'
    })
})

it('sends before discovery startup, and sends exactly once for 100 progress events', async () => {
    const broker = ready()
    await drain()
    expect(calls[0]).toBe('app:set-info')
    available()
    await drain()
    appCalls.length = 0
    for (let percent = 0; percent < 100; percent++) emit('download-progress', { percent })
    await drain()
    expect(appCalls).toEqual([
        { broker, params: { version: VERSION, latestVersion: NEXT, updateStep: 'downloading' } }
    ])
})

it('coalesces in-flight changes and sends the newest record after the reply', async () => {
    const pending = deferred()
    sendInfo = vi.fn().mockReturnValueOnce(pending.promise).mockResolvedValue({ ok: true })
    const broker = ready()
    available()
    available(LATER)
    await drain()
    expect(appCalls).toEqual([{ broker, params: { version: VERSION, latestVersion: VERSION } }])
    expect(calls).toContain('discovery:subscribe')
    pending.resolve({ ok: true })
    await drain()
    expect(appCalls).toHaveLength(2)
    expect(appCalls.at(-1)?.params).toEqual({ version: VERSION, latestVersion: LATER })
})

it('does not resend equal values when an in-flight change is superseded', async () => {
    const pending = deferred()
    sendInfo = vi.fn().mockReturnValueOnce(pending.promise).mockResolvedValue({ ok: true })
    ready()
    available()
    emit('update-not-available', { version: VERSION })
    pending.resolve({ ok: true })
    await drain()
    expect(appCalls).toHaveLength(1)
})

it('resends the last accepted value if a different in-flight write has an uncertain outcome', async () => {
    const pending = deferred()
    sendInfo = vi
        .fn()
        .mockResolvedValueOnce({ ok: true })
        .mockReturnValueOnce(pending.promise)
        .mockResolvedValue({ ok: true })
    const broker = ready()
    await drain()
    available()
    emit('update-not-available', { version: VERSION })
    pending.reject(new Error('write timed out'))
    await drain()
    expect(appCalls).toEqual([
        { broker, params: { version: VERSION, latestVersion: VERSION } },
        { broker, params: { version: VERSION, latestVersion: NEXT } },
        { broker, params: { version: VERSION, latestVersion: VERSION } }
    ])
})

it('resends an unchanged record after restart and keeps just one listener through three restarts', async () => {
    const active = new Set<(info: ReturnType<typeof appInfo.currentAppInfo>) => void>()
    const subscribe = appInfo.onAppInfoChanged
    vi.spyOn(appInfo, 'onAppInfoChanged').mockImplementation(listener => {
        active.add(listener)
        const remove = subscribe(listener)
        return () => {
            remove()
            active.delete(listener)
        }
    })
    const first = ready()
    await drain()
    expect(active.size).toBe(1)
    const params = appCalls[0]?.params
    expect(appCalls).toEqual([{ broker: first, params }])
    for (let restart = 0; restart < 3; restart++) {
        await supervisor.stop()
        expect(active.size).toBe(0)
        const broker = ready()
        await drain()
        expect(active.size).toBe(1)
        expect(appCalls).toHaveLength(restart + 2)
        expect(appCalls.at(-1)).toEqual({ broker, params })
    }
})

it('isolates completions from a broker that exits mid-send', async () => {
    const old = deferred()
    const current = deferred()
    sendInfo = vi
        .fn()
        .mockReturnValueOnce(old.promise)
        .mockReturnValueOnce(current.promise)
        .mockResolvedValue({ ok: true })
    const first = ready()
    await drain()
    first.emit('exit', { source: 'broker', code: 1 })
    const broker = ready()
    available()
    old.resolve({ ok: true })
    await drain()
    expect(appCalls.map(call => call.broker)).toEqual([first, broker])
    current.resolve({ ok: true })
    await drain()
    expect(appCalls).toHaveLength(3)
    expect(appCalls.at(-1)).toEqual({ broker, params: { version: VERSION, latestVersion: NEXT } })
})

it.each(['refused', 'rejected'])(
    'logs a %s send without its contents and waits for a change',
    async scenario => {
        available(NEXT)
        sendInfo =
            scenario === 'refused'
                ? () => Promise.resolve({ ok: false, detail: NEXT })
                : () => Promise.reject(new Error(NEXT))
        ready()
        await drain()
        expect(supervisor.ready).toBe(true)
        expect(calls).toContain('discovery:subscribe')
        expect(appCalls).toHaveLength(1)
        expect(mocks.warn).toHaveBeenCalledWith(
            expect.objectContaining({ message: expect.stringContaining('app info') })
        )
        expect(JSON.stringify(mocks.warn.mock.calls)).not.toContain(NEXT)
        sendInfo = () => Promise.resolve({ ok: true })
        available(LATER)
        await drain()
        expect(appCalls).toHaveLength(2)
        expect(appCalls.at(-1)?.params).toEqual({ version: VERSION, latestVersion: LATER })
    }
)

it('compares decimal version components without precision loss', () => {
    expect(compareAppVersions(NEXT, LATER)).toBeLessThan(0)
    expect(compareAppVersions('1.10.0', '1.2.5')).toBeGreaterThan(0)
    expect(compareAppVersions(NEXT, NEXT)).toBe(0)
})

it('does not send an invalid running version and logs the problem only once', async () => {
    vi.spyOn(appInfo, 'currentAppInfo').mockReturnValue({ version: '1.3.1-dev' })
    ready()
    await drain()
    await supervisor.stop()
    ready()
    await drain()
    expect(appCalls).toEqual([])
    const warnings = mocks.warn.mock.calls.filter(([entry]) =>
        entry.message.includes('invalid running version')
    )
    expect(warnings).toHaveLength(1)
    expect(JSON.stringify(warnings)).not.toContain('1.3.1-dev')
})

it('pushes the local row on a new app record without discovery traffic', async () => {
    state.setSelfId('local-app-info')
    state.handleNotification({
        source: 'broker',
        method: 'discovery:nodes-changed',
        params: {
            nodes: [
                {
                    hostUuid: 'local-app-info',
                    identityVerification: 'local',
                    ipAddress: '192.0.2.2',
                    port: 14318
                }
            ]
        }
    })
    ready()
    await drain()
    vi.mocked(emitBridgePush).mockClear()
    available()
    expect(emitBridgePush).toHaveBeenCalledWith(
        'nodes:upsert',
        expect.objectContaining({
            id: 'local-app-info',
            app: { version: VERSION, latestVersion: NEXT }
        })
    )
})
