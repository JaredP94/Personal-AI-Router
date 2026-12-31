// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { execFileSync } from 'child_process'
import fs from 'fs'
import path from 'path'
import { app } from 'electron'
import log from 'electron-log'
import { overviewHasMounted, showOverviewMessage } from '@/electron/window'
import { workersReady } from '@/electron/updater/mac-install'
import {
    reportMacUpdateEnd,
    reportMacUpdateGaveUp,
    reportMacUpdateUnreadable
} from '@/electron/updater/app-info'
import {
    type MacUpdateRecord,
    type UpdateRequest,
    INSTALLED_APP,
    helperPath,
    macUpdateEnabled,
    markerMatches,
    matchingMarkerTime,
    readUpdateRecord,
    readUpdateRequest,
    requireSafeUpdateDir,
    spawnUpdateHelper,
    updateConfirmable,
    updateEnded,
    writeUpdateMarker
} from '@/electron/updater/mac-update-files'
import type { WorkerStatus } from '@/shared/types/workers'
import { APP_EXECUTABLE_NAME } from '@/shared/constants/app'

export type StartupAction = 'continue' | 'exit'
const CONFIRM_WAIT_MS = 120_000
const OUTCOME_WAIT_MS = 300_000
const HELPER_PROBE_TIMEOUT_MS = 2_000
const RECENT_ACTIVITY_MS = 600_000
const NEEDS_ATTENTION =
    "An update didn't finish. The previous app and settings backup may still be available. See “Restoring PAIR by hand” in Known issues before moving any files."
const resumed = new Set<string>()
const attention = new Set<string>()
const queued = new Set<string>()
const following = new Set<string>()
type StartupRead = MacUpdateRecord | null | Promise<MacUpdateRecord | null | undefined>
/** One startup read per data directory, so that every caller sees the same record. */
const startupReads = new Map<string, StartupRead>()
/** Who asked for a record, once read: a later failed read must not forget it. */
const requests = new Map<string, UpdateRequest>()
const keyFor = (dir: string, id: string): string => path.join(dir, id)
const recoveryEnabled = (): boolean => macUpdateEnabled() && process.arch === 'arm64'

function readRecord(dataDir: string): MacUpdateRecord | null {
    try {
        return readUpdateRecord(dataDir)
    } catch {
        return null
    }
}

const escapeERE = (value: string): string => value.replace(/[\\.^$*+?()[\]{}|]/g, '\\$&')

type HelperStatus = 'alive' | 'none' | 'unknown'

function liveHelper(dataDir: string): HelperStatus {
    const uid = process.getuid?.()
    if (uid === undefined) return 'unknown'
    // Same exact argv and real/effective user check as the uninstaller.
    const pattern = `^${escapeERE(helperPath(dataDir))} (run|resume) --data-dir ${escapeERE(dataDir)}$`
    try {
        const output = execFileSync(
            '/usr/bin/pgrep',
            ['-U', String(uid), '-u', String(uid), '-f', pattern],
            {
                encoding: 'utf8',
                timeout: HELPER_PROBE_TIMEOUT_MS,
                killSignal: 'SIGKILL',
                stdio: ['ignore', 'pipe', 'ignore']
            }
        )
        return output.trim() === '' ? 'unknown' : 'alive'
    } catch (err) {
        return err instanceof Error && 'status' in err && err.status === 1 ? 'none' : 'unknown'
    }
}

function isRecent(mtimeMs: number, now: number): boolean {
    const age = now - mtimeMs
    return age >= -RECENT_ACTIVITY_MS && age < RECENT_ACTIVITY_MS
}

function recordMayBeActive(dataDir: string, now: number): boolean {
    try {
        const directory = requireSafeUpdateDir(dataDir)
        const record = fs.lstatSync(path.join(directory, 'record.json'))
        return !record.isFile() || isRecent(record.mtimeMs, now)
    } catch {
        // We just read a record. Let the next launch decide with a fresh read.
        return true
    }
}

function resume(dataDir: string): boolean {
    try {
        const child = spawnUpdateHelper(dataDir, 'resume')
        child.on('error', () => log.warn('[updater] Could not start update recovery'))
        // Node supplies pid only when the underlying spawn succeeded. Startup
        // must make this decision synchronously, before touching PAIR settings.
        if (child.pid === undefined) return false
        child.unref()
        return true
    } catch {
        return false
    }
}

/** Gives a record that awaits confirmation its one helper resume. */
function resumeConfirmable(dataDir: string, record: MacUpdateRecord): void {
    const key = keyFor(dataDir, record.id)
    if (!recoveryEnabled() || !updateConfirmable(record) || resumed.has(key)) return
    resumed.add(key)
    resume(dataDir)
}

/** Called by the single-instance lock owner before initializing or migrating settings. */
export function handleUnfinishedUpdate(dataDir: string, _runningVersion: string): StartupAction {
    if (!recoveryEnabled()) return 'continue'
    const record = readRecord(dataDir)
    if (!record || updateEnded(record)) return 'continue'
    const key = keyFor(dataDir, record.id)
    if (updateConfirmable(record)) {
        resumeConfirmable(dataDir, record)
        return 'continue'
    }
    const firstProbe = liveHelper(dataDir)
    const helper = firstProbe === 'unknown' ? liveHelper(dataDir) : firstProbe
    if (helper === 'alive') return 'exit'
    const handoff = matchingMarkerTime(dataDir, 'handoff.json', record.id)
    if (helper === 'unknown') {
        const now = Date.now()
        // A resume can start work without touching an old record again.
        if (
            handoff === 'unreadable' ||
            (handoff !== null && isRecent(handoff, now)) ||
            recordMayBeActive(dataDir, now)
        )
            return 'exit'
    }
    if (typeof handoff !== 'number') {
        try {
            writeUpdateMarker(dataDir, 'handoff.json', { id: record.id })
            if (resume(dataDir)) return 'exit'
        } catch {
            // Don't exit if we couldn't durably record the one handoff attempt.
        }
    }
    attention.add(key)
    return 'continue'
}

const pause = (ms: number): Promise<void> => new Promise(resolve => setTimeout(resolve, ms))

/** Rereads an unreadable record once a second. Undefined means it never read. */
async function rereadRecord(
    dataDir: string,
    deadline: number
): Promise<MacUpdateRecord | null | undefined> {
    for (;;) {
        const remaining = deadline - performance.now()
        if (remaining <= 0) return undefined
        await pause(Math.min(1_000, remaining))
        try {
            const record = readUpdateRecord(dataDir)
            if (record) resumeConfirmable(dataDir, record)
            return record
        } catch {
            // Still unreadable.
        }
    }
}

/**
 * A promise means the record was unreadable. A record that reads here or later
 * gets the helper resume that startup would have given it.
 */
export function startupRead(dataDir: string): StartupRead {
    let first = startupReads.get(dataDir)
    if (first !== undefined) return first
    try {
        first = readUpdateRecord(dataDir)
        if (first) resumeConfirmable(dataDir, first)
    } catch {
        first = rereadRecord(dataDir, performance.now() + OUTCOME_WAIT_MS)
    }
    startupReads.set(dataDir, first)
    return first
}

export function keptRequest(dataDir: string, id: string): UpdateRequest | null {
    const key = keyFor(dataDir, id)
    const request = requests.get(key) ?? readUpdateRequest(dataDir, id)
    if (request) requests.set(key, request)
    return request
}

/** Start once initial connector startup settles. The reader supplies only connected snapshots. */
export async function confirmUpdateWhenHealthy(
    readWorkers: () => Promise<WorkerStatus[]>
): Promise<void> {
    if (
        !recoveryEnabled() ||
        process.execPath !== `${INSTALLED_APP}/Contents/MacOS/${APP_EXECUTABLE_NAME}`
    )
        return
    const dataDir = app.getPath('userData')
    const version = app.getVersion()
    const initial = await startupRead(dataDir)
    if (!initial || !updateConfirmable(initial) || initial.toVersion !== version) return
    const { id } = initial
    if (markerMatches(dataDir, 'confirmed.json', id, version)) return
    const stillConfirmable = (record: MacUpdateRecord | null): record is MacUpdateRecord =>
        record?.id === id && updateConfirmable(record) && record.toVersion === version
    const deadline = performance.now() + CONFIRM_WAIT_MS
    let record = initial
    while (performance.now() < deadline) {
        try {
            if (workersReady(record.requiredWorkers, await readWorkers()) && overviewHasMounted()) {
                const current = readRecord(dataDir)
                if (
                    performance.now() < deadline &&
                    stillConfirmable(current) &&
                    current.requiredWorkers.every(
                        (name, index) => name === record.requiredWorkers[index]
                    ) &&
                    current.requiredWorkers.length === record.requiredWorkers.length
                ) {
                    writeUpdateMarker(dataDir, 'confirmed.json', { id, version })
                    return
                }
            }
        } catch {
            // A failing worker read or marker write never counts as confirmation.
        }
        const current = readRecord(dataDir)
        if (!stillConfirmable(current)) return
        record = current
        const remaining = deadline - performance.now()
        if (remaining <= 0) return
        await pause(Math.min(2_000, remaining))
        const next = readRecord(dataDir)
        if (!stillConfirmable(next)) return
        record = next
    }
}

function outcome(record: MacUpdateRecord): string {
    switch (record.step) {
        case 'confirmed':
            return `PAIR was updated to ${record.toVersion}.`
        case 'undone':
            return `PAIR ${record.toVersion} didn't start correctly, so the previous version and its settings were restored. If you just changed paired nodes, check them.`
        case 'aborted':
            return record.reason === 'did-not-quit'
                ? "PAIR didn't quit in time, so it wasn't updated."
                : "The update was interrupted. PAIR wasn't changed."
        default:
            return NEEDS_ATTENTION
    }
}

export function reportUpdateOutcome(): void {
    if (!recoveryEnabled()) return
    const dir = app.getPath('userData')
    const follow = (record: MacUpdateRecord | null): void => {
        if (record) followUpdate(dir, record, performance.now() + OUTCOME_WAIT_MS)
        else reportMacUpdateUnreadable(false)
    }
    const first = startupRead(dir)
    if (!(first instanceof Promise)) return follow(first)
    // Publish before the connector sends this computer's first record.
    reportMacUpdateUnreadable(true)
    void first.then(record => {
        if (record === undefined) reportMacUpdateGaveUp('')
        else follow(record)
    })
}

function followUpdate(dir: string, initial: MacUpdateRecord, deadline: number): void {
    const { id } = initial
    const key = keyFor(dir, id)
    if (following.has(key)) return
    following.add(key)
    const acknowledged = (unfinished: boolean): boolean =>
        markerMatches(dir, 'acknowledged.json', id, undefined, unfinished)
    const notify = (body: string, unfinished: boolean): void => {
        const messageId = `app-update:${id}${unfinished ? ':unfinished' : ''}`
        const notice = path.join(dir, messageId)
        if (queued.has(notice) || acknowledged(false) || (unfinished && acknowledged(true))) return
        queued.add(notice)
        showOverviewMessage(
            { id: messageId, kind: 'update', title: 'Application update', body },
            () => {
                if (unfinished && acknowledged(false)) return
                try {
                    writeUpdateMarker(
                        dir,
                        'acknowledged.json',
                        unfinished ? { id, unfinished: true } : { id }
                    )
                } catch {
                    log.warn('[updater] Could not save the update outcome acknowledgment')
                }
            }
        )
    }
    const follow = (record: MacUpdateRecord | null): void => {
        const remaining = deadline - performance.now()
        // Acknowledgment hides the notice; it doesn't change the update result.
        const request = keptRequest(dir, id)
        if (record?.id === id) reportMacUpdateEnd(record, request?.requestId)
        if (acknowledged(false) || (record && record.id !== id)) {
            following.delete(key)
        } else if (record && updateEnded(record)) {
            following.delete(key)
            const who = request?.requestedBy
            notify(
                who ? `${outcome(record)} ${who} asked for this update.` : outcome(record),
                false
            )
        } else {
            if (attention.has(key) || remaining <= 0) {
                reportMacUpdateGaveUp(id, request?.requestId)
                if (record) notify(NEEDS_ATTENTION, true)
            }
            if (remaining > 0) {
                setTimeout(() => follow(readRecord(dir)), Math.min(1_000, remaining)).unref()
            } else {
                following.delete(key)
            }
        }
    }
    follow(initial)
}
