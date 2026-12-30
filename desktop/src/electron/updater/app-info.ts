// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import log from 'electron-log'
import pkg from '@/../package.json'
import type { AppUpdateStep, NodeAppInfo } from '@/shared/types/app-info'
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
const listeners = new Set<(info: NodeAppInfo) => void>()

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
    const updateStep: AppUpdateStep | undefined = activeStep ?? (failed ? 'failed' : undefined)
    const next = {
        version: pkg.version,
        ...(latestVersion ? { latestVersion } : {}),
        ...(updateStep ? { updateStep } : {})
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
}

/** Windows and Linux retry without an installing phase. */
export function reportInstallAttempt(): void {
    clearFailure()
    publish()
}

/** A failed helper may already have restored the previous application. */
export function reportMacUpdateEnd(record: MacUpdateRecord): void {
    if (
        !updateEnded(record) ||
        record.step === 'confirmed' ||
        record.id === observedFailureId ||
        !isAppVersion(pkg.version) ||
        !isAppVersion(record.toVersion) ||
        compareAppVersions(record.toVersion, pkg.version) <= 0
    )
        return

    observedFailureId = record.id
    recoveredTarget = record.toVersion
    failed = true
    publish()
}
