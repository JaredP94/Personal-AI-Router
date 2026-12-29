// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import fs from 'fs'
import os from 'os'
import path from 'path'
import log from 'electron-log'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { type MacRelease, MacUpdateError } from '@/electron/updater/mac-download'
import {
    type StageHost,
    checkMacInstall,
    checkMacLocation,
    stageMacApp
} from '@/electron/updater/mac-stage'

vi.mock('electron', () => ({ app: { getPath: () => '' } }))
vi.mock('electron-log', () => ({ default: { info: vi.fn(), warn: vi.fn(), error: vi.fn() } }))

const ID = '0123456789abcdef'
const UID = process.getuid?.() ?? 0
const PID = 10
const SENTINEL = 'private-folder-sentinel'
const denied = (code = 'EACCES'): Error =>
    Object.assign(new Error(`Permission denied: /${SENTINEL}/PAIR.app`), { code })
const GIB = 1024 ** 3
const RELEASE: MacRelease = { version: '1.4.1', url: '', size: 1, sha512: '' }
const ARM64 = Buffer.from([0xcf, 0xfa, 0xed, 0xfe, 0x0c, 0, 0, 1, 0, 0, 0, 0])
const X64 = Buffer.from([0xcf, 0xfa, 0xed, 0xfe, 0x07, 0, 0, 1, 0, 0, 0, 0])
const UNIVERSAL = Buffer.from([0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 2, 0, 0, 0, 0])
const BROKER = 'Contents/Resources/cli-bin/nvpair-ui-broker'
const UPDATER = 'Contents/Resources/cli-bin/nvpair-app-updater'

interface AppSpec {
    id?: string
    version?: string
    executable?: Buffer
}

function makeApp(dir: string, spec: AppSpec = {}): void {
    const write = (name: string, data: string | Buffer, mode = 0o644): void => {
        fs.mkdirSync(path.dirname(path.join(dir, name)), { recursive: true })
        fs.writeFileSync(path.join(dir, name), data, { mode })
    }
    write(
        'Contents/Info.plist',
        JSON.stringify({
            CFBundleIdentifier: spec.id ?? 'com.nvidia.nvpair',
            CFBundleShortVersionString: spec.version ?? '1.4.1'
        })
    )
    write('Contents/MacOS/PAIR', spec.executable ?? ARM64, 0o755)
    write(BROKER, 'broker', 0o755)
    write(UPDATER, 'updater', 0o755)
}

let root: string
let apps: string
let data: string
let installed: string
let dmg: string
let calls: string[][]
let mountPoint: string

// What the fake commands do. Tests replace single entries.
let image: (mount: string) => void
let processes: () => string
let fail: (command: string, args: string[]) => boolean
let free: () => number
let duOutput: string

const staged = (id = ID): string => path.join(apps, `.PAIR-update-${id}.app`)
const own = (pid: number, name: string, uid = UID): string =>
    JSON.stringify({ pid, uid, path: `${installed}/Contents/${name}` })

async function run(command: string, args: string[]): Promise<string> {
    calls.push([command, ...args])
    const name = path.basename(command)
    const rejected = (): Error => new Error(`${name} failed`)
    if (name === 'ditto') {
        const [from, to] = args
        expect(fs.lstatSync(to).isDirectory()).toBe(true)
        expect(fs.readdirSync(to)).toEqual([])
        if (fail(command, args)) {
            fs.writeFileSync(path.join(to, 'partial'), 'x')
            throw rejected()
        }
        fs.cpSync(from, to, { recursive: true, verbatimSymlinks: true })
        return ''
    }
    if (name === 'hdiutil' && args[0] === 'attach') {
        mountPoint = args[args.indexOf('-mountpoint') + 1]
    }
    if (fail(command, args)) throw rejected()
    if (name === 'du') return duOutput
    if (name === 'nvpair-app-updater') return processes()
    if (name === 'hdiutil' && args[0] === 'attach') {
        image(mountPoint)
        return ''
    }
    if (name === 'hdiutil' && args[0] === 'detach') {
        for (const entry of fs.readdirSync(mountPoint)) {
            fs.rmSync(path.join(mountPoint, entry), { recursive: true, force: true })
        }
        return ''
    }
    if (name === 'codesign') return ''
    if (name === 'plutil') {
        const plist: Record<string, string> = JSON.parse(fs.readFileSync(args[3], 'utf8'))
        return `${plist[args[1]]}\n`
    }
    if (name === 'rm') {
        fs.rmSync(args[args.length - 1], { recursive: true, force: true })
        return ''
    }
    throw new Error(`unexpected command ${command}`)
}

function host(patch: Partial<StageHost> = {}): StageHost {
    return {
        execPath: path.join(installed, 'Contents/MacOS/PAIR'),
        arch: 'arm64',
        uid: UID,
        pid: PID,
        applicationsDir: apps,
        dataDir: data,
        run,
        freeBytes: async () => free(),
        ...patch
    }
}

const stage = (): Promise<string> => stageMacApp(host(), RELEASE, dmg, ID)
const ran = (name: string): string[][] => calls.filter(call => path.basename(call[0]) === name)
const attached = (): string[][] => ran('hdiutil').filter(call => call[1] === 'attach')
const detached = (): string[][] => ran('hdiutil').filter(call => call[1] === 'detach')

function snapshot(dir: string): string[] {
    return fs
        .readdirSync(dir, { recursive: true, encoding: 'utf8' })
        .sort()
        .map(name => {
            const full = path.join(dir, name)
            return fs.statSync(full).isFile() ? `${name}=${fs.readFileSync(full, 'base64')}` : name
        })
}

async function expectReason(promise: Promise<string | void>, reason: string): Promise<Error> {
    const error = await promise.then(
        () => new Error('accepted'),
        (err: Error) => err
    )
    expect(error).toBeInstanceOf(MacUpdateError)
    expect(error).toMatchObject({ reason })
    return error
}

beforeEach(() => {
    root = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'pair-mac-stage-')))
    apps = path.join(root, 'Applications')
    data = path.join(root, 'data')
    installed = path.join(apps, 'PAIR.app')
    dmg = path.join(root, 'update.dmg')
    fs.mkdirSync(apps)
    fs.mkdirSync(data)
    makeApp(installed, { version: '1.4.0' })
    calls = []
    mountPoint = ''
    image = mount => makeApp(path.join(mount, 'PAIR.app'))
    processes = () =>
        `${own(PID, 'MacOS/PAIR')}\n${own(11, 'Resources/cli-bin/nvpair-ui-broker')}\n`
    fail = () => false
    free = () => 100 * GIB
    duOutput = `${1024 * 1024}\t${installed}\n`
})

afterEach(() => {
    vi.restoreAllMocks()
    vi.clearAllMocks()
    if (mountPoint) fs.rmSync(mountPoint, { recursive: true, force: true })
    fs.chmodSync(apps, 0o755)
    fs.rmSync(root, { recursive: true, force: true })
})

describe('accepts only the installed app', () => {
    it('accepts it, asking the installed helper who runs from it', async () => {
        await expect(checkMacInstall(host(), RELEASE)).resolves.toBeUndefined()
        expect(ran('nvpair-app-updater')).toEqual([
            [path.join(installed, UPDATER), 'processes', '--app', installed]
        ])
        expect(calls.every(call => path.isAbsolute(call[0]))).toBe(true)
    })

    const elsewhere = [
        '/Volumes/PAIR/PAIR.app',
        'Users/someone/Applications/PAIR.app',
        'Applications/PAIR 2.app',
        'private/var/folders/x/AppTranslocation/1234/d/PAIR.app'
    ]
    it.each(elsewhere)('refuses a copy at %s', async location => {
        const bundle = path.resolve(root, location)
        if (bundle.startsWith(root)) makeApp(bundle)
        const execPath = path.join(bundle, 'Contents/MacOS/PAIR')
        await expectReason(checkMacLocation(host({ execPath })), 'location')
        await expectReason(checkMacInstall(host({ execPath }), RELEASE), 'location')
        expect(calls).toEqual([])
    })

    it('refuses an app that is a link', async () => {
        const real = path.join(root, 'PAIR.app')
        fs.renameSync(installed, real)
        fs.symlinkSync(real, installed)
        await expectReason(checkMacLocation(host()), 'location')
    })

    it('refuses a path that only resolves to the installed app', async () => {
        const link = path.join(root, 'link.app')
        fs.symlinkSync(installed, link)
        const execPath = path.join(link, 'Contents/MacOS/PAIR')
        await expectReason(checkMacLocation(host({ execPath })), 'location')
    })

    it('refuses a link at the executable', async () => {
        const execPath = path.join(installed, 'Contents/MacOS/PAIR')
        fs.renameSync(execPath, `${execPath}-real`)
        fs.symlinkSync(`${execPath}-real`, execPath)
        await expectReason(checkMacLocation(host()), 'location')
    })

    it.skipIf(UID === 0)('refuses an Applications folder it cannot write', async () => {
        fs.chmodSync(apps, 0o555)
        await expectReason(checkMacLocation(host()), 'location')
    })

    it('refuses an app owned by another user', async () => {
        await expectReason(checkMacLocation(host({ uid: UID + 1 })), 'location')
    })

    it('does not disclose the expected app path on a location refusal', async () => {
        const error = await expectReason(
            checkMacLocation(host({ applicationsDir: path.join(root, SENTINEL) })),
            'location'
        )
        expect(error.message).not.toContain(SENTINEL)
    })

    it('refuses an Intel Mac', async () => {
        await expectReason(checkMacLocation(host({ arch: 'x64' })), 'location')
    })
})

describe('needs room for a second copy', () => {
    const need = 1.5 * GIB + GIB

    it('accepts exactly enough', async () => {
        free = () => need
        await expect(checkMacInstall(host(), RELEASE)).resolves.toBeUndefined()
        expect(ran('du')).toEqual([['/usr/bin/du', '-sk', installed]])
    })

    it('refuses one byte less', async () => {
        free = () => need - 1
        await expectReason(checkMacInstall(host(), RELEASE), 'disk-space')
    })

    it('refuses when the installed app cannot be measured', async () => {
        duOutput = 'nonsense'
        await expectReason(checkMacInstall(host(), RELEASE), 'disk-space')
    })
})

describe('other processes running from the installed app', () => {
    const tui = 'Resources/cli-bin/nvpair-tui'

    it('names an open terminal, copying nothing', async () => {
        processes = () => `${own(PID, 'MacOS/PAIR')}\n${own(12, tui)}\n`
        await expectReason(checkMacInstall(host(), RELEASE), 'terminal-open')
        expect(ran('ditto')).toEqual([])
        expect(attached()).toEqual([])
    })

    it.each(['MacOS/PAIR', tui])('refuses when another user runs %s', async name => {
        processes = () => `${own(PID, 'MacOS/PAIR')}\n${own(12, name, UID + 1)}\n`
        await expectReason(checkMacInstall(host(), RELEASE), 'other-process')
    })

    it('never treats a failed scan as idle', async () => {
        fail = command => path.basename(command) === 'nvpair-app-updater'
        await expectReason(checkMacInstall(host(), RELEASE), 'helper-failed')
    })

    it.each([
        ['text', 'not-json secret'],
        ['a list', '[1]'],
        ['null', 'null'],
        ['a path elsewhere', JSON.stringify({ pid: 1, uid: UID, path: '/usr/bin/true' })]
    ])('never treats %s as idle', async (_name, line) => {
        processes = () => `${own(PID, 'MacOS/PAIR')}\n${line}\n`
        const error = await expectReason(checkMacInstall(host(), RELEASE), 'helper-failed')
        expect(error.message).not.toContain('secret')
    })

    it.each([
        ['no uid', { uid: undefined }],
        ['a text uid', { uid: String(UID) }],
        ['a fractional uid', { uid: UID + 0.5 }],
        ['no pid', { pid: undefined }],
        ['a text pid', { pid: '11' }],
        ['a fractional pid', { pid: 11.5 }],
        ['a zero pid', { pid: 0 }],
        ['a negative pid', { pid: -11 }]
    ])('refuses a process with %s', async (_name, patch) => {
        const valid = { pid: 11, uid: UID, path: path.join(installed, BROKER) }
        processes = () => `${own(PID, 'MacOS/PAIR')}\n${JSON.stringify({ ...valid, ...patch })}\n`
        await expectReason(checkMacInstall(host(), RELEASE), 'helper-failed')
    })

    it.each([
        ['empty output', () => ''],
        ['a different pid', () => own(PID + 1, 'MacOS/PAIR')],
        ['a different executable', () => own(PID, 'Resources/cli-bin/nvpair-ui-broker')],
        ['a different uid', () => own(PID, 'MacOS/PAIR', UID + 1)]
    ])('refuses when the scan only returns %s', async (_name, listing) => {
        processes = listing
        await expectReason(checkMacInstall(host(), RELEASE), 'helper-failed')
    })
})

describe('staging', () => {
    it('stages a good app', async () => {
        const before = snapshot(installed)
        await expect(stage()).resolves.toBe(staged())
        expect(attached()).toEqual([
            [
                '/usr/bin/hdiutil',
                'attach',
                '-nobrowse',
                '-readonly',
                '-noautoopen',
                '-mountpoint',
                mountPoint,
                dmg
            ]
        ])
        expect(ran('ditto')).toEqual([
            ['/usr/bin/ditto', path.join(mountPoint, 'PAIR.app'), staged()]
        ])
        expect(detached()).toEqual([['/usr/bin/hdiutil', 'detach', mountPoint]])
        expect(fs.existsSync(mountPoint)).toBe(false)
        expect(ran('codesign')).toEqual([
            ['/usr/bin/codesign', '--verify', '--deep', '--strict', staged()]
        ])
        expect(ran('plutil').map(call => call.at(-1))).toEqual(
            Array(2).fill(path.join(staged(), 'Contents/Info.plist'))
        )
        expect(fs.existsSync(path.join(staged(), BROKER))).toBe(true)
        expect(snapshot(installed)).toEqual(before)
    })

    async function expectRejected(reason = 'bad-app'): Promise<void> {
        const before = snapshot(installed)
        await expectReason(stage(), reason)
        expect(fs.readdirSync(apps)).toEqual(['PAIR.app'])
        expect(detached().length).toBeGreaterThan(0)
        expect(fs.existsSync(mountPoint)).toBe(false)
        expect(snapshot(installed)).toEqual(before)
    }

    const bad = (spec: AppSpec) => (mount: string) => makeApp(path.join(mount, 'PAIR.app'), spec)
    const without = (name: string) => (mount: string) => {
        makeApp(path.join(mount, 'PAIR.app'))
        fs.rmSync(path.join(mount, 'PAIR.app', name))
    }
    const images: Array<[string, (mount: string) => void]> = [
        ['another app ID', bad({ id: 'com.example.other' })],
        ['another version', bad({ version: '1.4.2' })],
        ['an Intel executable', bad({ executable: X64 })],
        ['a universal executable', bad({ executable: UNIVERSAL })],
        ['a short executable', bad({ executable: Buffer.from('x') })],
        ['no executable', without('Contents/MacOS/PAIR')],
        ['no broker', without(BROKER)],
        ['no updater', without(UPDATER)]
    ]
    it.each(images)('rejects an image with %s', async (_name, contents) => {
        image = contents
        await expectRejected()
    })

    it.skipIf(process.platform === 'win32').each(['Contents/MacOS/PAIR', BROKER, UPDATER])(
        'rejects non-executable %s',
        async name => {
            image = mount => {
                makeApp(path.join(mount, 'PAIR.app'))
                fs.chmodSync(path.join(mount, 'PAIR.app', name), 0o644)
            }
            await expectRejected()
        }
    )

    const badSources: Array<[string, (mount: string) => void]> = [
        ['no PAIR.app', mount => makeApp(path.join(mount, 'Other.app'))],
        ['another spelling', mount => makeApp(path.join(mount, 'pair.app'))],
        [
            'a link for PAIR.app',
            mount => {
                const good = path.join(root, 'good.app')
                makeApp(good)
                fs.symlinkSync(good, path.join(mount, 'PAIR.app'))
            }
        ]
    ]
    it.each(badSources)('rejects %s before copying', async (_name, contents) => {
        image = contents
        try {
            await expectRejected()
        } finally {
            expect(ran('ditto')).toEqual([])
        }
    })

    it('reports a missing source as bad-app even with little space left', async () => {
        image = () => {}
        free = () => 0
        await expectRejected()
    })

    it.each([
        ['hdiutil', 'opening the image'],
        ['ditto', 'copying'],
        ['codesign', 'checking the seal'],
        ['plutil', "reading the app's information"]
    ])('names the step when %s fails without leaking command output', async (tool, step) => {
        const runWithFailure: StageHost['run'] = (command, args) =>
            path.basename(command) === tool && (tool !== 'hdiutil' || args[0] === 'attach')
                ? Promise.reject(new Error(SENTINEL))
                : run(command, args)
        const error = await expectReason(
            stageMacApp(host({ run: runWithFailure }), RELEASE, dmg, ID),
            'bad-app'
        )
        expect(error.message).toContain(step)
        expect(error.message).not.toContain(SENTINEL)
        expect(error.message).not.toContain(root)
    })

    it.each([
        ['disk-space', 100 * 1024 * 1024 - 1],
        ['bad-app', 100 * 1024 * 1024]
    ])('reports %s when the copy fails with %d bytes free', async (reason, left) => {
        fail = command => path.basename(command) === 'ditto'
        // Removing the partial copy frees the room again.
        free = () => (fs.existsSync(staged()) ? left : 100 * GIB)
        await expectRejected(reason)
    })

    it('reports a failed attach as bad-app even with little space left', async () => {
        fail = (_command, args) => args[0] === 'attach'
        free = () => 0
        await expectRejected()
    })

    it('quietly tries both detaches and removes the empty folder after a failed attach', async () => {
        fail = (_command, args) => args[0] === 'attach' || args[0] === 'detach'
        await expectRejected()
        expect(detached()).toEqual([
            ['/usr/bin/hdiutil', 'detach', mountPoint],
            ['/usr/bin/hdiutil', 'detach', '-force', mountPoint]
        ])
        expect(log.warn).not.toHaveBeenCalled()
    })

    it('warns and leaves the folder intact if a failed attach leaves a mount', async () => {
        fail = (_command, args) => {
            if (args[0] === 'attach') image(mountPoint)
            return args[0] === 'attach' || args[0] === 'detach'
        }
        await expectReason(stage(), 'bad-app')
        expect(detached()).toHaveLength(2)
        expect(fs.existsSync(path.join(mountPoint, 'PAIR.app', BROKER))).toBe(true)
        expect(log.warn).toHaveBeenCalledTimes(1)
        expect(log.warn).toHaveBeenCalledWith(expect.stringContaining('mounted'))
    })

    it('forces a detach that fails once', async () => {
        fail = (_command, args) => args[0] === 'detach' && !args.includes('-force')
        await expect(stage()).resolves.toBe(staged())
        expect(detached()).toEqual([
            ['/usr/bin/hdiutil', 'detach', mountPoint],
            ['/usr/bin/hdiutil', 'detach', '-force', mountPoint]
        ])
        expect(log.warn).toHaveBeenCalled()
        fs.rmSync(mountPoint, { recursive: true, force: true })
    })

    it('keeps a good copy when the image stays mounted, and leaves the image alone', async () => {
        fail = (_command, args) => args[0] === 'detach'
        await expect(stage()).resolves.toBe(staged())
        expect(detached()).toHaveLength(2)
        expect(fs.existsSync(path.join(mountPoint, 'PAIR.app', BROKER))).toBe(true)
        expect(log.warn).toHaveBeenCalledWith(expect.stringContaining('mounted'))
        fs.rmSync(mountPoint, { recursive: true, force: true })
    })

    it.each(['not-an-id', ID.toUpperCase(), '../other'])(
        'rejects invalid id %s before checking paths',
        async id => {
            const lstat = vi.spyOn(fs.promises, 'lstat')
            await expectReason(stageMacApp(host(), RELEASE, dmg, id), 'bad-app')
            expect(lstat).not.toHaveBeenCalled()
            expect(calls).toEqual([])
        }
    )

    it.each(['directory', 'link'])(
        'does not remove a replacement %s after ditto fails',
        async kind => {
            const claimed = path.join(root, 'claimed')
            fail = command => {
                if (path.basename(command) !== 'ditto') return false
                fs.renameSync(staged(), claimed)
                if (kind === 'directory') makeApp(staged())
                else fs.symlinkSync(claimed, staged())
                return true
            }
            await expectReason(stage(), 'bad-app')
            expect(ran('rm')).toEqual([])
            expect(log.warn).toHaveBeenCalledWith(expect.stringContaining('rejected copy'))
            expect(fs.lstatSync(staged()).isSymbolicLink()).toBe(kind === 'link')
        }
    )

    it('redacts filesystem errors from the first staged path probe', async () => {
        vi.spyOn(fs.promises, 'lstat').mockRejectedValueOnce(denied())
        const error = await expectReason(stage(), 'bad-app')
        expect(error.message).toContain('EACCES')
        expect(error.message).not.toContain(SENTINEL)
        expect(calls).toEqual([])
    })

    it.each([
        denied(SENTINEL),
        new MacUpdateError('bad-app', `Verify failed: /${SENTINEL}/PAIR.app`)
    ])('redacts a command error after copying', async failure => {
        const runWithFailure: StageHost['run'] = (command, args) => {
            if (path.basename(command) === 'codesign') return Promise.reject(failure)
            return run(command, args)
        }
        const error = await expectReason(
            stageMacApp(host({ run: runWithFailure }), RELEASE, dmg, ID),
            'bad-app'
        )
        expect(error.message).not.toContain(SENTINEL)
    })

    it('does not discard a replacement folder when the handoff fails after staging', async () => {
        let discard = async () => {}
        await stageMacApp(host(), RELEASE, dmg, ID, releaseCopy => {
            discard = releaseCopy
        })
        fs.renameSync(staged(), path.join(root, 'original-stage'))
        makeApp(staged())
        const before = snapshot(staged())
        await discard()
        expect(ran('rm')).toEqual([])
        expect(snapshot(staged())).toEqual(before)
    })

    it('never touches a folder already at the staged path', async () => {
        makeApp(staged())
        const before = snapshot(staged())
        await expectReason(stage(), 'bad-app')
        expect(snapshot(staged())).toEqual(before)
        expect(calls).toEqual([])
    })

    it('never touches a dangling link at the staged path', async () => {
        fs.symlinkSync(path.join(root, 'nowhere'), staged())
        await expectReason(stage(), 'bad-app')
        expect(fs.readlinkSync(staged())).toBe(path.join(root, 'nowhere'))
        expect(calls).toEqual([])
    })
})

describe('copies left by earlier updates', () => {
    const OLD = 'aaaaaaaaaaaaaaaa'
    const OTHER = 'bbbbbbbbbbbbbbbb'
    const update = (name = ''): string => path.join(data, 'app-update', name)

    // Tests that read a real app-update directory need the Unix owner/mode check.
    const itWithPrivateUpdateDir = it.skipIf(process.getuid === undefined)
    function privateDirectory(dir: string): void {
        fs.mkdirSync(dir, { recursive: true })
        fs.chmodSync(dir, 0o700)
    }
    function record(contents: string): void {
        privateDirectory(update())
        fs.writeFileSync(update('record.json'), contents)
    }
    function backup(id: string): void {
        privateDirectory(update())
        privateDirectory(update(id))
        privateDirectory(update(`${id}/backup`))
    }
    const named = (id: string, schema = 1): string =>
        JSON.stringify({ schema, id, step: 'aborted', stagedApp: staged(id) })

    itWithPrivateUpdateDir(
        'removes copies left by a crash and keeps the one the record names',
        async () => {
            makeApp(staged(OLD))
            makeApp(staged(OTHER))
            record(named(OTHER))
            await stage()
            expect(fs.existsSync(staged(OLD))).toBe(false)
            expect(fs.existsSync(staged(OTHER))).toBe(true)
        }
    )

    it('removes them when there is no record', async () => {
        makeApp(staged(OLD))
        await stage()
        expect(fs.existsSync(staged(OLD))).toBe(false)
    })

    it('does not remove the requested id when it appears during the scan', async () => {
        const real = fs.promises.lstat
        vi.spyOn(fs.promises, 'lstat').mockImplementationOnce(async entry => {
            expect(entry).toBe(staged())
            try {
                return await real(entry)
            } catch (err) {
                makeApp(staged())
                throw err
            }
        })
        await expectReason(stage(), 'bad-app')
        expect(ran('rm')).toEqual([])
        expect(fs.existsSync(path.join(staged(), BROKER))).toBe(true)
        expect(attached()).toEqual([])
    })

    itWithPrivateUpdateDir.each(['record', 'backup'])(
        'rechecks the %s after removing an earlier leftover',
        async protection => {
            makeApp(staged(OLD))
            makeApp(staged(OTHER))
            privateDirectory(update())
            const runWithWrite: StageHost['run'] = async (command, args) => {
                const result = await run(command, args)
                if (path.basename(command) === 'rm' && ran('rm').length === 1) {
                    for (const id of [OLD, OTHER]) {
                        if (!fs.existsSync(staged(id))) continue
                        if (protection === 'record') record(named(id))
                        else backup(id)
                    }
                }
                return result
            }
            await expect(stageMacApp(host({ run: runWithWrite }), RELEASE, dmg, ID)).resolves.toBe(
                staged()
            )
            expect(ran('rm')).toHaveLength(1)
            expect([OLD, OTHER].filter(id => fs.existsSync(staged(id)))).toHaveLength(1)
        }
    )

    itWithPrivateUpdateDir(
        'keeps the old app of an earlier success behind a later aborted record',
        async () => {
            const orphan = 'cccccccccccccccc'
            makeApp(staged(OLD))
            makeApp(staged(orphan))
            backup(OLD)
            record(named(OTHER))
            await stage()
            expect(fs.existsSync(staged(OLD))).toBe(true)
            expect(fs.existsSync(staged(orphan))).toBe(false)
        }
    )

    itWithPrivateUpdateDir.each([
        ['garbled', () => 'not json'],
        ['a list', () => '[]'],
        ['another schema', () => named(OTHER, 2)],
        ['no staged app', () => JSON.stringify({ schema: 1, id: OTHER })],
        ['a bad id', () => named('AAAAAAAAAAAAAAAA')]
    ])('deletes nothing when the record is %s', async (_name, contents) => {
        makeApp(staged(OLD))
        record(contents())
        await stage()
        expect(fs.existsSync(staged(OLD))).toBe(true)
        expect(ran('rm')).toEqual([])
    })

    itWithPrivateUpdateDir(
        'deletes nothing when the staged path contradicts the record id',
        async () => {
            makeApp(staged(OLD))
            record(JSON.stringify({ schema: 1, id: OTHER, stagedApp: staged(ID) }))
            await stage()
            expect(ran('rm')).toEqual([])
        }
    )

    itWithPrivateUpdateDir('deletes nothing when the record links to a readable file', async () => {
        makeApp(staged(OLD))
        const external = path.join(root, 'record.json')
        fs.writeFileSync(external, named(OTHER))
        privateDirectory(update())
        fs.symlinkSync(external, update('record.json'))
        await stage()
        expect(ran('rm')).toEqual([])
    })

    it.each(['dangling link', 'directory link', 'plain file'])(
        'deletes nothing when app-update is a %s',
        async kind => {
            makeApp(staged(OLD))
            const target = path.join(root, 'external-update')
            if (kind === 'plain file') fs.writeFileSync(update(), '')
            else {
                if (kind === 'directory link') privateDirectory(target)
                fs.symlinkSync(target, update())
            }
            await stage()
            expect(ran('rm')).toEqual([])
            expect(log.warn).toHaveBeenCalledWith(expect.stringContaining('update record'))
        }
    )

    it.skipIf(process.getuid === undefined)(
        'keeps leftovers without reading a group-writable app-update',
        async () => {
            makeApp(staged(OLD))
            record(named(OTHER))
            fs.chmodSync(update(), 0o720)
            const readFile = vi.spyOn(fs.promises, 'readFile')
            await stage()
            expect(readFile.mock.calls.map(([file]) => file)).not.toContain(update('record.json'))
            expect(fs.existsSync(staged(OLD))).toBe(true)
            expect(ran('rm')).toEqual([])
        }
    )

    itWithPrivateUpdateDir('deletes nothing when the record cannot be read', async () => {
        makeApp(staged(OLD))
        record(named(OTHER))
        const read = fs.promises.readFile
        vi.spyOn(fs.promises, 'readFile').mockImplementation(async (file, options) => {
            if (file === update('record.json')) throw denied()
            return read(file, options)
        })
        await stage()
        expect(fs.existsSync(staged(OLD))).toBe(true)
        expect(ran('rm')).toEqual([])
    })

    itWithPrivateUpdateDir('deletes nothing when the record is a dangling link', async () => {
        makeApp(staged(OLD))
        privateDirectory(update())
        fs.symlinkSync(path.join(root, 'nowhere'), update('record.json'))
        const readFile = vi.spyOn(fs.promises, 'readFile')
        await stage()
        expect(readFile.mock.calls.map(([file]) => file)).not.toContain(update('record.json'))
        expect(fs.existsSync(staged(OLD))).toBe(true)
    })

    it('keeps links, files, foreign folders and other names', async () => {
        const target = path.join(root, 'target')
        makeApp(target)
        fs.symlinkSync(target, staged(OLD))
        fs.writeFileSync(staged(OTHER), 'file')
        makeApp(staged('cccccccccccccccc'))
        const others = ['.PAIR-update-ABCDEF0123456789.app', '.PAIR-update-abc.app', 'Other.app']
        for (const name of others) makeApp(path.join(apps, name))
        const real = fs.promises.lstat
        vi.spyOn(fs.promises, 'lstat').mockImplementation(async entry => {
            const stat = await real(entry)
            if (entry === staged('cccccccccccccccc')) stat.uid = UID + 1
            return stat
        })
        await stage()
        expect(ran('rm')).toEqual([])
        expect(fs.readdirSync(apps)).toHaveLength(8)
        expect(fs.existsSync(path.join(target, BROKER))).toBe(true)
    })

    itWithPrivateUpdateDir('redacts an error when probing for a retained backup', async () => {
        makeApp(staged(OLD))
        privateDirectory(update())
        const real = fs.promises.lstat
        vi.spyOn(fs.promises, 'lstat').mockImplementation(async entry => {
            if (entry === update(OLD)) throw denied()
            return real(entry)
        })
        await expect(stage()).resolves.toBe(staged())
        expect(ran('rm')).toEqual([])
        expect(log.warn).toHaveBeenCalledWith(expect.stringContaining('EACCES'))
        expect(JSON.stringify(vi.mocked(log.warn).mock.calls)).not.toContain(SENTINEL)
    })

    it('logs a failed clean-up and still stages', async () => {
        makeApp(staged(OLD))
        fail = command => path.basename(command) === 'rm'
        await expect(stage()).resolves.toBe(staged())
        expect(log.warn).toHaveBeenCalledWith(expect.stringContaining('leftover'))
    })
})
