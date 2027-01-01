// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { app, BrowserWindow } from 'electron'
import log from 'electron-log'
import electronUpdater, { type UpdateInfo } from 'electron-updater'
import { destroyConnector } from '@/electron/connector'
import type { UpdateStatus } from '@/shared/types/update'
import pkg from '../../../package.json'
import getErrorString from '@/shared/utils/get-error-string'
import { notifyUpdateAvailable } from '@/electron/updater/update-notification'
import {
    type UpdateOperation,
    userFacingUpdateError
} from '@/electron/updater/update-error-message'
import {
    devMockCheckForUpdates,
    devMockDownloadUpdate,
    devMockQuitAndInstall,
    devMockUpdaterEnabled,
    initializeDevMockUpdater
} from '@/electron/updater/dev-mock'
import {
    clearPendingUpdate,
    readPendingUpdateVersion,
    writePendingUpdateVersion
} from '@/electron/updater/pending-update-store'
import {
    MacInstallDeclined,
    type RemoteInstall,
    installMacUpdate
} from '@/electron/updater/mac-install'
import {
    reportInstallAttempt,
    reportMacUpdateEnd,
    reportMacUpdateUnreadable,
    reportUpdaterStatus,
    type UpdaterStatusCause
} from '@/electron/updater/app-info'
import { macUpdateEnabled } from '@/electron/updater/mac-update-files'
import { keptRequest, startupRead } from '@/electron/updater/mac-recovery'
import {
    type MacRelease,
    MacUpdateError,
    cleanOldMacDmgs,
    downloadMacRelease,
    getMacUpdatesDir,
    macReleaseFrom,
    verifiedCachedDmg
} from '@/electron/updater/mac-download'
import { checkMacLocation, macStageHost } from '@/electron/updater/mac-stage'
import { systemErrorCode } from '@/electron/updater/system-error-code'
import { DEFAULT_UPDATE_BASE_URL } from '@/shared/utils/update-feed'

const { autoUpdater } = electronUpdater

// Set by electron.vite.config.ts.
declare const __PAIR_UPDATE_BASE_URL__: string

let status: UpdateStatus = {
    phase: 'idle',
    currentVersion: pkg.version,
    latestVersion: null,
    downloadPercent: null,
    error: null
}

let activeUpdateOperation: UpdateOperation | null = null

/**
 * Version of an update already downloaded to disk in a prior session (loaded
 * from the pending-update marker). When the next check reports this same
 * version is available, we re-arm electron-updater from its cache so the
 * "Restart & install" button reappears without a fresh download.
 */
let pendingDownloadedVersion: string | null = null

/** macOS: the release of the last `update-available` event. */
let macRelease: MacRelease | null = null
/** macOS: the release behind the offered Restart & install. */
let readyRelease: MacRelease | null = null
let macDownloading = false
let macInstalling = false
let macCheck: { overtaken: boolean } | null = null
const ignoreCheckEvent = (): boolean =>
    macInstalling || macDownloading || macCheck?.overtaken === true
/** A cache check's result counts only if no event, download or install followed. */
let macGeneration = 0
let macCacheCheck: Promise<void> = Promise.resolve()
let cacheChecks = 0
/** The last download started by either a local click or a remote request. */
let macDownload: Promise<void> = Promise.resolve()
/** Counts accepted feed answers, so that a caller can tell a fresh one. */
let feedCount = 0
let feedVersion: string | null = null
let runningCheck: { done: Promise<void>; feedCountBefore: number; forRequest: boolean } | null =
    null
/** The remote request a local Restart & install takes over. */
let remoteHold: RemoteHold | null = null

export type InstallResult = 'handed-off' | 'declined' | 'failed'

export interface RemoteHold {
    requestId: string
    requestedBy: string
    onLocalInstall: (result: Promise<InstallResult>) => void
}

async function offerCachedMacDownload(release: MacRelease, generation: number): Promise<void> {
    const cached = await verifiedCachedDmg(release, getMacUpdatesDir(app.getPath('userData')))
    if (generation !== macGeneration) return
    if (!cached) {
        forgetDownload()
        // Held back while the marker promised a download.
        notifyUpdateAvailable(release.version)
        return
    }
    readyRelease = release
    setStatus({
        phase: 'downloaded',
        latestVersion: release.version,
        downloadPercent: 100,
        error: null
    })
}

function forgetDownload(): void {
    clearPendingUpdate()
    pendingDownloadedVersion = null
    readyRelease = null
}

function onMacUpdateAvailable(info: UpdateInfo): void {
    readyRelease = null
    try {
        macRelease = macReleaseFrom(info, pkg.version, __PAIR_UPDATE_BASE_URL__)
    } catch (err) {
        macRelease = null
        failUpdate(err, 'check')
        return
    }
    setStatus(
        {
            phase: 'available',
            latestVersion: info.version,
            downloadPercent: null,
            error: null
        },
        'feed-result'
    )
    if (!macDownloading && pendingDownloadedVersion === info.version) {
        // One at a time, so that a download can wait for all of them.
        const next = macRelease
        const generation = macGeneration
        cacheChecks++
        macCacheCheck = macCacheCheck
            .then(() => offerCachedMacDownload(next, generation))
            .catch(err => log.warn(`[updater] Cache check failed: ${systemErrorCode(err)}`))
            .finally(() => {
                cacheChecks--
            })
    }
}

async function downloadMac(signal?: AbortSignal): Promise<void> {
    const release = macRelease
    if (!release) return
    macDownloading = true
    if (macCheck) macCheck.overtaken = true
    macGeneration++
    try {
        await checkMacLocation(macStageHost())
        // A cache check still running could delete the file we are about to write.
        await macCacheCheck
        await downloadMacRelease(
            release,
            getMacUpdatesDir(app.getPath('userData')),
            percent => {
                setStatus({ phase: 'downloading', downloadPercent: percent })
            },
            signal
        )
        activeUpdateOperation = null
        markDownloaded(release)
    } catch (err) {
        if (signal?.aborted) {
            activeUpdateOperation = null
            setStatus({ phase: 'available', downloadPercent: null, error: null })
        } else {
            failUpdate(err, 'download', 'available')
        }
    } finally {
        macDownloading = false
    }
}

function markDownloaded(release: MacRelease): void {
    writePendingUpdateVersion(release.version)
    pendingDownloadedVersion = release.version
    readyRelease = release
    setStatus({
        phase: 'downloaded',
        latestVersion: release.version,
        downloadPercent: 100,
        error: null
    })
}

async function installMac(): Promise<void> {
    const release = readyRelease
    if (!release || macInstalling || status.phase !== 'downloaded') return
    const hold = remoteHold
    const result = runInstall(
        release,
        hold
            ? {
                  requestId: hold.requestId,
                  requestedBy: hold.requestedBy,
                  // The person at this Mac clicked: no question about running jobs.
                  mayContinue: async () => true
              }
            : undefined
    )
    hold?.onLocalInstall(result)
    await result
}

async function runInstall(release: MacRelease, remote?: RemoteInstall): Promise<InstallResult> {
    macInstalling = true
    macGeneration++
    activeUpdateOperation = 'install'
    try {
        // The local controls lock during staging. Peers only see installing at commitment.
        setStatus({ phase: 'installing', error: null }, undefined, !remote)
        await installMacUpdate(release, remote)
        activeUpdateOperation = null
        return 'handed-off'
    } catch (err) {
        macInstalling = false
        if (err instanceof MacInstallDeclined) {
            activeUpdateOperation = null
            readyRelease = release
            setStatus({ phase: 'downloaded', error: null })
            return 'declined'
        }
        const lostDownload = err instanceof MacUpdateError && err.reason === 'checksum'
        if (lostDownload) forgetDownload()
        failUpdate(err, 'install', lostDownload ? 'available' : 'downloaded')
        return 'failed'
    }
}

/** The feed's version from a check made (or joined) now, or null within `timeoutMs`. */
export async function freshLatestVersion(timeoutMs: number): Promise<string | null> {
    const joined = runningCheck
    const before = joined ? joined.feedCountBefore : feedCount
    const done = joined ? joined.done : checkForUpdates()
    if (runningCheck) runningCheck.forRequest = true
    let timer: ReturnType<typeof setTimeout> | undefined
    try {
        await Promise.race([
            done,
            new Promise<void>(resolve => {
                timer = setTimeout(resolve, timeoutMs)
            })
        ])
    } finally {
        clearTimeout(timer)
    }
    return feedCount > before ? feedVersion : null
}

/** macOS: the release the feed last offered. */
export function currentRelease(): MacRelease | null {
    return macRelease
}

export function updaterBusy(): boolean {
    return (
        macDownloading ||
        macInstalling ||
        status.phase === 'downloading' ||
        status.phase === 'installing'
    )
}

const sameRelease = (left: MacRelease | null, right: MacRelease): boolean =>
    left?.version === right.version && left.url === right.url && left.sha512 === right.sha512

/** True when `release`, once downloaded, is no longer on its way to being ready. */
export function downloadLost(release: MacRelease): boolean {
    return (
        cacheChecks === 0 &&
        !macDownloading &&
        !macInstalling &&
        !sameRelease(readyRelease, release)
    )
}

/** Downloads `release` unless it is already on disk. True once it is ready to install. */
export async function downloadRemoteRelease(
    release: MacRelease,
    signal: AbortSignal
): Promise<boolean> {
    // A cache check still running could offer, or delete, the file.
    await macCacheCheck
    await macDownload
    if (sameRelease(readyRelease, release)) return true
    if (macDownloading || macInstalling || !sameRelease(macRelease, release)) return false
    const cached = await verifiedCachedDmg(release, getMacUpdatesDir(app.getPath('userData')))
    // The feed can move on while the file is verified.
    if (signal.aborted || macDownloading || macInstalling || !sameRelease(macRelease, release))
        return false
    if (cached) {
        macGeneration++
        markDownloaded(release)
        return true
    }
    activeUpdateOperation = 'download'
    setStatus({ phase: 'downloading', downloadPercent: null, error: null })
    macDownload = downloadMac(signal)
    await macDownload
    return sameRelease(readyRelease, release)
}

/** Installs exactly `release`, after `remote.mayContinue` agrees. */
export async function installRemoteRelease(
    release: MacRelease,
    remote: RemoteInstall
): Promise<InstallResult> {
    if (macInstalling || macDownloading || !sameRelease(macRelease, release)) return 'failed'
    return runInstall(release, remote)
}

export function holdRemoteRequest(hold: RemoteHold | null): void {
    remoteHold = hold
}

/** A check made for a remote request leaves a ready download ready. */
function failCheck<T>(err: T): void {
    if (runningCheck?.forRequest && readyRelease) failUpdate(err, 'check', 'downloaded')
    else failUpdate(err, 'check')
}

function failUpdate<T>(
    err: T,
    operation: UpdateOperation,
    phase: UpdateStatus['phase'] = 'error'
): void {
    const reason = err instanceof MacUpdateError ? err.reason : undefined
    const message = userFacingUpdateError(operation, reason)
    const detail = reason
        ? `${reason}: ${getErrorString(err)}`
        : process.platform === 'darwin'
          ? systemErrorCode(err)
          : getErrorString(err)
    log.error(`[updater] ${message}: ${detail}`)
    activeUpdateOperation = null
    setStatus(
        { phase, error: message, ...(phase === 'available' ? { downloadPercent: null } : {}) },
        operation
    )
}

function setStatus(
    patch: Partial<UpdateStatus>,
    cause?: UpdaterStatusCause,
    reportToPeers = true
): void {
    const prev = status
    status = { ...status, ...patch }
    if (reportToPeers) reportUpdaterStatus(status, cause)
    if (
        (!cause || cause === 'feed-result') &&
        status.phase === 'available' &&
        status.latestVersion &&
        status.latestVersion !== pendingDownloadedVersion &&
        (prev.phase !== 'available' || prev.latestVersion !== status.latestVersion)
    ) {
        notifyUpdateAvailable(status.latestVersion)
    }
    broadcastStatus()
}

function broadcastStatus(): void {
    for (const win of BrowserWindow.getAllWindows()) {
        if (!win.isDestroyed()) {
            win.webContents.send('update:status', status)
        }
    }
}

export function getUpdateStatus(): UpdateStatus {
    return status
}

const STARTUP_UPDATE_CHECK_DELAY_MS = 5000
const UPDATE_CHECK_INTERVAL_MS = 6 * 60 * 60 * 1000

function scheduleStartupUpdateCheck(): void {
    if (!app.isPackaged && !devMockUpdaterEnabled()) return

    setTimeout(() => {
        void checkForUpdates()
    }, STARTUP_UPDATE_CHECK_DELAY_MS)
}

let periodicCheckTimer: ReturnType<typeof setInterval> | null = null

function startPeriodicUpdateCheck(): void {
    if (!app.isPackaged && !devMockUpdaterEnabled()) return
    if (periodicCheckTimer) return

    periodicCheckTimer = setInterval(() => {
        // checkForUpdates owns the Mac install/download guards. Additionally,
        // background checks skip ready downloads and checks already in progress.
        if (['checking', 'downloading', 'downloaded'].includes(status.phase)) {
            return
        }
        void checkForUpdates()
    }, UPDATE_CHECK_INTERVAL_MS)
}

/**
 * Loads the pending-update marker. If it names the version we are already
 * running, the update was installed since it was written, so the marker is
 * stale and cleared. Otherwise it primes `pendingDownloadedVersion` so the
 * next `update-available` for that version re-arms the cached download.
 */
function loadPendingDownloadedVersion(): void {
    const marker = readPendingUpdateVersion()
    pendingDownloadedVersion = marker === pkg.version ? null : marker
    if (marker === pkg.version) clearPendingUpdate()
}

export function initializeUpdater(): void {
    // Read a prior outcome before connector startup can publish our first record.
    if (macUpdateEnabled()) {
        try {
            const dataDir = app.getPath('userData')
            const first = startupRead(dataDir)
            // Recovery rereads it, and startup carries on.
            if (first instanceof Promise) reportMacUpdateUnreadable(true)
            else if (first) reportMacUpdateEnd(first, keptRequest(dataDir, first.id)?.requestId)
        } catch {
            // Display only.
            reportMacUpdateUnreadable(true)
        }
    }
    if (devMockUpdaterEnabled()) {
        // The mock writes no disk image, so on macOS there is nothing to resume.
        if (process.platform !== 'darwin') loadPendingDownloadedVersion()
        initializeDevMockUpdater(setStatus, pendingDownloadedVersion)
        scheduleStartupUpdateCheck()
        startPeriodicUpdateCheck()
        return
    }
    if (!app.isPackaged) return

    loadPendingDownloadedVersion()
    if (process.platform === 'darwin') {
        try {
            cleanOldMacDmgs(getMacUpdatesDir(app.getPath('userData')), pendingDownloadedVersion)
        } catch (err) {
            log.warn(`[updater] Could not clean old downloads: ${systemErrorCode(err)}`)
        }
    }

    autoUpdater.logger = log
    autoUpdater.autoDownload = false
    autoUpdater.autoInstallOnAppQuit = false

    if (process.platform === 'darwin' && __PAIR_UPDATE_BASE_URL__ !== DEFAULT_UPDATE_BASE_URL) {
        autoUpdater.setFeedURL({ provider: 'generic', url: __PAIR_UPDATE_BASE_URL__ })
    } else {
        autoUpdater.setFeedURL({
            provider: 'github',
            owner: 'JaredP94',
            repo: 'Personal-AI-Router'
        })
    }

    autoUpdater.on('checking-for-update', () => {
        if (ignoreCheckEvent()) return
        macGeneration++
        setStatus({ phase: 'checking', error: null })
    })
    autoUpdater.on('update-available', info => {
        if (ignoreCheckEvent()) return
        macGeneration++
        activeUpdateOperation = null
        feedCount++
        feedVersion = info.version
        if (process.platform === 'darwin') {
            onMacUpdateAvailable(info)
            return
        }
        setStatus(
            {
                phase: 'available',
                latestVersion: info.version,
                downloadPercent: null,
                error: null
            },
            'feed-result'
        )
        if (pendingDownloadedVersion === info.version) {
            void downloadUpdate()
        }
    })
    autoUpdater.on('update-not-available', info => {
        if (ignoreCheckEvent()) return
        macGeneration++
        feedCount++
        feedVersion = info.version
        macRelease = null
        readyRelease = null
        activeUpdateOperation = null
        setStatus(
            {
                phase: 'not-available',
                latestVersion: info.version,
                downloadPercent: null,
                error: null
            },
            'feed-result'
        )
    })
    autoUpdater.on('download-progress', progress => {
        if (macInstalling) return
        setStatus({
            phase: 'downloading',
            downloadPercent: progress.percent
        })
    })
    autoUpdater.on('update-downloaded', info => {
        if (macInstalling) return
        activeUpdateOperation = null
        pendingDownloadedVersion = info.version
        writePendingUpdateVersion(info.version)
        setStatus({
            phase: 'downloaded',
            latestVersion: info.version,
            downloadPercent: 100,
            error: null
        })
    })
    autoUpdater.on('error', err => {
        if (ignoreCheckEvent()) return
        macGeneration++
        const operation = activeUpdateOperation ?? 'check'
        if (operation === 'check') failCheck(err)
        else failUpdate(err, operation)
    })

    scheduleStartupUpdateCheck()
    startPeriodicUpdateCheck()
}

export async function checkForUpdates(): Promise<void> {
    if (devMockUpdaterEnabled()) {
        await devMockCheckForUpdates(setStatus, pendingDownloadedVersion)
        return
    }
    if (!app.isPackaged || macInstalling || macDownloading || macCheck) return
    if (process.platform === 'darwin') macCheck = { overtaken: false }
    let finished = (): void => {}
    runningCheck = {
        done: new Promise<void>(resolve => {
            finished = resolve
        }),
        feedCountBefore: feedCount,
        forRequest: false
    }
    activeUpdateOperation = 'check'
    try {
        await autoUpdater.checkForUpdates()
        if (!ignoreCheckEvent()) activeUpdateOperation = null
    } catch (err) {
        if (!ignoreCheckEvent()) failCheck(err)
    } finally {
        macCheck = null
        runningCheck = null
        finished()
    }
}

export async function downloadUpdate(): Promise<void> {
    if (devMockUpdaterEnabled()) {
        await devMockDownloadUpdate(setStatus)
        return
    }
    if (!app.isPackaged) return
    // Re-entrancy guard: a second click while a download is in flight is a no-op.
    if (status.phase === 'downloading' || macDownloading || macInstalling) return
    if (process.platform === 'darwin' && !macRelease) return
    activeUpdateOperation = 'download'
    // Emit the downloading state immediately so the UI gives deterministic
    // feedback before electron-updater's first download-progress event.
    setStatus({ phase: 'downloading', downloadPercent: null, error: null })
    if (process.platform === 'darwin') {
        macDownload = downloadMac()
        await macDownload
        return
    }
    try {
        await autoUpdater.downloadUpdate()
        activeUpdateOperation = null
    } catch (err) {
        failUpdate(err, 'download')
    }
}

export async function quitAndInstallUpdate(): Promise<void> {
    if (devMockUpdaterEnabled()) {
        devMockQuitAndInstall()
        return
    }
    if (!app.isPackaged) return
    if (process.platform === 'darwin') {
        await installMac()
        return
    }
    activeUpdateOperation = 'install'
    try {
        reportInstallAttempt()
        await destroyConnector({ force: true })
        autoUpdater.quitAndInstall()
        activeUpdateOperation = null
    } catch (err) {
        failUpdate(err, 'install')
    }
}
