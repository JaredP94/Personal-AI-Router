// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import log from 'electron-log'
import pkg from '@/../package.json'
import type { AppUpdateStep, AppUpdateStepReason, NodeAppInfo } from '@/shared/types/app-info'
import type { UpdateStatus } from '@/shared/types/update'
import { compareAppVersions, isAppVersion, sameAppInfo } from '@/shared/utils/app-version-state'
import { type MacUpdateRecord, updateEnded } from './mac-update-files'
import type { UpdateOperation } from './update-error-message'

export type UpdaterStatusCause = UpdateOperation | 'feed-result'

let info: NodeAppInfo = { version: pkg.version }
let statusLatest: string | undefined
let hasFeedResult = false
let activeStep: 'downloading' | 'installing' | undefined
let failed = false
let recoveredTarget: string | undefined
let observedFailureId: string | undefined
let remoteUpdates = false
/** After a restart, the update whose record is not confirmed yet. */
let unconfirmed: { id: string; requestId?: string } | undefined
/** The request whose update is confirmed for this version. It stays for later records. */
let confirmedRequest: string | undefined
/** An update this run stopped following without seeing it end. */
let gaveUp: { id: string; requestId?: string; showing: boolean } | undefined
let confirmedId: string | undefined
/** The latest remote request's step; `failed` stays until another step starts. */
let remote: RemoteAttemptReport | null = null
const listeners = new Set<(info: NodeAppInfo) => void>()

interface RemoteAttemptReport {
    requestId: string
    step: AppUpdateStep
    reason?: AppUpdateStepReason
}

export function setRemoteUpdatesAllowed(allowed: boolean): void {
    remoteUpdates = allowed
    publish()
}

export function reportRemoteAttempt(report: RemoteAttemptReport | null): void {
    if (report && report.step !== 'failed') clearFailure()
    remote = report
    publish()
}

export function reportMacUpdateGaveUp(id: string, requestId?: string): void {
    // Recovery repeats this every second; a cleared failure stays cleared.
    if (gaveUp?.id === id) return
    unconfirmed = undefined
    gaveUp = { id, requestId, showing: true }
    publish()
}

/** A record that exists but can't be read may still be an update under way. */
export function reportMacUpdateUnreadable(unreadable: boolean): void {
    if (process.arch !== 'arm64') return
    if (unreadable) {
        confirmedRequest = undefined
        unconfirmed = { id: '' }
    } else if (unconfirmed?.id === '') unconfirmed = undefined
    publish()
}

function currentStep(): Pick<NodeAppInfo, 'updateStep' | 'requestId' | 'stepReason'> {
    if (unconfirmed) {
        const { requestId } = unconfirmed
        return { updateStep: 'installing', ...(requestId ? { requestId } : {}) }
    }
    if (remote && remote.step !== 'failed')
        return { updateStep: remote.step, requestId: remote.requestId }
    if (activeStep) return { updateStep: activeStep }
    if (remote)
        return {
            updateStep: 'failed',
            requestId: remote.requestId,
            ...(remote.reason ? { stepReason: remote.reason } : {})
        }
    if (gaveUp?.showing) {
        const { requestId } = gaveUp
        return { updateStep: 'failed', ...(requestId ? { requestId } : {}) }
    }
    if (failed) return { updateStep: 'failed' }
    return confirmedRequest ? { requestId: confirmedRequest } : {}
}

export function currentAppInfo(): NodeAppInfo {
    return info
}

export function onAppInfoChanged(listener: (info: NodeAppInfo) => void): () => void {
    listeners.add(listener)
    return () => {
        listeners.delete(listener)
    }
}

function publish(): void {
    const latestVersion =
        !hasFeedResult &&
        recoveredTarget &&
        (!statusLatest || compareAppVersions(recoveredTarget, statusLatest) > 0)
            ? recoveredTarget
            : statusLatest
    const next: NodeAppInfo = {
        version: pkg.version,
        ...(latestVersion ? { latestVersion } : {}),
        ...currentStep(),
        ...(remoteUpdates ? { remoteUpdates } : {})
    }
    if (sameAppInfo(info, next)) return
    info = next
    for (const listener of listeners) {
        try {
            listener(next)
        } catch {
            log.warn('[updater] App info listener failed')
        }
    }
}

export function reportUpdaterStatus(status: UpdateStatus, cause?: UpdaterStatusCause): void {
    // Only an accepted feed event supersedes recovery's version evidence, not
    // checking, a failed check, or a pending/cached download.
    if (cause === 'feed-result') hasFeedResult = true
    if (cause !== 'check') {
        statusLatest =
            status.latestVersion && isAppVersion(status.latestVersion)
                ? status.latestVersion
                : undefined
    }
    const step =
        status.phase === 'downloading' || status.phase === 'installing' ? status.phase : undefined
    if (step && step !== activeStep) clearFailure()
    activeStep = step
    if (cause === 'download' || cause === 'install') failed = true
    publish()
}

function clearFailure(): void {
    failed = false
    recoveredTarget = undefined
    if (gaveUp) gaveUp.showing = false
    if (remote?.step === 'failed') remote = null
}

/** Windows and Linux retry without an installing phase. */
export function reportInstallAttempt(): void {
    clearFailure()
    publish()
}

/**
 * Called after a restart with the helper's record. A failed helper may already
 * have restored the previous application.
 */
export function reportMacUpdateEnd(record: MacUpdateRecord, requestId?: string): void {
    const running =
        process.arch === 'arm64' && record.step === 'confirmed' && record.toVersion === pkg.version
    confirmedRequest = running ? requestId : undefined
    // Once per update: a local failure before this is moot, a later one is not.
    if (running && record.id !== confirmedId) {
        confirmedId = record.id
        failed = false
    }
    if (!updateEnded(record)) {
        if (process.arch !== 'arm64' || record.id === gaveUp?.id) return
        unconfirmed = { id: record.id, requestId }
        publish()
        return
    }
    unconfirmed = undefined
    if (record.step === 'confirmed' && record.id === gaveUp?.id) gaveUp.showing = false
    const order =
        isAppVersion(pkg.version) && isAppVersion(record.toVersion)
            ? compareAppVersions(record.toVersion, pkg.version)
            : undefined
    const newer = order !== undefined && order > 0
    if (
        record.step !== 'confirmed' &&
        record.id !== observedFailureId &&
        (newer ||
            (process.arch === 'arm64' && order === 0 && record.step === 'needs-attention') ||
            (requestId !== undefined && order !== undefined && order >= 0))
    ) {
        observedFailureId = record.id
        if (newer) recoveredTarget = record.toVersion
        failed = true
        if (requestId) remote = { requestId, step: 'failed' }
    }
    publish()
}
