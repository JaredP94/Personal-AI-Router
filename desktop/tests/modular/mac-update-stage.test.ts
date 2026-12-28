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
    const write = (name: string, data: string | Buffer): void => {
        fs.mkdirSync(path.dirname(path.join(dir, name)), { recursive: true })
        fs.writeFileSync(path.join(dir, name), data)
    }
    write(
        'Contents/Info.plist',
        JSON.stringify({
            CFBundleIdentifier: spec.id ?? 'com.nvidia.nvpair',
            CFBundleShortVersionString: spec.version ?? '1.4.1'
        })
    )
    write('Contents/MacOS/PAIR', spec.executable ?? ARM64)
    write(BROKER, 'broker')
    write(UPDATER, 'updater')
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
        if (fail(command, args)) {
            fs.writeFileSync(path.join(to, 'partial'), 'x')
            throw rejected()
        }
        fs.cpSync(from, to, { recursive: true, verbatimSymlinks: true })
        return ''
    }
    if (fail(command, args)) throw rejected()
    if (name === 'du') return duOutput
    if (name === 'nvpair-app-updater') return processes()
    if (name === 'hdiutil' && args[0] === 'attach') {
        mountPoint = args[args.indexOf('-mountpoint') + 1]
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
    processes = () => `${own(10, 'MacOS/PAIR')}\n${own(11, 'Resources/cli-bin/nvpair-ui-broker')}\n`
    fail = () => false
    free = () => 100 * GIB
    duOutput = `${1024 * 1024}\t${installed}\n`
})

afterEach(() => {
    vi.restoreAllMocks()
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
        processes = () => `${own(10, 'MacOS/PAIR')}\n${own(12, tui)}\n`
        await expectReason(checkMacInstall(host(), RELEASE), 'terminal-open')
        expect(ran('ditto')).toEqual([])
        expect(attached()).toEqual([])
    })

    it.each(['MacOS/PAIR', tui])('refuses when another user runs %s', async name => {
        processes = () => `${own(10, 'MacOS/PAIR')}\n${own(12, name, UID + 1)}\n`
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
        ['no uid', '{"pid":1,"path":"/x"}'],
        ['a text uid', '{"pid":1,"uid":"501","path":"/x"}'],
        ['no pid', '{"uid":501,"path":"/x"}'],
        ['a path elsewhere', JSON.stringify({ pid: 1, uid: UID, path: '/usr/bin/true' })]
    ])('never treats %s as idle', async (_name, line) => {
        processes = () => `${own(10, 'MacOS/PAIR')}\n${line}\n`
        const error = await expectReason(checkMacInstall(host(), RELEASE), 'helper-failed')
        expect(error.message).not.toContain('secret')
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
        ['no updater', without(UPDATER)],
        ['no PAIR.app', mount => makeApp(path.join(mount, 'Other.app'))],
        ['another spelling', mount => makeApp(path.join(mount, 'pair.app'))],
        ['a link for PAIR.app', mount => fs.symlinkSync(installed, path.join(mount, 'PAIR.app'))]
    ]
    it.each(images)('rejects an image with %s', async (_name, contents) => {
        image = contents
        await expectRejected()
    })

    it.each(['codesign', 'plutil', 'attach'])('rejects when %s fails', async what => {
        fail = (command, args) => path.basename(command) === what || args[0] === what
        await expectRejected()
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

    function record(contents: string): void {
        fs.mkdirSync(update(), { recursive: true })
        fs.writeFileSync(update('record.json'), contents)
    }
    const named = (id: string): string =>
        JSON.stringify({ schema: 1, id, step: 'aborted', stagedApp: staged(id) })

    it('removes copies left by a crash and keeps the one the record names', async () => {
        makeApp(staged(OLD))
        makeApp(staged(OTHER))
        record(named(OTHER))
        await stage()
        expect(fs.existsSync(staged(OLD))).toBe(false)
        expect(fs.existsSync(staged(OTHER))).toBe(true)
    })

    it('removes them when there is no record', async () => {
        makeApp(staged(OLD))
        await stage()
        expect(fs.existsSync(staged(OLD))).toBe(false)
    })

    it('keeps the old app of an earlier success behind a later aborted record', async () => {
        makeApp(staged(OLD))
        fs.mkdirSync(update(`${OLD}/backup`), { recursive: true })
        record(named(OTHER))
        await stage()
        expect(fs.existsSync(staged(OLD))).toBe(true)
    })

    it.each([
        ['garbled', 'not json'],
        ['a list', '[]'],
        ['another schema', JSON.stringify({ schema: 2, id: OTHER, stagedApp: '' })],
        ['no staged app', JSON.stringify({ schema: 1, id: OTHER })],
        ['a bad id', JSON.stringify({ schema: 1, id: '../x', stagedApp: '' })]
    ])('deletes nothing when the record is %s', async (_name, contents) => {
        makeApp(staged(OLD))
        record(contents)
        await stage()
        expect(fs.existsSync(staged(OLD))).toBe(true)
        expect(ran('rm')).toEqual([])
    })

    it('deletes nothing when the record cannot be read', async () => {
        makeApp(staged(OLD))
        fs.mkdirSync(update('record.json'), { recursive: true })
        await stage()
        expect(fs.existsSync(staged(OLD))).toBe(true)
    })

    it('deletes nothing when the record is a dangling link', async () => {
        makeApp(staged(OLD))
        fs.mkdirSync(update(), { recursive: true })
        fs.symlinkSync(path.join(root, 'nowhere'), update('record.json'))
        await stage()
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

    it('logs a failed clean-up and still stages', async () => {
        makeApp(staged(OLD))
        fail = command => path.basename(command) === 'rm'
        await expect(stage()).resolves.toBe(staged())
        expect(log.warn).toHaveBeenCalledWith(expect.stringContaining('leftover'))
    })
})
