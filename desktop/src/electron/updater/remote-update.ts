// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { app } from 'electron'
import log from 'electron-log'
import pkg from '@/../package.json'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import {
    type InstallResult,
    currentRelease,
    downloadLost,
    downloadRemoteRelease,
    freshLatestVersion,
    holdRemoteRequest,
    installRemoteRelease,
    updaterBusy
} from '@/electron/updater'
import { reportRemoteAttempt } from '@/electron/updater/app-info'
import type { MacRelease } from '@/electron/updater/mac-download'
import {
    canAcceptRemoteUpdates,
    cleanRequesterName,
    readUpdateRecord,
    updateEnded
} from '@/electron/updater/mac-update-files'
import { showOverviewMessage } from '@/electron/window'
import type { AppUpdateStep, AppUpdateStepReason } from '@/shared/types/app-info'
import { compareAppVersions, isAppVersion } from '@/shared/utils/app-version-state'

export interface RemoteUpdateRequest {
    requestId: string
    version: string
    requestedBy: string
    local: boolean
}

type Refusal =
    | 'disabled'
    | 'already-current'
    | 'not-latest'
    | 'undone-before'
    | 'updating'
    | 'unsupported'
    | 'check-failed'
    | 'unavailable'

interface Gate {
    allowed: boolean
    busy: boolean
}

interface Attempt {
    requestId: string
    requestedBy: string
    release: MacRelease | null
    /** Over: failed, or the app is quitting. */
    ended: boolean
    /** The installation is handed over; no more questions. */
    committed: boolean
    staging: boolean
    readyAt: number | null
    idleSince: number | null
    timer: ReturnType<typeof setTimeout> | undefined
    /** Keeps gate questions one at a time. */
    asking: Promise<Gate>
    download: AbortController
}

const ANSWER_WITHIN_MS = 14_000
const GATE_INTERVAL_MS = 2_000
const IDLE_MS = 10_000
const WAIT_MS = 30 * 60_000

/** The one live request. */
let attempt: Attempt | null = null

export function initializeRemoteUpdates(): void {
    getModularSupervisor().setUpdateRequestHandler(request => {
        void handleRemoteUpdateRequest(request)
    })
}

/** The app is quitting: end timers and the download without reporting a failure. */
export function stopRemoteUpdates(): void {
    if (attempt) close(attempt)
}

export async function handleRemoteUpdateRequest(request: RemoteUpdateRequest): Promise<void> {
    const mine: Attempt = {
        requestId: request.requestId,
        requestedBy: request.local
            ? ''
            : cleanRequesterName(request.requestedBy) || 'Another computer',
        release: null,
        ended: false,
        committed: false,
        staging: false,
        readyAt: null,
        idleSince: null,
        timer: undefined,
        asking: Promise.resolve({ allowed: true, busy: true }),
        download: new AbortController()
    }
    let refusal: Refusal | null
    try {
        refusal = await decide(request, mine)
    } catch {
        refusal = 'unavailable'
    }
    if (refusal && attempt === mine) attempt = null
    log.info(
        `[updater] Remote update ${request.requestId} to ${isAppVersion(request.version) ? request.version : '?'}: ${refusal ?? 'accepted'}`
    )
    // Held before the reply, which can take seconds: a local install must see it.
    if (!refusal && attempt === mine) hold(mine)
    try {
        await getModularSupervisor().replyToUpdateRequest({
            requestId: request.requestId,
            accepted: !refusal,
            ...(refusal ? { reason: refusal } : {})
        })
    } catch {
        log.warn(`[updater] Could not answer remote update ${request.requestId}`)
        if (attempt === mine && !mine.committed) close(mine)
        return
    }
    if (!refusal && attempt === mine && !mine.committed) void run(mine)
}

/** Claims `attempt` for `mine` when nothing else stands in the way. */
async function decide(request: RemoteUpdateRequest, mine: Attempt): Promise<Refusal | null> {
    const deadline = performance.now() + ANSWER_WITHIN_MS
    if (!canAcceptRemoteUpdates()) return 'unsupported'
    if (!request.local && !(await getModularSupervisor().remoteUpdatesAllowed())) return 'disabled'
    let record: ReturnType<typeof readUpdateRecord>
    try {
        record = readUpdateRecord(app.getPath('userData'))
    } catch {
        return 'updating'
    }
    if (record && !updateEnded(record)) return 'updating'
    if (attempt || updaterBusy()) return 'updating'
    // Claimed before the next await, so that a second request sees it.
    attempt = mine
    if (!isAppVersion(request.version)) return 'not-latest'
    if (compareAppVersions(request.version, pkg.version) <= 0)
        return record?.step === 'needs-attention' && record.toVersion === pkg.version
            ? 'undone-before'
            : 'already-current'
    if (
        record &&
        (record.step === 'undone' || record.step === 'needs-attention') &&
        record.toVersion === request.version
    )
        return 'undone-before'
    const latest = await freshLatestVersion(Math.max(0, deadline - performance.now()))
    if (latest === null) return 'check-failed'
    if (latest !== request.version) return 'not-latest'
    mine.release = currentRelease()
    return mine.release?.version === request.version ? null : 'check-failed'
}

async function run(mine: Attempt): Promise<void> {
    const { release, requestId, requestedBy } = mine
    if (!release) return
    try {
        report(mine, 'downloading')
        if (requestedBy) {
            showOverviewMessage({
                id: `app-update-request:${requestId}`,
                kind: 'update',
                title: 'Application update',
                body: `${requestedBy} asked this Mac to update PAIR to ${release.version}. PAIR restarts when running jobs finish.`
            })
        }
        void poll(mine)
        const ready = await downloadRemoteRelease(release, mine.download.signal)
        if (mine.ended || mine.committed) return
        if (!ready) {
            fail(mine)
            return
        }
        mine.readyAt = performance.now()
        report(mine, 'waiting')
    } catch {
        fail(mine)
    }
}

function hold(mine: Attempt): void {
    holdRemoteRequest({
        requestId: mine.requestId,
        requestedBy: mine.requestedBy,
        onLocalInstall: result => takeOver(mine, result)
    })
}

/** Asks the gate every two seconds, from the acceptance to the handoff. */
async function poll(mine: Attempt): Promise<void> {
    const askedAt = performance.now()
    const gate = await ask(mine)
    if (mine.ended || mine.committed) return
    if (!gate.allowed) {
        fail(mine, 'stopped')
        return
    }
    if (gate.busy) mine.idleSince = null
    else mine.idleSince ??= performance.now()
    evaluate(mine)
    if (mine.ended || mine.committed) return
    const elapsed = performance.now() - askedAt
    mine.timer = setTimeout(() => void poll(mine), Math.max(0, GATE_INTERVAL_MS - elapsed))
}

function evaluate(mine: Attempt): void {
    const { release, readyAt, staging } = mine
    if (!release) return
    if (staging) {
        idleQualified(mine)
        return
    }
    const offered = currentRelease()
    if (
        offered?.version !== release.version ||
        offered.url !== release.url ||
        offered.sha512 !== release.sha512
    ) {
        fail(mine)
        return
    }
    if (readyAt === null) return
    if (downloadLost(release)) {
        fail(mine)
        return
    }
    if (idleQualified(mine)) void install(mine, release)
}

/** Qualify by the deadline, even if staging finishes later. Any sampled job resets this. */
function idleQualified(mine: Attempt): boolean {
    const { readyAt, idleSince } = mine
    if (readyAt === null) return false
    const now = performance.now()
    const deadline = readyAt + WAIT_MS
    if (idleSince !== null && idleSince + IDLE_MS <= Math.min(now, deadline)) return true
    if (now >= deadline) fail(mine, 'busy')
    return false
}

async function install(mine: Attempt, release: MacRelease): Promise<void> {
    mine.staging = true
    let result: InstallResult
    try {
        result = await installRemoteRelease(release, {
            requestId: mine.requestId,
            requestedBy: mine.requestedBy,
            mayContinue: () => mayContinue(mine)
        })
    } catch {
        result = 'failed'
    }
    mine.staging = false
    if (result === 'failed') fail(mine)
}

async function mayContinue(mine: Attempt): Promise<boolean> {
    if (mine.ended) return false
    const gate = await ask(mine)
    if (mine.ended) return false
    if (!gate.allowed) {
        fail(mine, 'stopped')
        return false
    }
    if (gate.busy) mine.idleSince = null
    else mine.idleSince ??= performance.now()
    if (!idleQualified(mine)) return false
    commit(mine)
    report(mine, 'installing')
    return true
}

function takeOver(mine: Attempt, result: Promise<InstallResult>): void {
    commit(mine)
    holdRemoteRequest(null)
    report(mine, 'installing')
    void result.then(outcome => {
        if (outcome !== 'handed-off') fail(mine)
    })
}

function commit(mine: Attempt): void {
    mine.committed = true
    clearTimeout(mine.timer)
}

/** A gate that cannot be read counts as not allowed. */
function ask(mine: Attempt): Promise<Gate> {
    mine.asking = mine.asking.then(async () => {
        try {
            const result = await getModularSupervisor().readUpdateGate(mine.requestId)
            if (result && typeof result === 'object' && !Array.isArray(result)) {
                const { allowed, busy } = result
                if (typeof allowed === 'boolean' && typeof busy === 'boolean')
                    return { allowed, busy }
            }
        } catch {
            // Unreadable, below.
        }
        return { allowed: false, busy: true }
    })
    return mine.asking
}

function report(mine: Attempt, step: AppUpdateStep, reason?: AppUpdateStepReason): void {
    reportRemoteAttempt({ requestId: mine.requestId, step, ...(reason ? { reason } : {}) })
}

function close(mine: Attempt): void {
    mine.ended = true
    clearTimeout(mine.timer)
    mine.download.abort()
    holdRemoteRequest(null)
    if (attempt === mine) attempt = null
}

function fail(mine: Attempt, reason?: AppUpdateStepReason): void {
    if (mine.ended) return
    close(mine)
    log.warn(
        `[updater] Remote update ${mine.requestId} failed at ${mine.readyAt === null ? 'download' : 'installation'}${reason ? `: ${reason}` : ''}`
    )
    report(mine, 'failed', reason)
}
