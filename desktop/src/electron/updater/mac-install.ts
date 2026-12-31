// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { randomBytes } from 'crypto'
import fs from 'fs'
import path from 'path'
import { app } from 'electron'
import log from 'electron-log'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import {
    type MacRelease,
    MacUpdateError,
    getMacUpdatesDir,
    verifiedCachedDmg
} from '@/electron/updater/mac-download'
import { checkMacInstall, macStageHost, stageMacApp } from '@/electron/updater/mac-stage'
import {
    INSTALLED_APP,
    copyUpdateHelper,
    macUpdateEnabled,
    maxWorkers,
    type MacUpdateRecord,
    type UpdateRequest,
    readUpdateRecord,
    readUpdateRequest,
    removeUpdateRequest,
    spawnUpdateHelper,
    updateDir,
    updateEnded,
    validWorkerName,
    writeUpdateRecord,
    writeUpdateRequest
} from '@/electron/updater/mac-update-files'
import type { WorkerStatus } from '@/shared/types/workers'

const FIXED_WORKERS = ['scanner', 'proxy', 'node-info', 'settings']
const HANDOFF_TIMEOUT_MS = 10_000
const HELPER_STOP_TIMEOUT_MS = 10_000
const HANDOFF_POLL_MS = 100
let installing = false

export function requiredWorkers(running: WorkerStatus[]): string[] {
    const workers = new Set(FIXED_WORKERS)
    for (const { name, state } of running) {
        if (workers.size === maxWorkers) break
        if (state === 'running' && validWorkerName(name)) workers.add(name)
    }
    return [...workers]
}

export function workersReady(required: string[], current: WorkerStatus[]): boolean {
    return [...new Set([...FIXED_WORKERS, ...required])].every(name => {
        const worker = current.find(entry => entry.name === name)
        return worker ? worker.state === 'running' && worker.healthy : !FIXED_WORKERS.includes(name)
    })
}

const helperFailed = (): MacUpdateError =>
    new MacUpdateError('helper-failed', 'Update handoff failed')

class HelperStillRunning extends MacUpdateError {
    constructor() {
        super('helper-failed', 'The installer did not stop after a failed handoff')
    }
}

async function awaitHandoff(dataDir: string, id: string): Promise<void> {
    const deadline = performance.now() + HANDOFF_TIMEOUT_MS
    const child = spawnUpdateHelper(dataDir, 'run')
    let stopped = false
    let spawned = false
    let signalStopped = (): void => {}
    const exited = new Promise<void>(resolve => {
        signalStopped = resolve
    })
    const onStop = (): void => {
        stopped = true
        signalStopped()
    }
    child.once('exit', onStop)
    child.on('error', () => {
        // Spawn failure is the only error that proves there is no process to reap.
        if (!child.pid) onStop()
    })
    child.once('spawn', () => {
        spawned = true
    })

    const hasStopped = (): boolean => stopped || child.exitCode != null || child.signalCode != null
    let poll: ReturnType<typeof setInterval> | undefined
    let timeout: ReturnType<typeof setTimeout> | undefined
    try {
        const ready = await Promise.race([
            new Promise<boolean>(resolve => {
                poll = setInterval(() => {
                    if (!spawned || hasStopped() || performance.now() >= deadline) return
                    try {
                        const record = readUpdateRecord(dataDir)
                        if (
                            record?.id === id &&
                            record.step === 'waiting-for-exit' &&
                            performance.now() < deadline
                        )
                            resolve(true)
                    } catch {
                        // A transient read failure is not a handoff acknowledgment.
                    }
                }, HANDOFF_POLL_MS)
                timeout = setTimeout(
                    () => resolve(false),
                    Math.max(0, deadline - performance.now())
                )
            }),
            exited.then(() => false)
        ])
        if (!ready || hasStopped() || child.pid === undefined) throw helperFailed()
        // The OS can already know the child is gone before Node delivers 'exit'.
        if (!process.kill(child.pid, 0)) throw helperFailed()
        child.unref()
    } catch {
        if (!hasStopped()) {
            // Only this detached child, never PAIR or another helper. Do not clean
            // up underneath it: it may still be writing the record.
            let stopTimer: ReturnType<typeof setTimeout> | undefined
            try {
                const stopDeadline = performance.now() + HELPER_STOP_TIMEOUT_MS
                const timedOut = new Promise<boolean>(resolve => {
                    stopTimer = setTimeout(() => resolve(false), HELPER_STOP_TIMEOUT_MS)
                })
                try {
                    child.kill('SIGKILL')
                } catch {
                    // A failed signal is not proof that the process has stopped.
                }
                const reaped = await Promise.race([exited.then(() => true), timedOut])
                if (!reaped || performance.now() > stopDeadline) {
                    child.unref()
                    throw new HelperStillRunning()
                }
            } finally {
                clearTimeout(stopTimer)
            }
        }
        throw helperFailed()
    } finally {
        clearInterval(poll)
        clearTimeout(timeout)
    }
}

/** A paired node's (or this computer's) request behind an installation. */
export interface RemoteInstall {
    requestId: string
    requestedBy: string
    /** Asked last, directly before the helper's record is written. */
    mayContinue: () => Promise<boolean>
}

/** `mayContinue` said no; nothing was handed over. */
export class MacInstallDeclined extends Error {}

/** Stage and hand off while PAIR is running; only the helper can exchange bundles. */
export async function installMacUpdate(release: MacRelease, remote?: RemoteInstall): Promise<void> {
    if (!macUpdateEnabled() || installing) return
    installing = true
    let discardStage: (() => Promise<void>) | undefined
    let writtenAttempt:
        | { dataDir: string; id: string; replaced: MacUpdateRecord | null }
        | undefined
    let writtenRequest: { dataDir: string; replaced: UpdateRequest | null } | undefined
    try {
        if (process.arch !== 'arm64')
            throw new MacUpdateError('location', 'Updates need Apple Silicon')
        const host = macStageHost()
        const { dataDir } = host
        const previous = readUpdateRecord(dataDir)
        if (previous && !updateEnded(previous)) throw helperFailed()
        await checkMacInstall(host, release)
        const dmg = await verifiedCachedDmg(release, getMacUpdatesDir(dataDir))
        if (!dmg) throw new MacUpdateError('checksum', 'The cached image no longer matches')
        const id = randomBytes(8).toString('hex')
        if (previous?.id === id) throw helperFailed()
        const staged = await stageMacApp(host, release, dmg, id, discard => {
            discardStage = discard
        })
        copyUpdateHelper(dataDir, INSTALLED_APP)
        let workers: WorkerStatus[] = []
        try {
            workers = await getModularSupervisor().readWorkersSnapshot()
        } catch {
            // The four baseline workers still need to be healthy after restart.
        }
        if (remote) {
            const { requestId, requestedBy } = remote
            writtenRequest = {
                dataDir,
                replaced: previous ? readUpdateRequest(dataDir, previous.id) : null
            }
            writeUpdateRequest(dataDir, { id, requestId, requestedBy })
            if (!(await remote.mayContinue())) throw new MacInstallDeclined()
        }
        // Preparation has awaited several operations; refuse a newer unfinished journal too.
        const current = readUpdateRecord(dataDir)
        if (current && (!updateEnded(current) || current.id === id)) throw helperFailed()
        // Track the attempted write even if flushing the parent fails after rename.
        writtenAttempt = { dataDir, id, replaced: current }
        writeUpdateRecord(dataDir, {
            schema: 1,
            id,
            step: 'prepared',
            reason: '',
            fromVersion: app.getVersion(),
            toVersion: release.version,
            installedApp: INSTALLED_APP,
            stagedApp: staged,
            requiredWorkers: requiredWorkers(workers)
        })
        await awaitHandoff(dataDir, id)
    } catch (err) {
        if (err instanceof HelperStillRunning) throw err
        // Put back what this attempt replaced: it says which version was already undone.
        if (writtenAttempt) {
            const { dataDir, id, replaced } = writtenAttempt
            try {
                if (readUpdateRecord(dataDir)?.id === id) {
                    if (replaced) writeUpdateRecord(dataDir, replaced)
                    else fs.unlinkSync(path.join(updateDir(dataDir), 'record.json'))
                }
            } catch {
                log.warn('[updater] Could not undo the failed handoff record')
            }
        }
        if (writtenRequest) {
            const { dataDir, replaced } = writtenRequest
            try {
                if (replaced) writeUpdateRequest(dataDir, replaced)
                else removeUpdateRequest(dataDir)
            } catch {
                log.warn('[updater] Could not restore the earlier update request')
            }
        }
        await discardStage?.()
        throw err instanceof MacUpdateError || err instanceof MacInstallDeclined
            ? err
            : helperFailed()
    } finally {
        installing = false
    }
    app.quit()
}
