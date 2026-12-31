// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { spawn, type ChildProcess } from 'child_process'
import { randomBytes } from 'crypto'
import fs from 'fs'
import path from 'path'
import { app } from 'electron'
import type { JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import { systemErrorCode } from '@/electron/updater/system-error-code'
import { APP_EXECUTABLE_NAME } from '@/shared/constants/app'
import { isRequestId } from '@/shared/utils/app-version-state'

export const INSTALLED_APP = '/Applications/PAIR.app'
const STEPS = [
    'prepared',
    'waiting-for-exit',
    'backing-up',
    'swapping',
    'opening',
    'confirming',
    'undo-stopping',
    'undo-swapping',
    'undo-restoring',
    'confirmed',
    'undone',
    'aborted',
    'needs-attention'
]
const ENDINGS = ['confirmed', 'undone', 'aborted', 'needs-attention']
const REASONS = [
    '',
    'did-not-quit',
    'backup-failed',
    'swap-failed',
    'interrupted',
    'not-confirmed',
    'restore-failed',
    'unexpected-app'
]
const MAX_RECORD_SIZE = 1 << 16
const VERSION =
    /^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?(\+([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?$(?!\s)/
const WORKER = /^[a-z][a-z0-9]*(-[a-z0-9]+)*$(?!\s)/

const NOT_EXCHANGED_STEPS = ['prepared', 'waiting-for-exit', 'backing-up']
const INODE = /^[1-9][0-9]{0,19}$(?!\s)/
const CREATED = /^(0|[1-9][0-9]{0,19})$(?!\s)/

/** Strings, because these numbers need more digits than a JavaScript number keeps. */
export interface AppIdentity {
    inode: string
    created: string
}

export interface MacUpdateRecord {
    schema: 1
    id: string
    step: string
    reason: string
    fromVersion: string
    toVersion: string
    installedApp: string
    stagedApp: string
    requiredWorkers: string[]
    oldApp?: AppIdentity
    newApp?: AppIdentity
}

export const maxWorkers = 32
export const validWorkerName = (name: JsonValue): name is string =>
    typeof name === 'string' && name.length <= 64 && WORKER.test(name)
export const updateDir = (dataDir: string): string => path.join(dataDir, 'app-update')
export const helperPath = (dataDir: string): string => path.join(updateDir(dataDir), 'helper')

function safeDirectoryMode(dir: string): number {
    const stat = fs.lstatSync(dir)
    if (!stat.isDirectory() || stat.uid !== process.getuid?.() || (stat.mode & 0o022) !== 0)
        throw new Error('Unsafe update directory')
    return stat.mode & 0o777
}

export function requireSafeUpdateDir(dataDir: string): string {
    const dir = updateDir(dataDir)
    safeDirectoryMode(dir)
    return dir
}

export function spawnUpdateHelper(dataDir: string, command: 'run' | 'resume'): ChildProcess {
    if (!path.isAbsolute(dataDir)) throw new Error('Update data path is not absolute')
    requireSafeUpdateDir(dataDir)
    const helper = helperPath(dataDir)
    const stat = fs.lstatSync(helper, { throwIfNoEntry: false })
    if (
        !stat?.isFile() ||
        stat.uid !== process.getuid?.() ||
        stat.nlink !== 1 ||
        (stat.mode & 0o022) !== 0 ||
        (stat.mode & 0o100) === 0
    ) {
        const bundle =
            command === 'run' ? INSTALLED_APP : path.resolve(process.resourcesPath, '../..')
        copyUpdateHelper(dataDir, bundle)
    }
    return spawn(helper, [command, '--data-dir', dataDir], {
        detached: true,
        stdio: 'ignore',
        cwd: '/'
    })
}
export const macUpdateEnabled = (): boolean => process.platform === 'darwin' && app.isPackaged
/** Only the packaged Apple Silicon app can ask other computers to update. */
export const canStartRemoteUpdates = (): boolean => macUpdateEnabled() && process.arch === 'arm64'
/** Only the installed Apple Silicon app can take a paired node's update request. */
export const canAcceptRemoteUpdates = (): boolean =>
    macUpdateEnabled() &&
    process.arch === 'arm64' &&
    process.execPath === `${INSTALLED_APP}/Contents/MacOS/${APP_EXECUTABLE_NAME}`
export const updateEnded = (record: MacUpdateRecord): boolean => ENDINGS.includes(record.step)
export const updateConfirmable = (record: MacUpdateRecord): boolean =>
    record.step === 'opening' || record.step === 'confirming'

function appIdentity(value: JsonValue): AppIdentity | null {
    if (!value || typeof value !== 'object' || Array.isArray(value)) return null
    const { inode, created } = value
    if (typeof inode !== 'string' || !INODE.test(inode)) return null
    if (typeof created !== 'string' || !CREATED.test(created)) return null
    return { inode, created }
}

/** Both or neither: absent until the exchange begins, then required while it is unfinished. */
function appIdentities(
    step: string,
    oldValue: JsonValue | undefined,
    newValue: JsonValue | undefined
): { oldApp?: AppIdentity; newApp?: AppIdentity } | null {
    if (oldValue === undefined && newValue === undefined) {
        return NOT_EXCHANGED_STEPS.includes(step) || ENDINGS.includes(step) ? {} : null
    }
    if (NOT_EXCHANGED_STEPS.includes(step)) return null
    const oldApp = appIdentity(oldValue ?? null)
    const newApp = appIdentity(newValue ?? null)
    return oldApp && newApp ? { oldApp, newApp } : null
}

function updateRecord(value: JsonValue): MacUpdateRecord | null {
    if (!value || typeof value !== 'object' || Array.isArray(value)) return null
    const {
        schema,
        id,
        step,
        reason,
        fromVersion,
        toVersion,
        installedApp,
        stagedApp,
        requiredWorkers,
        oldApp,
        newApp
    } = value
    if (
        schema !== 1 ||
        typeof id !== 'string' ||
        id.length !== 16 ||
        !/^[0-9a-f]{16}$/.test(id) ||
        typeof step !== 'string' ||
        !STEPS.includes(step) ||
        typeof reason !== 'string' ||
        !REASONS.includes(reason) ||
        typeof fromVersion !== 'string' ||
        typeof toVersion !== 'string' ||
        fromVersion === toVersion ||
        fromVersion.length + toVersion.length > MAX_RECORD_SIZE - 4096 ||
        !VERSION.test(fromVersion) ||
        !VERSION.test(toVersion) ||
        installedApp !== INSTALLED_APP ||
        stagedApp !== `/Applications/.PAIR-update-${id}.app` ||
        !Array.isArray(requiredWorkers) ||
        requiredWorkers.length > maxWorkers ||
        !requiredWorkers.every(validWorkerName)
    )
        return null
    const apps = appIdentities(step, oldApp, newApp)
    if (!apps) return null
    return {
        ...apps,
        schema,
        id,
        step,
        reason,
        fromVersion,
        toVersion,
        installedApp,
        stagedApp,
        requiredWorkers
    }
}

function readJson(dataDir: string, name: string): { value: JsonValue; mtimeMs: number } | null {
    let fd: number
    try {
        const dir = requireSafeUpdateDir(dataDir)
        fd = fs.openSync(
            path.join(dir, name),
            fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK
        )
    } catch (err) {
        if (systemErrorCode(err) === 'ENOENT') return null
        throw err
    }
    try {
        const stat = fs.fstatSync(fd)
        const { mtimeMs } = stat
        if (!stat.isFile() || stat.size > MAX_RECORD_SIZE) return { value: null, mtimeMs }
        const bytes = Buffer.alloc(MAX_RECORD_SIZE + 1)
        let length = 0
        while (length < bytes.length) {
            const count = fs.readSync(fd, bytes, length, bytes.length - length, null)
            if (!count) break
            length += count
        }
        if (length > MAX_RECORD_SIZE) return { value: null, mtimeMs }
        const json = bytes.toString('utf8', 0, length)
        try {
            return { value: JSON.parse(json), mtimeMs }
        } catch {
            return { value: null, mtimeMs }
        }
    } finally {
        fs.closeSync(fd)
    }
}

/** No record is distinct from a record we cannot interpret; installation fails closed on the latter. */
export function readUpdateRecord(dataDir: string): MacUpdateRecord | null {
    try {
        const entry = readJson(dataDir, 'record.json')
        if (!entry) return null
        const record = updateRecord(entry.value)
        if (!record) throw new Error('Invalid update record')
        return record
    } catch (err) {
        if (systemErrorCode(err) === 'ENOENT') return null
        throw err
    }
}

/** A matching marker's mtime comes from the same file descriptor as its contents. */
export function matchingMarkerTime(
    dataDir: string,
    name: string,
    id: string,
    version?: string,
    unfinished?: boolean
): number | null | 'unreadable' {
    try {
        const entry = readJson(dataDir, name)
        if (!entry) return null
        const { value, mtimeMs } = entry
        return value &&
            typeof value === 'object' &&
            !Array.isArray(value) &&
            value.id === id &&
            (version === undefined || value.version === version) &&
            (unfinished === undefined || (value.unfinished === true) === unfinished)
            ? mtimeMs
            : null
    } catch {
        return 'unreadable'
    }
}

export function markerMatches(
    dataDir: string,
    name: string,
    id: string,
    version?: string,
    unfinished?: boolean
): boolean {
    return typeof matchingMarkerTime(dataDir, name, id, version, unfinished) === 'number'
}

function putFile(dataDir: string, name: string, contents: string | Buffer, mode: number): void {
    if (!path.isAbsolute(dataDir)) throw new Error('Update data path is not absolute')
    const dir = updateDir(dataDir)
    try {
        fs.mkdirSync(dir, { mode: 0o700 })
    } catch (err) {
        if (systemErrorCode(err) !== 'EEXIST') throw err
    }
    if (safeDirectoryMode(dir) !== 0o700) fs.chmodSync(dir, 0o700)
    const temp = path.join(dir, `.${name}-${randomBytes(8).toString('hex')}`)
    const fd = fs.openSync(temp, 'wx', mode)
    try {
        try {
            fs.fchmodSync(fd, mode)
            fs.writeFileSync(fd, contents)
            fs.fsyncSync(fd)
        } finally {
            fs.closeSync(fd)
        }
        const destination = path.join(dir, name)
        if (
            name === 'helper' &&
            fs.lstatSync(destination, { throwIfNoEntry: false })?.isDirectory()
        ) {
            // A rename cannot overwrite a directory. Move it out of the way
            // without recursing into or deleting anything it may contain.
            fs.renameSync(destination, `${temp}.previous`)
        }
        fs.renameSync(temp, destination)
        const directory = fs.openSync(dir, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW)
        try {
            fs.fsyncSync(directory)
        } finally {
            fs.closeSync(directory)
        }
    } finally {
        fs.rmSync(temp, { force: true })
    }
}

export function writeUpdateMarker(
    dataDir: string,
    name: string,
    contents: { id: string; version?: string; unfinished?: true }
): void {
    putFile(dataDir, name, JSON.stringify(contents), 0o600)
}

export function writeUpdateRecord(dataDir: string, record: MacUpdateRecord): void {
    const contents = JSON.stringify(record)
    if (!updateRecord(JSON.parse(contents)) || Buffer.byteLength(contents) > MAX_RECORD_SIZE) {
        throw new Error('Invalid prepared update record')
    }
    putFile(dataDir, 'record.json', contents, 0o600)
}

export function copyUpdateHelper(dataDir: string, installedApp: string): void {
    const source = path.join(installedApp, 'Contents/Resources/cli-bin/nvpair-app-updater')
    // Write new bytes: don't inherit quarantine attributes or truncate an executing inode.
    putFile(dataDir, 'helper', fs.readFileSync(source), 0o700)
}

/** Who asked for the update record with the same `id`. */
export interface UpdateRequest {
    id: string
    requestId: string
    /** Empty for this computer's own request. */
    requestedBy: string
}

/** A paired node chose this text: strip control characters and cap its length. */
export function cleanRequesterName(name: string): string {
    return Array.from(name.replace(/[\p{C}\p{Zl}\p{Zp}]/gu, ''))
        .slice(0, 64)
        .join('')
        .trim()
}

export function writeUpdateRequest(dataDir: string, request: UpdateRequest): void {
    putFile(dataDir, 'request.json', JSON.stringify(request), 0o600)
}
/** The request behind update record `id`; missing, malformed and unreadable are ignored in recovery. */
export function readUpdateRequest(dataDir: string, id: string): UpdateRequest | null {
    try {
        return snapshotUpdateRequest(dataDir, id)
    } catch {
        return null
    }
}

/** Before overwriting the request, distinguish an unreadable file from absent provenance. */
export function snapshotUpdateRequest(dataDir: string, id?: string): UpdateRequest | null {
    const value = readJson(dataDir, 'request.json')?.value
    if (!id || !value || typeof value !== 'object' || Array.isArray(value)) return null
    const { requestId, requestedBy } = value
    if (
        Object.keys(value).length !== 3 ||
        value.id !== id ||
        typeof requestId !== 'string' ||
        !isRequestId(requestId) ||
        typeof requestedBy !== 'string' ||
        cleanRequesterName(requestedBy) !== requestedBy
    )
        return null
    return { id, requestId, requestedBy }
}

export function removeUpdateRequest(dataDir: string): void {
    try {
        fs.rmSync(path.join(updateDir(dataDir), 'request.json'), { force: true })
    } catch {
        // A leftover is ignored: its id matches no later record.
    }
}
