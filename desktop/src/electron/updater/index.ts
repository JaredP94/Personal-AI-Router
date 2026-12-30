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
import { installMacUpdate } from '@/electron/updater/mac-install'
import {
    reportInstallAttempt,
    reportMacUpdateEnd,
    reportUpdaterStatus,
    type UpdaterStatusCause
} from '@/electron/updater/app-info'
import { macUpdateEnabled, readUpdateRecord } from '@/electron/updater/mac-update-files'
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
        macCacheCheck = macCacheCheck
            .then(() => offerCachedMacDownload(next, generation))
            .catch(err => log.warn(`[updater] Cache check failed: ${systemErrorCode(err)}`))
    }
}

async function downloadMac(): Promise<void> {
    const release = macRelease
    if (!release) return
    macDownloading = true
    if (macCheck) macCheck.overtaken = true
    macGeneration++
    try {
        await checkMacLocation(macStageHost())
        // A cache check still running could delete the file we are about to write.
        await macCacheCheck
        await downloadMacRelease(release, getMacUpdatesDir(app.getPath('userData')), percent => {
            setStatus({ phase: 'downloading', downloadPercent: percent })
        })
        activeUpdateOperation = null
        writePendingUpdateVersion(release.version)
        pendingDownloadedVersion = release.version
        readyRelease = release
        setStatus({
            phase: 'downloaded',
            latestVersion: release.version,
            downloadPercent: 100,
            error: null
        })
    } catch (err) {
        failUpdate(err, 'download', 'available')
    } finally {
        macDownloading = false
    }
}

async function installMac(): Promise<void> {
    const release = readyRelease
    if (!release || macInstalling || status.phase !== 'downloaded') return
    macInstalling = true
    macGeneration++
    activeUpdateOperation = 'install'
    try {
        setStatus({ phase: 'installing', error: null })
        await installMacUpdate(release)
        activeUpdateOperation = null
    } catch (err) {
        macInstalling = false
        const lostDownload = err instanceof MacUpdateError && err.reason === 'checksum'
        if (lostDownload) forgetDownload()
        failUpdate(err, 'install', lostDownload ? 'available' : 'downloaded')
    }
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

function setStatus(patch: Partial<UpdateStatus>, cause?: UpdaterStatusCause): void {
    const prev = status
    status = { ...status, ...patch }
    reportUpdaterStatus(status, cause)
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
            const record = readUpdateRecord(app.getPath('userData'))
            if (record) reportMacUpdateEnd(record)
        } catch {
            // Display only: an unreadable record must not affect recovery or startup.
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
        failUpdate(err, operation)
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
    activeUpdateOperation = 'check'
    try {
        await autoUpdater.checkForUpdates()
        if (!ignoreCheckEvent()) activeUpdateOperation = null
    } catch (err) {
        if (!ignoreCheckEvent()) failUpdate(err, 'check')
    } finally {
        macCheck = null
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
        await downloadMac()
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
