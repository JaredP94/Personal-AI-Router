// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { execFile } from 'child_process'
import fs from 'fs'
import os from 'os'
import path from 'path'
import { app } from 'electron'
import log from 'electron-log'
import { type MacRelease, MacUpdateError } from '@/electron/updater/mac-download'
import type { JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import { APP_EXECUTABLE_NAME, APP_ID } from '@/shared/constants/app'
import getErrorString from '@/shared/utils/get-error-string'

export interface StageHost {
    execPath: string
    arch: string
    uid: number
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

const installedApp = (host: StageHost): string => path.join(host.applicationsDir, APP_NAME)

const errorCode = (err: unknown): string =>
    err instanceof Error && 'code' in err ? String(err.code) : ''

/** Null only when nothing is at the path. */
async function entryAt(target: string): Promise<fs.Stats | null> {
    try {
        return await fs.promises.lstat(target)
    } catch (err) {
        if (errorCode(err) === 'ENOENT') return null
        throw err
    }
}

/** Refuses anything but the writable app in Applications on Apple Silicon. */
export async function checkMacLocation(host: StageHost): Promise<void> {
    const refuse = (why: string): MacUpdateError => new MacUpdateError('location', why)
    if (host.arch !== 'arm64') throw refuse('Updates need Apple Silicon')
    const bundle = installedApp(host)
    const executable = path.join(bundle, 'Contents/MacOS', APP_EXECUTABLE_NAME)
    try {
        if (
            host.execPath !== executable ||
            (await fs.promises.realpath(host.execPath)) !== executable
        ) {
            throw refuse(`PAIR is not running from ${bundle}`)
        }
        const stat = await fs.promises.lstat(bundle)
        if (!stat.isDirectory() || stat.uid !== host.uid) {
            throw refuse('The installed app belongs to another user or is not a folder')
        }
        await fs.promises.access(host.applicationsDir, fs.constants.W_OK)
    } catch (err) {
        if (err instanceof MacUpdateError) throw err
        throw refuse(`The installed app cannot be updated: ${errorCode(err)}`)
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
    if (typeof pid !== 'number' || typeof uid !== 'number') return null
    if (typeof executable !== 'string' || !executable.startsWith(`${bundle}/`)) return null
    return { uid, path: executable }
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

/** What the record names, empty without a record, null if it can't be told. */
async function recordedStagedApp(dataDir: string): Promise<{ id: string; app: string } | null> {
    const file = path.join(dataDir, 'app-update', 'record.json')
    try {
        if (!(await entryAt(file))) return { id: '', app: '' }
        const record: JsonValue = JSON.parse(await fs.promises.readFile(file, 'utf8'))
        if (!record || typeof record !== 'object' || Array.isArray(record)) return null
        const { schema, id, stagedApp } = record
        if (schema !== 1 || typeof id !== 'string' || !UPDATE_ID.test(id)) return null
        if (typeof stagedApp !== 'string') return null
        return { id, app: stagedApp }
    } catch {
        return null
    }
}

// rm, because Electron's fs cannot delete a tree that holds app.asar.
const remove = async (host: StageHost, target: string): Promise<void> => {
    await host.run('/bin/rm', ['-rf', '--', target])
}

/** Deletes staged copies of ours that no update refers to any more. */
async function removeLeftovers(host: StageHost): Promise<void> {
    try {
        const record = await recordedStagedApp(host.dataDir)
        if (!record) {
            log.warn('[mac-stage] Kept leftover copies: the update record cannot be read')
            return
        }
        for (const name of await fs.promises.readdir(host.applicationsDir)) {
            const id = STAGED_NAME.exec(name)?.[1]
            if (!id) continue
            const target = path.join(host.applicationsDir, name)
            if (id === record.id || target === record.app) continue
            const stat = await fs.promises.lstat(target)
            if (!stat.isDirectory() || stat.uid !== host.uid) continue
            // A successful update keeps its old app as long as this folder exists.
            if (await entryAt(path.join(host.dataDir, 'app-update', id))) continue
            await remove(host, target).catch(() =>
                log.warn(`[mac-stage] Could not delete the leftover copy ${id}`)
            )
        }
    } catch (err) {
        log.warn(`[mac-stage] Could not clean up a leftover copy: ${getErrorString(err)}`)
    }
}

async function detach(host: StageHost, mount: string): Promise<void> {
    const hdiutil = '/usr/bin/hdiutil'
    try {
        await host.run(hdiutil, ['detach', mount])
    } catch {
        log.warn('[mac-stage] Detach failed, forcing it')
        try {
            await host.run(hdiutil, ['detach', '-force', mount])
        } catch {
            log.warn('[mac-stage] The disk image stays mounted')
            return
        }
    }
    // Never recursive: this folder may still hold the image.
    await fs.promises.rmdir(mount).catch(() => {})
}

async function copyFromImage(host: StageHost, dmgPath: string, staged: string): Promise<void> {
    const mount = await fs.promises.mkdtemp(path.join(os.tmpdir(), 'pair-dmg-'))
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
        // readdir, because lstat would also accept another spelling of the name.
        const source = path.join(mount, APP_NAME)
        const names = await fs.promises.readdir(mount)
        if (!names.includes(APP_NAME) || !(await fs.promises.lstat(source)).isDirectory()) {
            throw new MacUpdateError('bad-app', `The disk image has no ${APP_NAME}`)
        }
        await host.run('/usr/bin/ditto', [source, staged])
    } finally {
        await detach(host, mount)
    }
}

async function isFile(target: string): Promise<boolean> {
    return (await entryAt(target))?.isFile() ?? false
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
    const bad = (why: string): MacUpdateError => new MacUpdateError('bad-app', why)
    await host.run('/usr/bin/codesign', ['--verify', '--deep', '--strict', staged])
    const plist = path.join(staged, 'Contents/Info.plist')
    const read = async (key: string): Promise<string> =>
        (await host.run('/usr/bin/plutil', ['-extract', key, 'raw', plist])).trim()
    if ((await read('CFBundleIdentifier')) !== APP_ID) throw bad('Another app ID')
    if ((await read('CFBundleShortVersionString')) !== release.version) {
        throw bad('Another version')
    }
    const executable = path.join(staged, 'Contents/MacOS', APP_EXECUTABLE_NAME)
    if (!(await isFile(executable)) || !(await isArm64(executable))) {
        throw bad('The executable is not for Apple Silicon')
    }
    for (const name of ['nvpair-ui-broker', 'nvpair-app-updater']) {
        if (!(await isFile(path.join(staged, CLI_BIN, name)))) throw bad(`${name} is missing`)
    }
}

/** Copies the app from a verified disk image beside the installed one and checks the copy. */
export async function stageMacApp(
    host: StageHost,
    release: MacRelease,
    dmgPath: string,
    id: string
): Promise<string> {
    const staged = path.join(host.applicationsDir, `.PAIR-update-${id}.app`)
    const taken = new MacUpdateError('bad-app', 'Something is already at the staging path')
    if (await entryAt(staged)) throw taken
    await removeLeftovers(host)
    // Claiming the folder first means a failure deletes only what this call made.
    await fs.promises.mkdir(staged, { mode: 0o755 }).catch(err => {
        throw errorCode(err) === 'EEXIST'
            ? taken
            : new MacUpdateError('bad-app', `Could not create the copy: ${errorCode(err)}`)
    })
    let copied = false
    try {
        await copyFromImage(host, dmgPath, staged)
        copied = true
        await checkStagedApp(host, release, staged)
        return staged
    } catch (err) {
        // Asked before the partial copy is deleted, which frees the space again.
        const full =
            !copied &&
            (await host.freeBytes(host.applicationsDir).then(
                free => free < COPY_FAILED_FOR_SPACE_BELOW,
                () => false
            ))
        await remove(host, staged).catch(() =>
            log.warn('[mac-stage] Could not delete the rejected copy')
        )
        if (full) throw new MacUpdateError('disk-space', 'The disk filled while copying')
        if (err instanceof MacUpdateError) throw err
        throw new MacUpdateError('bad-app', `The new app was rejected: ${getErrorString(err)}`)
    }
}

export function macStageHost(): StageHost {
    return {
        execPath: process.execPath,
        arch: process.arch,
        uid: process.getuid?.() ?? -1,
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
                        if (err) reject(new Error(`${path.basename(command)} failed`))
                        else resolve(stdout)
                    }
                )
            }),
        freeBytes: async dir => {
            const stats = await fs.promises.statfs(dir)
            return stats.bavail * stats.bsize
        }
    }
}
