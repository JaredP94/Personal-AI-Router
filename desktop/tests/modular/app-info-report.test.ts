// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import RemoteUpdatesSetting from '@/ui/components/ServiceSettings/RemoteUpdatesSetting'
import { EventEmitter } from 'events'
import fs from 'fs'
import os from 'os'
import path from 'path'
import { PassThrough } from 'node:stream'
import { afterAll, afterEach, beforeAll, beforeEach, expect, it, vi } from 'vitest'
import { emitBridgePush } from '@/electron/service-bridge/broadcaster'
import { JsonRpcSubprocess, type JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import {
    checkForUpdates,
    currentRelease,
    downloadLost,
    downloadRemoteRelease,
    downloadUpdate,
    freshLatestVersion,
    getUpdateStatus,
    holdRemoteRequest,
    initializeUpdater,
    installRemoteRelease,
    quitAndInstallUpdate,
    updaterBusy
} from '@/electron/updater'
import * as appInfo from '@/electron/updater/app-info'
import { MacInstallDeclined, type RemoteInstall } from '@/electron/updater/mac-install'
import { handleUnfinishedUpdate, reportUpdateOutcome } from '@/electron/updater/mac-recovery'
import { initializeRemoteUpdates } from '@/electron/updater/remote-update'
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
    install: vi.fn<(release: object, remote?: RemoteInstall) => Promise<void>>(),
    destroyConnector: vi.fn<() => Promise<void>>(),
    quitAndInstall: vi.fn<() => void>(),
    startPoller: vi.fn<() => void>(),
    readRecord: vi.fn<(directory: string) => MacUpdateRecord | null>(),
    markerMatches: vi.fn(() => false),
    warn: vi.fn(),
    updaterWarn: vi.fn(),
    showOverviewMessage: vi.fn(),
    spawnHelper: vi.fn(),
    spawnBroker: vi.fn(),
    verified: vi.fn<() => Promise<string | null>>()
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
vi.mock('child_process', async importOriginal => {
    const actual = await importOriginal<typeof import('child_process')>()
    const mocked = { ...actual, spawn: mocks.spawnBroker }
    return { ...mocked, default: mocked }
})
vi.mock('electron-log', () => ({
    default: { info: vi.fn(), warn: mocks.updaterWarn, error: vi.fn() }
}))
vi.mock('electron-updater', () => ({
    default: {
        autoUpdater: {
            on: (event: string, listener: (...args: object[]) => void) =>
                updaterEvents.on(event, listener),
            checkForUpdates: mocks.check,
            downloadUpdate: mocks.download,
            quitAndInstall: mocks.quitAndInstall,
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
vi.mock('@/electron/connector', () => ({ destroyConnector: mocks.destroyConnector }))
vi.mock('@/electron/config/ui-config', () => ({ isFirstRun: () => false }))
vi.mock('@/electron/window', () => ({ showOverviewMessage: mocks.showOverviewMessage }))
vi.mock('@/electron/updater/update-notification', () => ({ notifyUpdateAvailable: vi.fn() }))
vi.mock('@/electron/updater/mac-stage', () => ({
    macStageHost: vi.fn(),
    checkMacLocation: vi.fn()
}))
vi.mock('@/electron/updater/mac-install', () => ({
    installMacUpdate: mocks.install,
    MacInstallDeclined: class extends Error {},
    workersReady: vi.fn()
}))
vi.mock('@/electron/updater/mac-download', () => ({
    MacUpdateError: class extends Error {},
    cleanOldMacDmgs: vi.fn(),
    downloadMacRelease: mocks.download,
    getMacUpdatesDir: vi.fn(),
    macReleaseFrom: (info: { version: string }) => info,
    verifiedCachedDmg: mocks.verified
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
    spawnUpdateHelper: mocks.spawnHelper,
    writeUpdateMarker: vi.fn()
}))
vi.mock('@/electron/service-bridge/broadcaster', () => ({ emitBridgePush: vi.fn() }))
vi.mock('@/electron/service-bridge/node-info-poller', () => ({
    startNodeInfoPoller: mocks.startPoller,
    stopNodeInfoPoller: vi.fn()
}))

const VERSION = pkg.version
const NEXT = '90071992547409931.0.0'
const LATER = '90071992547409932.0.0'
const supervisor = getModularSupervisor()
const state = getModularBridgeState()
const subprocess = JsonRpcSubprocess.prototype
const { start: startSubprocess, stop: stopSubprocess, call: callSubprocess } = subprocess
const brokers: JsonRpcSubprocess[] = []
const appCalls: Array<{ broker: JsonRpcSubprocess; params: JsonValue | undefined }> = []
const calls: string[] = []
let sendInfo: () => Promise<JsonValue>
let prepareShutdown: () => Promise<JsonValue>
let historyId = 0
let nextEpoch = 0

function deferred<T = JsonValue>() {
    let resolve: (value: T) => void = () => {}
    let reject: (error: Error) => void = () => {}
    const promise = new Promise<T>((pass, fail) => {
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
    announceReady(broker)
    return broker
}

function announceReady(broker: JsonRpcSubprocess): void {
    broker.emit('notification', {
        source: 'broker',
        method: 'app:ready',
        epoch: `test-broker-${++nextEpoch}`,
        seq: 1n
    })
}

const peerApp = { version: '1.4.0' }
const peerNode = {
    hostUuid: 'version-peer',
    identityVerification: 'verified',
    name: 'version-peer',
    ipAddress: '192.0.2.1',
    port: 14318,
    trusted: true,
    app: peerApp
}
const otherPeerNode = { ...peerNode, hostUuid: 'second-version-peer' }
const localNode = {
    hostUuid: 'local-app-info',
    identityVerification: 'local',
    ipAddress: '192.0.2.2',
    port: 14318,
    app: peerApp
}

function emitVersionSnapshot(broker: JsonRpcSubprocess): void {
    broker.emit('notification', {
        source: 'broker',
        method: 'discovery:nodes-changed',
        params: { nodes: [peerNode, otherPeerNode, localNode] }
    })
}

function emitProxyUpdate(broker: JsonRpcSubprocess): void {
    broker.emit('notification', {
        source: 'broker',
        method: 'proxy:node/updated',
        params: { id: peerNode.hostUuid, host: peerNode.name, ip: peerNode.ipAddress, port: 11434 }
    })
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

// The updater has one periodic timer per process. Keep it alive across cases.
beforeAll(() => {
    vi.useFakeTimers()
})
afterAll(() => {
    vi.useRealTimers()
})

beforeEach(async () => {
    vi.stubGlobal('__PAIR_UPDATE_BASE_URL__', DEFAULT_UPDATE_BASE_URL)
    setPlatform('linux')
    mocks.destroyConnector.mockReset().mockResolvedValue(undefined)
    mocks.quitAndInstall.mockReset()
    mocks.startPoller.mockReset()
    mocks.directory = fs.mkdtempSync(path.join(os.tmpdir(), 'pair-app-info-'))
    mocks.packaged = true
    mocks.check.mockReset().mockResolvedValue(undefined)
    mocks.download.mockReset().mockResolvedValue(undefined)
    mocks.install.mockReset().mockResolvedValue(undefined)
    mocks.readRecord.mockReset().mockReturnValue(null)
    mocks.markerMatches.mockReset().mockReturnValue(false)
    mocks.verified.mockReset().mockResolvedValue(null)
    sendInfo = () => Promise.resolve({ ok: true })
    prepareShutdown = () => Promise.resolve(null)
    state.handleNotification({ source: 'broker', method: 'discovery:nodes-changed', params: [] })
    state.handleNotification({
        source: 'proxy',
        method: 'node/removed',
        params: { id: peerNode.hostUuid }
    })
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
        if (rpc === 'engine:prepare-shutdown') return prepareShutdown()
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
    await vi.advanceTimersByTimeAsync(5000)
    vi.clearAllMocks()
})

afterEach(async () => {
    appInfo.reportMacUpdateEnd(usableRecord('confirmed'))
    appInfo.reportRemoteAttempt(null)
    appInfo.setRemoteUpdatesAllowed(false)
    holdRemoteRequest(null)
    await supervisor.stop()
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
    fs.rmSync(mocks.directory, { recursive: true, force: true })
})

it('reports idle, checking, available, not-available, downloading and downloaded', async () => {
    appInfo.reportUpdaterStatus({
        phase: 'idle',
        currentVersion: VERSION,
        latestVersion: null,
        error: null,
        downloadPercent: null
    })
    expect(appInfo.currentAppInfo()).toEqual({ version: VERSION })
    emit('checking-for-update')
    expect(getUpdateStatus().phase).toBe('checking')
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
    available()
    expect(appInfo.currentAppInfo()).toEqual({ version: VERSION, latestVersion: NEXT })
    const download = downloadUpdate()
    expect(appInfo.currentAppInfo().updateStep).toBe('downloading')
    await download
    emit('update-downloaded', { version: NEXT })
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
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
    expect(getUpdateStatus().phase).toBe('available')
    expect(appInfo.currentAppInfo().updateStep).toBe('failed')
    await downloadUpdate()
    mocks.install.mockRejectedValueOnce(new Error('install failure'))
    await quitAndInstallUpdate()
    expect(getUpdateStatus().phase).toBe('downloaded')
    expect(appInfo.currentAppInfo().updateStep).toBe('failed')
    mocks.install.mockRejectedValueOnce(new Error('install failure'))
    const retry = quitAndInstallUpdate()
    expect(appInfo.currentAppInfo().updateStep).toBe('installing')
    await retry
})

it.each(['undone', 'aborted', 'needs-attention'])(
    'keeps terminal %s failure, not its target, after a successful check before the first send',
    async step => {
        setPlatform('darwin')
        mocks.readRecord.mockReturnValue(usableRecord(step))
        initializeUpdater()
        ready()
        await drain()
        expect(appCalls[0]?.params).toEqual({
            version: VERSION,
            latestVersion: VERSION,
            updateStep: 'failed'
        })
    }
)

it('publishes installing without a request ID before the first send when the record is unreadable', async () => {
    setPlatform('darwin')
    mocks.readRecord.mockImplementation(() => {
        throw new Error('unreadable')
    })
    initializeUpdater()
    ready()
    await drain()
    expect(appCalls[0]?.params).toMatchObject({ version: VERSION, updateStep: 'installing' })
    expect(appCalls[0]?.params).not.toHaveProperty('requestId')
})

it('leaves an Intel Mac with an unreadable record unchanged', () => {
    vi.stubGlobal(
        'process',
        Object.create(process, {
            platform: { value: 'darwin' },
            arch: { value: 'x64' },
            resourcesPath: { get: () => mocks.directory }
        })
    )
    mocks.readRecord.mockImplementation(() => {
        throw new Error('unreadable')
    })
    initializeUpdater()
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
})

it('publishes failed for a needs-attention record of the running version without a request', () => {
    setPlatform('darwin')
    mocks.readRecord.mockReturnValue(usableRecord('needs-attention', VERSION))
    initializeUpdater()
    expect(appInfo.currentAppInfo()).toMatchObject({ version: VERSION, updateStep: 'failed' })
    expect(appInfo.currentAppInfo()).not.toHaveProperty('requestId')
})

it.each(['undone', 'aborted'])(
    'keeps a %s record without a request for the running version clean',
    step => {
        setPlatform('darwin')
        mocks.readRecord.mockReturnValue(usableRecord(step, VERSION))
        initializeUpdater()
        expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
    }
)

it.each(['already running', 'older target', 'confirmed', 'unpackaged', 'not macOS'])(
    'does not report failure for %s history',
    scenario => {
        if (scenario !== 'not macOS') setPlatform('darwin')
        if (scenario === 'unpackaged') mocks.packaged = false
        const step = scenario === 'confirmed' ? 'confirmed' : 'undone'
        const target =
            scenario === 'already running' ? VERSION : scenario === 'older target' ? '0.0.0' : NEXT
        mocks.readRecord.mockReturnValue(usableRecord(step, target))
        initializeUpdater()
        expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
        if (scenario === 'unpackaged' || scenario === 'not macOS')
            expect(mocks.readRecord).not.toHaveBeenCalled()
    }
)

it('publishes a later terminal outcome even when its notice is acknowledged', async () => {
    setPlatform('darwin')
    const record = usableRecord('prepared')
    mocks.readRecord.mockReturnValue(record)
    ready()
    reportUpdateOutcome()
    await drain()
    expect(appInfo.currentAppInfo().updateStep).toBe('installing')
    mocks.readRecord.mockReturnValue({ ...record, step: 'undone' })
    mocks.markerMatches.mockReturnValue(true)
    await vi.advanceTimersByTimeAsync(1000)
    expect(mocks.showOverviewMessage).not.toHaveBeenCalled()
    expect(appCalls.at(-1)?.params).toEqual({
        version: VERSION,
        latestVersion: VERSION,
        updateStep: 'failed'
    })
})

it('sends once connected, and sends exactly once for 100 progress events', async () => {
    const broker = ready()
    await drain()
    expect(calls).toContain('discovery:subscribe')
    expect(calls).toContain('app:set-info')
    available()
    await drain()
    appCalls.length = 0
    const listener = vi.fn()
    const unsubscribe = appInfo.onAppInfoChanged(listener)
    try {
        for (let percent = 0; percent < 100; percent++) emit('download-progress', { percent })
        await drain()
        expect(listener).toHaveBeenCalledExactlyOnceWith({
            version: VERSION,
            latestVersion: NEXT,
            updateStep: 'downloading'
        })
    } finally {
        unsubscribe()
    }
    expect(appCalls).toEqual([
        { broker, params: { version: VERSION, latestVersion: NEXT, updateStep: 'downloading' } }
    ])
})

it('coalesces in-flight changes and sends the newest record after the reply', async () => {
    const pending = deferred()
    sendInfo = vi.fn().mockReturnValueOnce(pending.promise).mockResolvedValue({ ok: true })
    const broker = ready()
    await drain()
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
    await drain()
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
    sendInfo = vi.fn().mockReturnValueOnce(old.promise).mockResolvedValue({ ok: true })
    const first = ready()
    await drain()
    first.emit('exit', { source: 'broker', code: 1 })
    available()
    const broker = ready()
    await drain()
    expect(appCalls).toEqual([
        { broker: first, params: { version: VERSION, latestVersion: VERSION } },
        { broker, params: { version: VERSION, latestVersion: NEXT } }
    ])
    old.resolve({ ok: true })
    await drain()
    emit('update-not-available', { version: VERSION })
    await drain()
    expect(appCalls).toHaveLength(3)
    expect(appCalls.at(-1)).toEqual({
        broker,
        params: { version: VERSION, latestVersion: VERSION }
    })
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

it('pushes the broker-local row on an app change before resolving self identity', async () => {
    expect(state.getSelfId()).toBeNull()
    emitVersionSnapshot(ready())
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
    expect(state.getSelfId()).toBeNull()
})

it.each(['exit', 'stop'])(
    'clears remote reports on broker %s and waits for fresh proof',
    async ending => {
        const first = ready()
        emitVersionSnapshot(first)
        await drain()
        const { [peerNode.hostUuid]: before } = state.getNodesInitial().nodes
        expect(before).toMatchObject({ port: 14318, app: peerApp })
        const cleared = { ...before, app: undefined }
        const other = state.getNodesInitial().nodes[otherPeerNode.hostUuid]
        expect(other.app).toEqual(peerApp)
        const otherCleared = { ...other, app: undefined }
        vi.mocked(emitBridgePush).mockClear()

        const shutdown = deferred()
        if (ending === 'stop') prepareShutdown = () => shutdown.promise
        const stopping = ending === 'stop' ? supervisor.stop() : undefined
        if (ending === 'exit') first.emit('exit', { source: 'broker', code: 1 })
        try {
            expect(state.getNodesInitial().nodes[peerNode.hostUuid]).toEqual(cleared)
            expect(emitBridgePush).toHaveBeenCalledWith('nodes:upsert', cleared)
            expect(state.getNodesInitial().nodes[otherPeerNode.hostUuid]).toEqual(otherCleared)
            expect(emitBridgePush).toHaveBeenCalledWith('nodes:upsert', otherCleared)
            expect(state.getNodesInitial().nodes[localNode.hostUuid].app).toEqual(
                appInfo.currentAppInfo()
            )
            expect(
                vi
                    .mocked(emitBridgePush)
                    .mock.calls.filter(([channel]) => channel === 'nodes:upsert')
            ).toHaveLength(2)
            emitVersionSnapshot(first)
            expect(state.getNodesInitial().nodes[peerNode.hostUuid].app).toBeUndefined()
        } finally {
            shutdown.resolve(null)
            await stopping
        }
        const second = ready()
        emitVersionSnapshot(first)
        emitProxyUpdate(second)
        expect(state.getNodesInitial().nodes[peerNode.hostUuid]).toMatchObject({ port: 11434 })
        expect(state.getNodesInitial().nodes[peerNode.hostUuid].app).toBeUndefined()
        emitVersionSnapshot(second)
        expect(state.getNodesInitial().nodes[peerNode.hostUuid].app).toEqual(peerApp)
        await drain()
    }
)

it('retires the subscriber and peer record when startup fails after the broker comes up', async () => {
    mocks.startPoller.mockImplementationOnce(() => {
        const child = brokers.at(-1)
        if (!child) throw new Error('Missing broker fixture')
        announceReady(child)
        emitVersionSnapshot(child)
        throw new Error('Startup failed after spawning broker')
    })
    expect(() => supervisor.start()).toThrow('Startup failed after spawning broker')
    const first = brokers.at(-1)
    if (!first) throw new Error('Missing abandoned broker fixture')
    expect(state.getNodesInitial().nodes[peerNode.hostUuid].app).toBeUndefined()
    emitVersionSnapshot(first)
    expect(state.getNodesInitial().nodes[peerNode.hostUuid].app).toBeUndefined()
    available()
    await drain()
    expect(appCalls).toHaveLength(0)
    expect(JsonRpcSubprocess.prototype.stop).toHaveBeenCalledTimes(1)
    const second = ready()
    await drain()
    expect(appCalls.at(-1)).toEqual({ broker: second, params: appInfo.currentAppInfo() })
    emitVersionSnapshot(second)
    expect(state.getNodesInitial().nodes[peerNode.hostUuid].app).toEqual(peerApp)
})

it('continues a download past a throwing app-info listener', async () => {
    available()
    const listener = vi.fn()
    const removeBroken = appInfo.onAppInfoChanged(() => {
        throw new Error('private listener error')
    })
    const removeListener = appInfo.onAppInfoChanged(listener)
    try {
        await downloadUpdate()
        expect(listener).toHaveBeenCalledExactlyOnceWith(appInfo.currentAppInfo())
        expect(mocks.download).toHaveBeenCalledTimes(1)
        expect(mocks.updaterWarn).toHaveBeenCalledExactlyOnceWith(
            '[updater] App info listener failed'
        )
    } finally {
        removeBroken()
        removeListener()
    }
})

it('sends the broker record and starts the download even when the local upsert throws', async () => {
    const child = ready()
    emitVersionSnapshot(child)
    available()
    await drain()
    vi.mocked(emitBridgePush).mockImplementationOnce(() => {
        throw new Error('private IPC error')
    })
    await downloadUpdate()
    await drain()
    expect(mocks.download).toHaveBeenCalledTimes(1)
    expect(appCalls.at(-1)).toEqual({
        broker: child,
        params: { version: VERSION, latestVersion: NEXT, updateStep: 'downloading' }
    })
    expect(mocks.warn).toHaveBeenCalledExactlyOnceWith({
        sublevel: 'broker',
        message: 'Could not refresh a local app info row'
    })
})

it('shows the timed recovery notice and notifies other observers even when observers throw', async () => {
    setPlatform('darwin')
    const record = usableRecord('prepared')
    mocks.readRecord.mockReturnValue(record)
    const removeBroken = appInfo.onAppInfoChanged(() => {
        throw new Error('private recovery error')
    })
    const child = ready()
    emitVersionSnapshot(child)
    reportUpdateOutcome()
    await drain()
    mocks.updaterWarn.mockClear()
    vi.mocked(emitBridgePush).mockImplementationOnce(() => {
        throw new Error('private IPC error')
    })
    try {
        mocks.readRecord.mockReturnValue({ ...record, step: 'undone' })
        await vi.advanceTimersByTimeAsync(1000)
        expect(mocks.showOverviewMessage).toHaveBeenCalledWith(
            expect.objectContaining({ id: `app-update:${record.id}` }),
            expect.any(Function)
        )
        expect(appCalls.at(-1)).toEqual({
            broker: child,
            params: { version: VERSION, latestVersion: VERSION, updateStep: 'failed' }
        })
        expect(mocks.updaterWarn).toHaveBeenCalledExactlyOnceWith(
            '[updater] App info listener failed'
        )
        expect(mocks.warn).toHaveBeenCalledExactlyOnceWith({
            sublevel: 'broker',
            message: 'Could not refresh a local app info row'
        })
    } finally {
        removeBroken()
    }
})

it.each<NodeJS.Platform>(['win32', 'linux'])(
    'keeps %s downloaded through a six-hour tick and a no-op quit, but reports a refusal',
    async platform => {
        setPlatform(platform)
        available()
        emit('update-downloaded', { version: NEXT })
        mocks.check.mockImplementation(async () => {
            emit('checking-for-update')
        })
        const observedSteps = vi.fn()
        const unsubscribe = appInfo.onAppInfoChanged(observedSteps)
        const shutdown = deferred<void>()
        mocks.destroyConnector.mockReturnValueOnce(shutdown.promise)
        const install = quitAndInstallUpdate()
        const duringShutdown = getUpdateStatus().phase
        await vi.advanceTimersByTimeAsync(6 * 60 * 60 * 1000)
        const afterTick = getUpdateStatus().phase
        shutdown.resolve(undefined)
        await install
        try {
            expect(duringShutdown).toBe('downloaded')
            expect(afterTick).toBe('downloaded')
            expect(mocks.check).not.toHaveBeenCalled()
            expect(mocks.quitAndInstall).toHaveBeenCalledTimes(1)
            expect(getUpdateStatus().phase).toBe('downloaded')
            expect(observedSteps).not.toHaveBeenCalled()
            mocks.quitAndInstall.mockImplementationOnce(() => emit('error', new Error('refused')))
            await quitAndInstallUpdate()
            expect(appInfo.currentAppInfo().updateStep).toBe('failed')
            expect(observedSteps).toHaveBeenCalledExactlyOnceWith(appInfo.currentAppInfo())
            await vi.advanceTimersByTimeAsync(6 * 60 * 60 * 1000)
            expect(mocks.check).toHaveBeenCalledTimes(1)
            expect(getUpdateStatus().phase).toBe('checking')
            emit('update-downloaded', { version: NEXT })
            expect(appInfo.currentAppInfo().updateStep).toBe('failed')
            observedSteps.mockClear()
            await quitAndInstallUpdate()
            expect(getUpdateStatus().phase).toBe('downloaded')
            expect(observedSteps).toHaveBeenCalledExactlyOnceWith({
                version: VERSION,
                latestVersion: NEXT
            })
        } finally {
            unsubscribe()
        }
    }
)

const REQUEST = 'f'.repeat(32)
const remoteInstall: RemoteInstall = {
    requestId: REQUEST,
    requestedBy: 'studio',
    mayContinue: async () => true
}

it('publishes whether this Mac takes requests, and the step of the latest one', () => {
    appInfo.setRemoteUpdatesAllowed(true)
    appInfo.reportRemoteAttempt({ requestId: REQUEST, step: 'waiting' })
    expect(appInfo.currentAppInfo()).toMatchObject({
        remoteUpdates: true,
        updateStep: 'waiting',
        requestId: REQUEST
    })
    appInfo.reportRemoteAttempt({ requestId: REQUEST, step: 'failed', reason: 'busy' })
    emit('checking-for-update')
    expect(appInfo.currentAppInfo()).toMatchObject({ updateStep: 'failed', stepReason: 'busy' })
    appInfo.reportInstallAttempt()
    expect(appInfo.currentAppInfo().requestId).toBeUndefined()
    appInfo.setRemoteUpdatesAllowed(false)
    expect(appInfo.currentAppInfo().remoteUpdates).toBeUndefined()
})

it.each([
    { step: 'prepared', target: NEXT, expected: 'installing' },
    { step: 'undone', target: NEXT, expected: 'failed' },
    { step: 'undone', target: VERSION, expected: 'failed' },
    { step: 'confirmed', target: VERSION, expected: undefined },
    { step: 'undone', target: '0.0.0', expected: undefined }
])(
    'after a restart reports a requested $step update to $target as $expected',
    ({ step, target, expected }) => {
        setPlatform('darwin')
        appInfo.reportMacUpdateEnd(usableRecord(step, target), REQUEST)
        expect(appInfo.currentAppInfo().updateStep).toBe(expected)
        const confirmed = step === 'confirmed' && target === VERSION
        expect(appInfo.currentAppInfo().requestId).toBe(expected || confirmed ? REQUEST : undefined)
    }
)

it('gives only a version from a check answered after the question', async () => {
    setPlatform('darwin')
    available(LATER)
    await expect(freshLatestVersion(1000)).resolves.toBeNull()
    mocks.check.mockImplementationOnce(async () => available(NEXT))
    await expect(freshLatestVersion(1000)).resolves.toBe(NEXT)

    const hung = deferred<void>()
    mocks.check.mockReturnValueOnce(hung.promise)
    const late = freshLatestVersion(1000)
    await vi.advanceTimersByTimeAsync(1000)
    await expect(late).resolves.toBeNull()
    const joined = freshLatestVersion(1000)
    available(LATER)
    hung.resolve()
    await expect(joined).resolves.toBe(LATER)
})

it('reports a terminal busy result while remote staging is still cleaning up', async () => {
    const release = macReleaseOnOffer(NEXT)
    await downloadRemoteRelease(release, anySignal())
    appInfo.reportRemoteAttempt({ requestId: REQUEST, step: 'waiting' })
    const staged = deferred<void>()
    mocks.install.mockReturnValueOnce(staged.promise)
    const install = installRemoteRelease(release, remoteInstall)
    expect(getUpdateStatus().phase).toBe('installing')
    expect(appInfo.currentAppInfo().updateStep).toBe('waiting')
    appInfo.reportRemoteAttempt({ requestId: REQUEST, step: 'failed', reason: 'busy' })
    expect.soft(appInfo.currentAppInfo()).toMatchObject({
        requestId: REQUEST,
        updateStep: 'failed',
        stepReason: 'busy'
    })
    staged.reject(new MacInstallDeclined())
    await expect(install).resolves.toBe('declined')
})

it('returns to downloaded, without a failure, when the last question says no', async () => {
    setPlatform('darwin')
    available(NEXT)
    const release = currentRelease()
    if (!release) throw new Error('Missing release fixture')
    await expect(downloadRemoteRelease(release, new AbortController().signal)).resolves.toBe(true)
    mocks.install.mockRejectedValueOnce(new MacInstallDeclined())
    await expect(installRemoteRelease(release, remoteInstall)).resolves.toBe('declined')
    expect(getUpdateStatus()).toMatchObject({ phase: 'downloaded', error: null })
    expect(updaterBusy()).toBe(false)
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()

    mocks.install.mockRejectedValueOnce(new Error('install failure'))
    const onLocalInstall = vi.fn()
    holdRemoteRequest({ requestId: REQUEST, requestedBy: 'studio', onLocalInstall })
    await quitAndInstallUpdate()
    const taken = mocks.install.mock.calls.at(-1)?.[1]
    expect(taken).toMatchObject({ requestId: REQUEST, requestedBy: 'studio' })
    await expect(taken?.mayContinue()).resolves.toBe(true)
    await expect(onLocalInstall.mock.calls[0]?.[0]).resolves.toBe('failed')
})

it('leaves a cancelled download available, with no failure', async () => {
    setPlatform('darwin')
    available(LATER)
    const release = currentRelease()
    if (!release) throw new Error('Missing release fixture')
    const cancel = new AbortController()
    mocks.download.mockImplementationOnce(async () => {
        cancel.abort()
        throw new Error('aborted')
    })
    await expect(downloadRemoteRelease(release, cancel.signal)).resolves.toBe(false)
    expect(getUpdateStatus()).toMatchObject({ phase: 'available', error: null })
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
})

it('keeps installing through the startup check while the record is unconfirmed', () => {
    setPlatform('darwin')
    appInfo.reportMacUpdateEnd(usableRecord('prepared'), REQUEST)
    emit('checking-for-update')
    emit('update-not-available', { version: VERSION })
    expect(appInfo.currentAppInfo()).toMatchObject({
        updateStep: 'installing',
        requestId: REQUEST
    })
})

const downloading = { phase: 'downloading', currentVersion: VERSION, error: null } as const

it('keeps the confirmed request in every later record that has no step', () => {
    setPlatform('darwin')
    appInfo.reportMacUpdateEnd(usableRecord('confirmed', VERSION), REQUEST)
    expect(appInfo.currentAppInfo().requestId).toBe(REQUEST)
    expect(appInfo.currentAppInfo()).not.toHaveProperty('updateStep')

    appInfo.reportUpdaterStatus({ ...downloading, latestVersion: NEXT, downloadPercent: 0 })
    expect(appInfo.currentAppInfo().updateStep).toBe('downloading')
    expect(appInfo.currentAppInfo()).not.toHaveProperty('requestId')
    appInfo.reportUpdaterStatus({
        ...downloading,
        phase: 'downloaded',
        latestVersion: NEXT,
        downloadPercent: null
    })
    expect(appInfo.currentAppInfo().requestId).toBe(REQUEST)
})

it('publishes the confirmed request before the first send', async () => {
    setPlatform('darwin')
    const record = usableRecord('confirmed', VERSION)
    mocks.readRecord.mockReturnValue(record)
    const directory = path.join(mocks.directory, 'app-update')
    fs.mkdirSync(directory, { mode: 0o700 })
    fs.writeFileSync(
        path.join(directory, 'request.json'),
        JSON.stringify({ id: record.id, requestId: REQUEST, requestedBy: 'studio' }),
        { mode: 0o600 }
    )
    initializeUpdater()
    ready()
    await drain()
    expect(appCalls[0]?.params).toMatchObject({ version: VERSION, requestId: REQUEST })
    expect(appCalls[0]?.params).not.toHaveProperty('updateStep')
})

it.each([
    { step: 'confirmed', target: NEXT },
    { step: 'undone', target: VERSION },
    { step: 'aborted', target: VERSION },
    { step: 'needs-attention', target: VERSION },
    { step: 'confirming', target: VERSION }
])(
    'never publishes a $step request for $target without a step, whatever runs later',
    ({ step, target }) => {
        setPlatform('darwin')
        const later = 'd'.repeat(32)
        const clean: string[] = []
        const stop = appInfo.onAppInfoChanged(info => {
            if (!info.updateStep && info.requestId) clean.push(info.requestId)
        })
        appInfo.reportMacUpdateEnd(usableRecord(step, target), REQUEST)
        appInfo.reportUpdaterStatus({ ...downloading, latestVersion: NEXT, downloadPercent: 0 })
        appInfo.reportUpdaterStatus({
            ...downloading,
            phase: 'downloaded',
            latestVersion: NEXT,
            downloadPercent: null
        })
        appInfo.reportRemoteAttempt({ requestId: later, step: 'waiting' })
        appInfo.reportRemoteAttempt(null)
        appInfo.reportInstallAttempt()
        stop()
        expect(clean).toEqual([])
    }
)

it('adds no request while a record is unreadable', () => {
    setPlatform('darwin')
    appInfo.reportMacUpdateEnd(usableRecord('confirmed', VERSION), REQUEST)
    appInfo.reportMacUpdateUnreadable(true)
    appInfo.reportMacUpdateUnreadable(false)
    expect(appInfo.currentAppInfo()).not.toHaveProperty('requestId')
})

it('leaves an Intel Mac clean for a needs-attention record of the running version', () => {
    vi.stubGlobal(
        'process',
        Object.create(process, {
            platform: { value: 'darwin' },
            arch: { value: 'x64' },
            resourcesPath: { get: () => mocks.directory }
        })
    )
    mocks.readRecord.mockReturnValue(usableRecord('needs-attention', VERSION))
    initializeUpdater()
    expect(appInfo.currentAppInfo().updateStep).toBeUndefined()
})

function brokerSettings(handle: (rpc: string) => Promise<JsonValue>): void {
    vi.mocked(JsonRpcSubprocess.prototype.call).mockImplementation(function (
        this: JsonRpcSubprocess,
        rpc: string
    ) {
        calls.push(rpc)
        if (rpc === 'engine:prepare-shutdown') return prepareShutdown()
        return rpc.startsWith('settings/') ? handle(rpc) : Promise.resolve({ ok: true })
    })
}

function setInstalledMac(): void {
    setPlatform('darwin')
    vi.spyOn(process, 'execPath', 'get').mockReturnValue(
        '/Applications/PAIR.app/Contents/MacOS/PAIR'
    )
}

it.each([
    { saved: true, where: 'an installed Mac', installed: true, published: true },
    { saved: false, where: 'an installed Mac', installed: true, published: undefined },
    { saved: true, where: 'Linux', installed: false, published: undefined }
])('reads a saved $saved on connecting on $where', async ({ saved, installed, published }) => {
    if (installed) setInstalledMac()
    brokerSettings(async () => ({ value: saved }))
    ready()
    await drain()
    expect(calls).toContain('settings/get-remote-app-updates')
    expect(appInfo.currentAppInfo().remoteUpdates).toBe(published)
})

it('reads what is saved when the save call fails', async () => {
    setInstalledMac()
    let saved = false
    brokerSettings(async rpc => {
        if (rpc === 'settings/get-remote-app-updates') return { value: saved }
        saved = true
        throw new Error('timed out')
    })
    ready()
    await drain()
    await expect(supervisor.setRemoteUpdatesSetting(true)).resolves.toBe(true)
    expect(appInfo.currentAppInfo().remoteUpdates).toBe(true)
})

it.each(['succeeds', 'fails', 'times out'])(
    'waits on a remount when enabling %s',
    async outcome => {
        setInstalledMac()
        const saving = deferred()
        let saved = false
        brokerSettings(rpc =>
            rpc === 'settings/get-remote-app-updates'
                ? Promise.resolve({ value: saved })
                : saving.promise
        )
        initializeRemoteUpdates()
        const broker = ready()
        await drain()
        vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
        vi.stubGlobal('windowApi', {
            update: {
                getRemoteAllowed: async () => ({
                    allowed: await supervisor.remoteUpdatesSetting()
                }),
                setRemoteAllowed: (value: boolean) => supervisor.setRemoteUpdatesSetting(value)
            }
        })
        const container = document.createElement('div')
        const root = createRoot(container)
        const toggle = () => container.querySelector<HTMLInputElement>('[role="switch"]')
        try {
            await act(async () => root.render(createElement(RemoteUpdatesSetting)))
            expect(toggle()?.checked).toBe(false)
            await act(async () => toggle()?.click())
            await act(async () => root.render(null))
            saved = outcome !== 'fails'
            await act(async () => root.render(createElement(RemoteUpdatesSetting)))
            expect.soft(toggle()).toBeNull()
            broker.emit('notification', {
                source: 'broker',
                method: 'app:update-requested',
                params: { requestId: REQUEST, version: NEXT, requestedBy: 'studio', local: false }
            })
            await drain()
            expect
                .soft(JsonRpcSubprocess.prototype.call)
                .toHaveBeenCalledWith(
                    'app:update-reply',
                    { requestId: REQUEST, accepted: false, reason: 'disabled' },
                    expect.any(Number)
                )
            await act(async () => {
                if (outcome === 'succeeds') saving.resolve({ ok: true })
                else saving.reject(new Error(outcome))
            })
            expect(toggle()?.checked).toBe(saved)
            expect(toggle()?.disabled).toBe(false)
        } finally {
            act(() => root.unmount())
        }
    }
)

it('refuses a remote request immediately when a previously enabled setting is being saved', async () => {
    setInstalledMac()
    const saving = deferred()
    brokerSettings(rpc =>
        rpc === 'settings/get-remote-app-updates'
            ? Promise.resolve({ value: true })
            : saving.promise
    )
    initializeRemoteUpdates()
    const broker = ready()
    await drain()
    const save = supervisor.setRemoteUpdatesSetting(false)
    broker.emit('notification', {
        source: 'broker',
        method: 'app:update-requested',
        params: { requestId: REQUEST, version: NEXT, requestedBy: 'studio', local: false }
    })
    await drain()
    expect
        .soft(JsonRpcSubprocess.prototype.call)
        .toHaveBeenCalledWith(
            'app:update-reply',
            { requestId: REQUEST, accepted: false, reason: 'disabled' },
            expect.any(Number)
        )
    saving.resolve({ ok: true })
    await save
})

it.each([false, true])(
    'ignores the retiring broker setting (%s) during an orderly stop and reads the replacement',
    async saved => {
        setInstalledMac()
        initializeRemoteUpdates()
        let value = saved
        brokerSettings(async () => ({ value }))
        const retiring = ready()
        await drain()
        await expect(supervisor.remoteUpdatesSetting()).resolves.toBe(saved)
        const shutdown = deferred()
        prepareShutdown = () => shutdown.promise
        const stopping = supervisor.stop()
        try {
            expect(calls.at(-1)).toBe('engine:prepare-shutdown')
            calls.length = 0
            await expect.soft(supervisor.remoteUpdatesSetting()).resolves.toBeNull()
            await expect.soft(supervisor.setRemoteUpdatesSetting(saved)).resolves.toBeNull()
            retiring.emit('notification', {
                source: 'broker',
                method: 'app:update-requested',
                params: {
                    requestId: REQUEST,
                    version: VERSION,
                    requestedBy: 'studio',
                    local: false
                }
            })
            await drain()
            expect.soft(calls).toEqual(['app:update-reply'])
            expect
                .soft(JsonRpcSubprocess.prototype.call)
                .toHaveBeenCalledWith(
                    'app:update-reply',
                    { requestId: REQUEST, accepted: false, reason: 'disabled' },
                    expect.any(Number)
                )
        } finally {
            shutdown.resolve(null)
            await stopping
        }

        value = !saved
        const call = vi.mocked(JsonRpcSubprocess.prototype.call)
        call.mockClear()
        ready()
        await drain()
        expect
            .soft(call.mock.calls.filter(([rpc]) => rpc === 'settings/get-remote-app-updates'))
            .toHaveLength(1)
        await expect.soft(supervisor.remoteUpdatesSetting()).resolves.toBe(value)
        const reports = call.mock.calls.filter(([rpc]) => rpc === 'app:set-info')
        expect(reports).toHaveLength(1)
        if (value) expect(reports[0]?.[1]).toMatchObject({ remoteUpdates: true })
        else expect(reports[0]?.[1]).not.toHaveProperty('remoteUpdates')
    }
)

it.each([true, false])(
    'keeps the broker grace when stdin breaks during engine shutdown (exits at 8 s: %s)',
    async exits => {
        vi.mocked(subprocess.start).mockImplementation(startSubprocess)
        vi.mocked(subprocess.call).mockImplementation(callSubprocess)
        vi.mocked(subprocess.stop).mockImplementation(stopSubprocess)
        const child = Object.assign(new EventEmitter(), {
            exitCode: null,
            signalCode: null,
            stdin: new PassThrough(),
            stdout: new PassThrough(),
            stderr: new PassThrough(),
            kill: vi.fn()
        })
        mocks.spawnBroker.mockReturnValueOnce(child)
        const write = vi.spyOn(child.stdin, 'write')
        supervisor.start()
        const stopping = supervisor.stop()
        try {
            await drain()
            expect(mocks.spawnBroker).toHaveBeenCalledOnce()
            expect(write).toHaveBeenCalledExactlyOnceWith(
                expect.stringContaining('"method":"engine:prepare-shutdown"'),
                expect.any(Function)
            )
            child.stdin.emit('error', new Error('EPIPE'))
            await vi.advanceTimersByTimeAsync(exits ? 8_000 : 14_999)
            expect.soft(child.kill).not.toHaveBeenCalled()
            if (exits) child.emit('exit', 0)
            else await vi.advanceTimersByTimeAsync(2) // grace timer, then its deferred kill
            expect(child.kill.mock.calls).toEqual(exits ? [] : [['SIGKILL']])
        } finally {
            child.emit('exit', 0)
            child.stdout.end()
            child.stderr.end()
            await stopping
        }
    }
)

it('does not apply an old read after a save or a broker change', async () => {
    setInstalledMac()
    const oldRead = deferred()
    const retiredRead = deferred()
    let reads = 0
    brokerSettings(async rpc => {
        if (rpc !== 'settings/get-remote-app-updates') return { ok: true }
        reads++
        if (reads === 1) return oldRead.promise
        if (reads === 2) return retiredRead.promise
        return { value: true }
    })
    const first = ready()
    await drain()
    await supervisor.setRemoteUpdatesSetting(true)
    oldRead.resolve({ value: false })
    await drain()
    await expect(supervisor.remoteUpdatesSetting()).resolves.toBe(true)
    first.emit('exit', { source: 'broker', code: 1 })
    const second = ready()
    await drain()
    second.emit('exit', { source: 'broker', code: 1 })
    ready()
    await drain()
    retiredRead.resolve({ value: false })
    await drain()
    await expect(supervisor.remoteUpdatesSetting()).resolves.toBe(true)
})

it('has no value, and takes no requests, while the setting cannot be read', async () => {
    setInstalledMac()
    let readable = false
    brokerSettings(async () => {
        if (!readable) throw new Error('no settings worker')
        return { value: true }
    })
    ready()
    await drain()
    await expect(supervisor.remoteUpdatesSetting()).resolves.toBeNull()
    await expect(supervisor.remoteUpdatesAllowed()).resolves.toBe(false)
    expect(appInfo.currentAppInfo().remoteUpdates).toBeUndefined()
    readable = true
    await expect(supervisor.remoteUpdatesSetting()).resolves.toBe(true)
    expect(appInfo.currentAppInfo().remoteUpdates).toBe(true)
})

it('publishes the app record only once the saved setting has been read', async () => {
    setInstalledMac()
    const read = deferred()
    brokerSettings(() => read.promise)
    ready()
    await drain()
    expect(calls).toContain('discovery:subscribe')
    expect(calls).not.toContain('app:set-info')
    read.resolve({ value: true })
    await drain()
    const sent = vi
        .mocked(JsonRpcSubprocess.prototype.call)
        .mock.calls.filter(call => call[0] === 'app:set-info')
    expect(sent).toHaveLength(1)
    expect(JSON.stringify(sent[0]?.[1])).toContain('"remoteUpdates":true')
})

it('pushes the broker-local row for an app change made during the setting read', async () => {
    setInstalledMac()
    const read = deferred()
    brokerSettings(() => read.promise)
    emitVersionSnapshot(ready())
    await drain()
    available()
    vi.mocked(emitBridgePush).mockClear()
    read.resolve({ value: true })
    await drain()
    expect(emitBridgePush).toHaveBeenCalledWith(
        'nodes:upsert',
        expect.objectContaining({
            id: localNode.hostUuid,
            app: expect.objectContaining({ latestVersion: NEXT })
        })
    )
})

it('leaves publishing to the next broker when one exits during the setting read', async () => {
    setInstalledMac()
    const first = deferred()
    let reads = 0
    brokerSettings(async rpc => {
        if (rpc !== 'settings/get-remote-app-updates') return null
        // Saved off changes nothing, so only the second start can publish.
        return ++reads === 1 ? first.promise : { value: false }
    })
    const exited = ready()
    await drain()
    exited.emit('exit', { source: 'broker', code: 1 })
    supervisor.start()
    const next = brokers.at(-1)
    if (!next || next === exited) throw new Error('Missing second broker')
    first.resolve({ value: true })
    await drain()
    expect(calls).not.toContain('app:set-info')
    announceReady(next)
    await drain()
    expect(calls.filter(rpc => rpc === 'app:set-info')).toHaveLength(1)
})

it('publishes the app record when the saved setting cannot be read', async () => {
    setInstalledMac()
    brokerSettings(async () => {
        throw new Error('no settings worker')
    })
    ready()
    await drain()
    expect(calls.filter(rpc => rpc === 'app:set-info')).toHaveLength(1)
})

it('keeps the latest save when an earlier one fails after it', async () => {
    setInstalledMac()
    const first = deferred()
    let saves = 0
    brokerSettings(async rpc => {
        if (rpc !== 'settings/set-remote-app-updates') throw new Error('no settings worker')
        return ++saves === 1 ? first.promise : { ok: true }
    })
    ready()
    await drain()
    const older = supervisor.setRemoteUpdatesSetting(false)
    await expect(supervisor.setRemoteUpdatesSetting(true)).resolves.toBe(true)
    first.reject(new Error('timed out'))
    await expect(older).resolves.toBe(true)
    expect(appInfo.currentAppInfo().remoteUpdates).toBe(true)
})

function macReleaseOnOffer(version: string) {
    setPlatform('darwin')
    available(version)
    const release = currentRelease()
    if (!release) throw new Error('Missing release fixture')
    return release
}

const anySignal = () => new AbortController().signal

it.each([
    { found: null, lost: true },
    { found: '/cached.dmg', lost: false }
])(
    'calls a download lost only once the cache check has finished without it',
    async ({ found, lost }) => {
        const release = macReleaseOnOffer(NEXT)
        await downloadRemoteRelease(release, anySignal())
        const verify = deferred<string | null>()
        mocks.verified.mockReturnValueOnce(verify.promise)
        available(NEXT)
        await drain()
        expect(downloadLost(release)).toBe(false)
        verify.resolve(found)
        await drain()
        expect(downloadLost(release)).toBe(lost)
    }
)

it('waits for a download this computer started before answering', async () => {
    const release = macReleaseOnOffer(LATER)
    const held = deferred<void>()
    mocks.download.mockReturnValueOnce(held.promise)
    const local = downloadUpdate()
    await drain()
    const remote = downloadRemoteRelease(release, anySignal())
    let answered = false
    void remote.then(() => (answered = true))
    await drain()
    expect(answered).toBe(false)
    held.resolve()
    await local
    await expect(remote).resolves.toBe(true)
})

it.each([
    { event: 'a newer release', overtake: () => available(LATER) },
    { event: 'no release', overtake: () => emit('update-not-available', { version: VERSION }) }
])(
    'downloads nothing when $event arrives while the cached file is verified',
    async ({ overtake }) => {
        const release = macReleaseOnOffer(NEXT)
        const verify = deferred<string | null>()
        mocks.verified.mockReturnValueOnce(verify.promise)
        const result = downloadRemoteRelease(release, anySignal())
        await drain()
        overtake()
        verify.resolve(null)
        await expect(result).resolves.toBe(false)
        expect(mocks.download).not.toHaveBeenCalled()
        expect(getUpdateStatus().phase).not.toBe('downloading')
    }
)

it('keeps a download ready when the check for a request fails', async () => {
    const release = macReleaseOnOffer(NEXT)
    await downloadRemoteRelease(release, anySignal())
    const offline = async () => {
        emit('checking-for-update')
        emit('error', new Error('offline'))
        throw new Error('offline')
    }
    mocks.check.mockImplementationOnce(offline)
    await expect(freshLatestVersion(1000)).resolves.toBeNull()
    expect(getUpdateStatus().phase).toBe('downloaded')
    mocks.install.mockRejectedValueOnce(new MacInstallDeclined())
    await quitAndInstallUpdate()
    expect(mocks.install).toHaveBeenCalledTimes(1)
    mocks.check.mockImplementationOnce(offline)
    await checkForUpdates()
    expect(getUpdateStatus().phase).toBe('error')
})

it.each([
    { id: REQUEST, replies: [{ requestId: REQUEST, accepted: false, reason: 'unsupported' }] },
    { id: 'not-a-request-id', replies: [] }
])('answers app:update-requested for request $id', async ({ id, replies }) => {
    initializeRemoteUpdates()
    const broker = ready()
    await drain()
    broker.emit('notification', {
        source: 'broker',
        method: 'app:update-requested',
        params: { requestId: id, version: NEXT, requestedBy: 'studio', local: false }
    })
    await drain()
    const sent = vi
        .mocked(JsonRpcSubprocess.prototype.call)
        .mock.calls.filter(call => call[0] === 'app:update-reply')
    expect(sent.map(call => call[1])).toEqual(replies)
})

it('installs nothing but the release on offer', async () => {
    const release = macReleaseOnOffer(NEXT)
    await downloadRemoteRelease(release, anySignal())
    const other = { ...release, version: LATER }
    await expect(installRemoteRelease(other, remoteInstall)).resolves.toBe('failed')
    expect(mocks.install).not.toHaveBeenCalled()
})

it('starts no second installation, and is busy while one runs', async () => {
    const release = macReleaseOnOffer(NEXT)
    const downloading = deferred<void>()
    mocks.download.mockReturnValueOnce(downloading.promise)
    const download = downloadRemoteRelease(release, anySignal())
    await drain()
    expect(updaterBusy()).toBe(true)
    downloading.resolve()
    await download
    expect(updaterBusy()).toBe(false)

    const installing = deferred<void>()
    mocks.install.mockReturnValueOnce(installing.promise)
    const first = installRemoteRelease(release, remoteInstall)
    expect(updaterBusy()).toBe(true)
    await expect(installRemoteRelease(release, remoteInstall)).resolves.toBe('failed')
    await quitAndInstallUpdate()
    expect(mocks.install).toHaveBeenCalledTimes(1)
    installing.reject(new MacInstallDeclined())
    await expect(first).resolves.toBe('declined')
})

it('resumes the helper once when the record stops reading after startup read it', async () => {
    setPlatform('darwin')
    const record = usableRecord('confirming', VERSION)
    const unreadable = (): MacUpdateRecord => {
        throw new Error('unreadable')
    }
    mocks.readRecord
        .mockImplementationOnce(unreadable)
        .mockReturnValueOnce(record)
        .mockImplementation(unreadable)
    mocks.spawnHelper.mockReset().mockReturnValue({ pid: 42, on: vi.fn(), unref: vi.fn() })
    expect(handleUnfinishedUpdate(mocks.directory, VERSION)).toBe('continue')
    initializeUpdater()
    reportUpdateOutcome()
    await drain()
    expect(mocks.spawnHelper).toHaveBeenCalledExactlyOnceWith(mocks.directory, 'resume')
    mocks.readRecord.mockReset().mockReturnValue({ ...record, step: 'confirmed' })
    await vi.advanceTimersByTimeAsync(1000)
})

it.each(['download', 'install'])(
    'drops a local %s failure once the running version is confirmed',
    async kind => {
        setPlatform('darwin')
        available(LATER)
        if (kind === 'install') await downloadUpdate()
        const record = usableRecord('confirming', VERSION)
        appInfo.reportMacUpdateEnd(record, REQUEST)
        if (kind === 'download') {
            mocks.download.mockRejectedValueOnce(new Error('download failure'))
            await downloadUpdate()
        } else {
            mocks.install.mockRejectedValueOnce(new Error('install failure'))
            await quitAndInstallUpdate()
        }
        const confirmed = { ...record, step: 'confirmed' }
        appInfo.reportMacUpdateEnd(confirmed, REQUEST)
        expect(appInfo.currentAppInfo()).toEqual({
            version: VERSION,
            latestVersion: LATER,
            requestId: REQUEST
        })
        mocks.download.mockRejectedValueOnce(new Error('download failure'))
        mocks.install.mockRejectedValueOnce(new Error('install failure'))
        if (kind === 'download') await downloadUpdate()
        else await quitAndInstallUpdate()
        appInfo.reportMacUpdateEnd(confirmed, REQUEST)
        expect(appInfo.currentAppInfo().updateStep).toBe('failed')
    }
)
