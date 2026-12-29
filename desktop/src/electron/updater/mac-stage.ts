// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { execFile } from 'child_process'
import fs from 'fs'
import os from 'os'
import path from 'path'
import { app } from 'electron'
import log from 'electron-log'
import { type MacRelease, MacUpdateError } from '@/electron/updater/mac-download'
import { requireSafeUpdateDir, updateDir } from '@/electron/updater/mac-update-files'
import type { JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import { APP_EXECUTABLE_NAME, APP_ID } from '@/shared/constants/app'
import { systemErrorCode } from '@/electron/updater/system-error-code'

export interface StageHost {
    execPath: string
    arch: string
    uid: number
    pid: number
    applicationsDir: string
    dataDir: string
    /** Rejects on a non-zero exit. */
    run(command: string, args: string[]): Promise<string>
    freeBytes(dir: string): Promise<number>
}

const APP_NAME = `${APP_EXECUTABLE_NAME}.app`
const CLI_BIN = 'Contents/Resources/cli-bin'
const STAGED_NAME = /^\.PAIR-update-([0-9a-f]{16})\.app$/
const UPDATE_ID = /^[0-9a-f]{16}$/
const GIB = 1024 ** 3
const COPY_FAILED_FOR_SPACE_BELOW = 100 * 1024 ** 2
const COMMAND_TIMEOUT_MS = 5 * 60_000

// Only errors constructed here may pass out of the staging checks unchanged.
class StageError extends MacUpdateError {}
class DittoError extends StageError {}

const installedApp = (host: StageHost): string => path.join(host.applicationsDir, APP_NAME)

const stagedApp = (host: StageHost, id: string): string =>
    path.join(host.applicationsDir, `.PAIR-update-${id}.app`)

/** Null only when nothing is at the path. */
async function entryAt(target: string): Promise<fs.Stats | null> {
    try {
        return await fs.promises.lstat(target)
    } catch (err) {
        if (systemErrorCode(err) === 'ENOENT') return null
        throw err
    }
}

/** Refuses anything but the writable app in Applications on Apple Silicon. */
export async function checkMacLocation(host: StageHost): Promise<void> {
    const refuse = (why: string): StageError => new StageError('location', why)
    if (host.arch !== 'arm64') throw refuse('Updates need Apple Silicon')
    const bundle = installedApp(host)
    const executable = path.join(bundle, 'Contents/MacOS', APP_EXECUTABLE_NAME)
    try {
        if (
            host.execPath !== executable ||
            (await fs.promises.realpath(host.execPath)) !== executable
        ) {
            throw refuse('PAIR is not running from the installed app')
        }
        const stat = await fs.promises.lstat(bundle)
        if (!stat.isDirectory() || stat.uid !== host.uid) {
            throw refuse('The installed app belongs to another user or is not a folder')
        }
        await fs.promises.access(host.applicationsDir, fs.constants.W_OK)
    } catch (err) {
        if (err instanceof StageError) throw err
        throw refuse(`The installed app cannot be updated: ${systemErrorCode(err)}`)
    }
}

async function checkRoom(host: StageHost): Promise<void> {
    const refuse = (why: string): MacUpdateError => new MacUpdateError('disk-space', why)
    let kilobytes: string | undefined
    let free: number
    try {
        // du, because Electron's fs reads app.asar as a folder.
        const output = await host.run('/usr/bin/du', ['-sk', installedApp(host)])
        kilobytes = /^(\d+)\t/.exec(output)?.[1]
        free = await host.freeBytes(host.applicationsDir)
    } catch {
        throw refuse('Could not measure the free space')
    }
    if (kilobytes === undefined) throw refuse('Could not measure the installed app')
    if (!(free >= Number(kilobytes) * 1024 * 1.5 + GIB)) throw refuse('Not enough free space')
}

interface AppProcess {
    pid: number
    uid: number
    path: string
}

function appProcess(line: string, bundle: string): AppProcess | null {
    let parsed: JsonValue
    try {
        parsed = JSON.parse(line)
    } catch {
        return null
    }
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null
    const { pid, uid, path: executable } = parsed
    if (typeof pid !== 'number' || !Number.isInteger(pid) || pid <= 0) return null
    if (typeof uid !== 'number' || !Number.isInteger(uid)) return null
    if (typeof executable !== 'string' || !executable.startsWith(`${bundle}/`)) return null
    return { pid, uid, path: executable }
}

async function checkProcesses(host: StageHost): Promise<void> {
    const failed = new MacUpdateError('helper-failed', 'Could not list what runs from PAIR')
    const bundle = installedApp(host)
    let output: string
    try {
        const helper = path.join(bundle, CLI_BIN, 'nvpair-app-updater')
        output = await host.run(helper, ['processes', '--app', bundle])
    } catch {
        throw failed
    }
    const found = output
        .split('\n')
        .filter(line => line !== '')
        .map(line => {
            const entry = appProcess(line, bundle)
            if (!entry) throw failed
            return entry
        })
    if (
        !found.some(
            entry =>
                entry.pid === host.pid && entry.uid === host.uid && entry.path === host.execPath
        )
    ) {
        throw failed
    }
    if (found.some(entry => entry.uid !== host.uid)) {
        throw new MacUpdateError('other-process', 'Another user is running PAIR')
    }
    if (found.some(entry => path.basename(entry.path) === 'nvpair-tui')) {
        throw new MacUpdateError('terminal-open', 'PAIR is open in a terminal')
    }
}

/** Everything that must hold before the installed app can be replaced. */
export async function checkMacInstall(host: StageHost, release: MacRelease): Promise<void> {
    log.info(`[mac-stage] Checking this Mac for an update to ${release.version}`)
    await checkMacLocation(host)
    await checkRoom(host)
    await checkProcesses(host)
}

/** The recorded id, empty without a record, null if it can't be told. */
async function recordedStageId(host: StageHost): Promise<string | null> {
    let directory: string
    try {
        directory = requireSafeUpdateDir(host.dataDir)
    } catch (err) {
        return systemErrorCode(err) === 'ENOENT' ? '' : null
    }
    try {
        const file = path.join(directory, 'record.json')
        const stat = await entryAt(file)
        if (!stat) return ''
        if (!stat.isFile()) return null
        const record: JsonValue = JSON.parse(await fs.promises.readFile(file, 'utf8'))
        if (!record || typeof record !== 'object' || Array.isArray(record)) return null
        const { schema, id } = record
        if (schema !== 1 || typeof id !== 'string' || !UPDATE_ID.test(id)) return null
        return record.stagedApp === stagedApp(host, id) ? id : null
    } catch {
        return null
    }
}

// rm, because Electron's fs cannot delete a tree that holds app.asar.
const remove = async (host: StageHost, target: string): Promise<void> => {
    await host.run('/bin/rm', ['-rf', '--', target])
}

/** Deletes staged copies of ours that no update refers to any more. */
async function removeLeftovers(host: StageHost, requestedId: string): Promise<void> {
    const directory = updateDir(host.dataDir)
    try {
        for (const name of await fs.promises.readdir(host.applicationsDir)) {
            const id = STAGED_NAME.exec(name)?.[1]
            if (!id || id === requestedId) continue
            const target = path.join(host.applicationsDir, name)
            const stat = await entryAt(target)
            if (!stat?.isDirectory() || stat.uid !== host.uid) continue
            // Recheck both protections before each removal; earlier removals can take time.
            const recordId = await recordedStageId(host)
            if (recordId === null) {
                log.warn('[mac-stage] Kept leftover copies: the update record cannot be read')
                return
            }
            if (id === recordId || (await entryAt(path.join(directory, id)))) continue
            await remove(host, target).catch(err =>
                log.warn(`[mac-stage] Could not delete the leftover copy: ${systemErrorCode(err)}`)
            )
        }
    } catch (err) {
        log.warn(`[mac-stage] Could not clean up a leftover copy: ${systemErrorCode(err)}`)
    }
}

async function removeRejectedCopy(
    host: StageHost,
    staged: string,
    created: fs.Stats
): Promise<void> {
    try {
        const current = await entryAt(staged)
        if (
            !current?.isDirectory() ||
            current.dev !== created.dev ||
            current.ino !== created.ino ||
            current.uid !== created.uid
        ) {
            log.warn('[mac-stage] Kept the rejected copy: the staging folder changed')
            return
        }
        await remove(host, staged)
    } catch (err) {
        log.warn(`[mac-stage] Could not delete the rejected copy: ${systemErrorCode(err)}`)
    }
}

async function detach(host: StageHost, mount: string, attached: boolean): Promise<void> {
    const hdiutil = '/usr/bin/hdiutil'
    try {
        await host.run(hdiutil, ['detach', mount])
    } catch {
        if (attached) log.warn('[mac-stage] Detach failed, forcing it')
        try {
            await host.run(hdiutil, ['detach', '-force', mount])
        } catch {
            if (attached) {
                log.warn('[mac-stage] The disk image stays mounted')
                return
            }
        }
    }
    // Never recursive: this folder may still hold the image.
    await fs.promises.rmdir(mount).catch(async () => {
        if (!attached && (await entryAt(mount).catch(() => null))?.isDirectory()) {
            log.warn('[mac-stage] The disk image may still be mounted')
        }
    })
}

async function copyFromImage(host: StageHost, dmgPath: string, staged: string): Promise<void> {
    const mount = await fs.promises.mkdtemp(path.join(os.tmpdir(), 'pair-dmg-'))
    let attached = false
    try {
        try {
            await host.run('/usr/bin/hdiutil', [
                'attach',
                '-nobrowse',
                '-readonly',
                '-noautoopen',
                '-mountpoint',
                mount,
                dmgPath
            ])
        } catch (err) {
            throw new StageError(
                'bad-app',
                `Failed while opening the image: ${systemErrorCode(err)}`
            )
        }
        attached = true
        // readdir, because lstat would also accept another spelling of the name.
        const source = path.join(mount, APP_NAME)
        const names = await fs.promises.readdir(mount)
        if (!names.includes(APP_NAME) || !(await fs.promises.lstat(source)).isDirectory()) {
            throw new StageError('bad-app', `The disk image has no ${APP_NAME}`)
        }
        try {
            await host.run('/usr/bin/ditto', [source, staged])
        } catch (err) {
            throw new DittoError(
                'bad-app',
                `Failed while copying the new app: ${systemErrorCode(err)}`
            )
        }
    } finally {
        await detach(host, mount, attached)
    }
}

async function isExecutableFile(target: string): Promise<boolean> {
    if (!(await entryAt(target))?.isFile()) return false
    await fs.promises.access(target, fs.constants.X_OK)
    return true
}

/** A thin 64-bit Mach-O for arm64. */
async function isArm64(executable: string): Promise<boolean> {
    const header = Buffer.alloc(8)
    const file = await fs.promises.open(executable, 'r')
    try {
        await file.read(header, 0, header.length, 0)
    } finally {
        await file.close()
    }
    return header.readUInt32LE(0) === 0xfeedfacf && header.readUInt32LE(4) === 0x0100000c
}

async function checkStagedApp(host: StageHost, release: MacRelease, staged: string): Promise<void> {
    const bad = (why: string): StageError => new StageError('bad-app', why)
    try {
        await host.run('/usr/bin/codesign', ['--verify', '--deep', '--strict', staged])
    } catch (err) {
        throw bad(`Failed while checking the seal: ${systemErrorCode(err)}`)
    }
    const plist = path.join(staged, 'Contents/Info.plist')
    const read = async (key: string): Promise<string> => {
        try {
            return (await host.run('/usr/bin/plutil', ['-extract', key, 'raw', plist])).trim()
        } catch (err) {
            throw bad(`Failed while reading the app's information: ${systemErrorCode(err)}`)
        }
    }
    if ((await read('CFBundleIdentifier')) !== APP_ID) throw bad('Another app ID')
    if ((await read('CFBundleShortVersionString')) !== release.version) {
        throw bad('Another version')
    }
    const executable = path.join(staged, 'Contents/MacOS', APP_EXECUTABLE_NAME)
    if (!(await isExecutableFile(executable)) || !(await isArm64(executable))) {
        throw bad('The executable is not for Apple Silicon')
    }
    for (const name of ['nvpair-ui-broker', 'nvpair-app-updater']) {
        if (!(await isExecutableFile(path.join(staged, CLI_BIN, name))))
            throw bad(`${name} is missing`)
    }
}

/** Copies the app from a verified disk image beside the installed one and checks the copy. */
export async function stageMacApp(
    host: StageHost,
    release: MacRelease,
    dmgPath: string,
    id: string,
    onStaged?: (discard: () => Promise<void>) => void
): Promise<string> {
    if (!UPDATE_ID.test(id)) throw new MacUpdateError('bad-app', 'Invalid update id')
    const staged = stagedApp(host, id)
    const taken = new MacUpdateError('bad-app', 'Something is already at the staging path')
    const existing = await entryAt(staged).catch(err => {
        throw new MacUpdateError(
            'bad-app',
            `Could not check the staging path: ${systemErrorCode(err)}`
        )
    })
    if (existing) throw taken
    await removeLeftovers(host, id)
    // Claim the folder exclusively, then retain its identity for rejected-copy cleanup.
    await fs.promises.mkdir(staged, { mode: 0o755 }).catch(err => {
        throw systemErrorCode(err) === 'EEXIST'
            ? taken
            : new MacUpdateError('bad-app', `Could not create the copy: ${systemErrorCode(err)}`)
    })
    const created = await entryAt(staged).catch(err => {
        log.warn(`[mac-stage] Could not identify the staging folder: ${systemErrorCode(err)}`)
        return null
    })
    if (!created?.isDirectory() || created.uid !== host.uid) {
        throw new MacUpdateError('bad-app', 'Could not identify the staging folder')
    }
    try {
        await copyFromImage(host, dmgPath, staged)
        await checkStagedApp(host, release, staged)
        onStaged?.(() => removeRejectedCopy(host, staged, created))
        return staged
    } catch (err) {
        // Asked before the partial copy is deleted, which frees the space again.
        const full =
            err instanceof DittoError &&
            (await host.freeBytes(host.applicationsDir).then(
                free => free < COPY_FAILED_FOR_SPACE_BELOW,
                () => false
            ))
        await removeRejectedCopy(host, staged, created)
        if (full) throw new MacUpdateError('disk-space', 'The disk filled while copying')
        if (err instanceof StageError) throw err
        throw new MacUpdateError('bad-app', `The new app was rejected: ${systemErrorCode(err)}`)
    }
}

export function macStageHost(): StageHost {
    return {
        execPath: process.execPath,
        arch: process.arch,
        uid: process.getuid?.() ?? -1,
        pid: process.pid,
        applicationsDir: '/Applications',
        dataDir: app.getPath('userData'),
        run: (command, args) =>
            new Promise((resolve, reject) => {
                execFile(
                    command,
                    args,
                    { timeout: COMMAND_TIMEOUT_MS, killSignal: 'SIGKILL' },
                    (err, stdout) => {
                        // Without the command's output, which must not reach the logs.
                        if (err) {
                            reject(
                                Object.assign(new Error('Update command failed'), {
                                    code: systemErrorCode(err)
                                })
                            )
                        } else resolve(stdout)
                    }
                )
            }),
        freeBytes: async dir => {
            const stats = await fs.promises.statfs(dir)
            return stats.bavail * stats.bsize
        }
    }
}
