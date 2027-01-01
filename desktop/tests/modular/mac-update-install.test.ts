// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { createHash } from 'crypto'
import { EventEmitter } from 'events'
import fs from 'fs'
import os from 'os'
import path from 'path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { installMacUpdate, MacInstallDeclined } from '@/electron/updater/mac-install'
import { macReleaseFrom, MacUpdateError } from '@/electron/updater/mac-download'
import type { StageHost } from '@/electron/updater/mac-stage'
import { handleRemoteUpdateRequest } from '@/electron/updater/remote-update'
import pkg from '@/../package.json'

const mocks = vi.hoisted(() => ({
    data: '',
    packaged: true,
    check: vi.fn(),
    host: vi.fn(),
    verify: vi.fn(),
    stage: vi.fn(),
    run: vi.fn(),
    workers: vi.fn(),
    spawn: vi.fn(),
    reply: vi.fn(),
    quit: vi.fn(),
    exit: vi.fn()
}))
vi.mock('electron', () => ({
    app: {
        get isPackaged() {
            return mocks.packaged
        },
        getPath: () => mocks.data,
        getVersion: () => '1.4.0',
        quit: mocks.quit,
        exit: mocks.exit
    }
}))
vi.mock('electron-log', () => ({ default: { info: vi.fn(), warn: vi.fn() } }))
vi.mock('child_process', () => ({ spawn: mocks.spawn }))
vi.mock('@/electron/updater/mac-download', async importOriginal => ({
    ...(await importOriginal<typeof import('@/electron/updater/mac-download')>()),
    verifiedCachedDmg: mocks.verify
}))
vi.mock('@/electron/updater/mac-stage', () => ({
    checkMacInstall: mocks.check,
    stageMacApp: mocks.stage,
    macStageHost: mocks.host
}))
vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => ({
        readWorkersSnapshot: mocks.workers,
        replyToUpdateRequest: mocks.reply
    })
}))
vi.mock('@/electron/updater', () => ({
    updaterBusy: () => false,
    currentRelease: vi.fn(),
    downloadLost: vi.fn(),
    downloadRemoteRelease: vi.fn(),
    freshLatestVersion: vi.fn(),
    holdRemoteRequest: vi.fn(),
    installRemoteRelease: vi.fn()
}))
vi.mock('@/electron/window', () => ({ showOverviewMessage: vi.fn() }))

const image = Buffer.from('a valid image')
const imageName = 'NVPAIR-Setup-1.4.1-arm64.dmg'
const digest = createHash('sha512').update(image).digest('base64')
const release = macReleaseFrom(
    {
        version: '1.4.1',
        path: imageName,
        sha512: digest,
        releaseDate: '2026-12-28',
        files: [{ url: imageName, size: image.length, sha512: digest }]
    },
    '1.4.0',
    'https://example.test/download'
)
const oldId = '0123456789abcdef'
const journal = () => path.join(mocks.data, 'app-update')
const helper = () => path.join(journal(), 'helper')
const record = () => path.join(journal(), 'record.json')
const read = () => JSON.parse(fs.readFileSync(record(), 'utf8'))
const stage = (id: string) => `/Applications/.PAIR-update-${id}.app`
function seed(step: string, toVersion = '1.4.0') {
    fs.mkdirSync(journal(), { mode: 0o700, recursive: true })
    fs.writeFileSync(
        record(),
        JSON.stringify({
            schema: 1,
            id: oldId,
            step,
            reason: '',
            fromVersion: '1.3.9',
            toVersion,
            installedApp: '/Applications/PAIR.app',
            stagedApp: stage(oldId),
            requiredWorkers: ['scanner', 'proxy', 'node-info', 'settings']
        })
    )
}

class FakeChild extends EventEmitter {
    pid: number | undefined = 9012
    exitCode: number | null = null
    unref = vi.fn()
    kill = vi.fn(() => true)
    advance(step: string, id?: string) {
        const current = read()
        const next = id ? { ...current, id, stagedApp: stage(id), step } : { ...current, step }
        fs.writeFileSync(record(), JSON.stringify(next))
    }
}
let child: FakeChild
const platformDescriptor = Object.getOwnPropertyDescriptor(process, 'platform')
const archDescriptor = Object.getOwnPropertyDescriptor(process, 'arch')
const execPathDescriptor = Object.getOwnPropertyDescriptor(process, 'execPath')

beforeEach(() => {
    vi.resetAllMocks()
    vi.useFakeTimers()
    Object.defineProperty(process, 'platform', { value: 'darwin' })
    Object.defineProperty(process, 'arch', { value: 'arm64' })
    mocks.data = fs.mkdtempSync(path.join(os.tmpdir(), 'pair-install-'))
    mocks.packaged = true
    child = new FakeChild()
    mocks.host.mockImplementation(() => ({
        applicationsDir: '/Applications',
        dataDir: mocks.data,
        run: mocks.run
    }))
    mocks.verify.mockResolvedValue('/fake/image.dmg')
    mocks.stage.mockImplementation(
        (_host, _release, _dmg, id: string, onStaged: (discard: () => Promise<void>) => void) => {
            onStaged(() => mocks.run('/bin/rm', ['-rf', '--', stage(id)]))
            return stage(id)
        }
    )
    mocks.workers.mockResolvedValue([
        {
            name: 'scheduler',
            state: 'running',
            healthy: true,
            attempts: 0,
            restartOnHang: true,
            since: 'now'
        }
    ])
    mocks.spawn.mockReturnValue(child)
    vi.spyOn(process, 'kill').mockImplementation((pid, name) => {
        if (pid === child.pid && name === 0) return true
        throw new Error('Unexpected process signal in install test')
    })
    const readFile = fs.readFileSync
    vi.spyOn(fs, 'readFileSync').mockImplementation((file, options) =>
        file ===
        path.join('/Applications/PAIR.app', 'Contents/Resources/cli-bin/nvpair-app-updater')
            ? Buffer.from('helper bytes')
            : readFile(file, options)
    )
})

afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
    if (platformDescriptor) Object.defineProperty(process, 'platform', platformDescriptor)
    if (archDescriptor) Object.defineProperty(process, 'arch', archDescriptor)
    if (execPathDescriptor) Object.defineProperty(process, 'execPath', execPathDescriptor)
    fs.rmSync(mocks.data, { recursive: true, force: true })
})

async function started() {
    for (let i = 0; i < 20 && mocks.spawn.mock.calls.length === 0; i++) await Promise.resolve()
    expect(mocks.spawn).toHaveBeenCalledOnce()
}

describe.skipIf(platformDescriptor?.value === 'win32')('install handoff', () => {
    const request = () => path.join(journal(), 'request.json')
    const remote = { requestId: 'f'.repeat(32), requestedBy: 'studio' }

    const earlier = { id: oldId, requestId: 'a'.repeat(32), requestedBy: 'studio' }
    const seedRequest = () => fs.writeFileSync(request(), JSON.stringify(earlier), { mode: 0o600 })
    const readRequest = () => JSON.parse(fs.readFileSync(request(), 'utf8'))
    const failSpawn = () =>
        mocks.spawn.mockImplementation(() => {
            throw new Error('spawn failed')
        })

    it('puts back the record it replaced, so an undone version stays refused', async () => {
        seed('needs-attention', pkg.version)
        const before = read()
        failSpawn()
        await expect(installMacUpdate(release)).rejects.toMatchObject({ reason: 'helper-failed' })
        expect(read()).toEqual(before)
        // Only the installed app takes update requests.
        Object.defineProperty(process, 'execPath', {
            value: '/Applications/PAIR.app/Contents/MacOS/PAIR'
        })
        await handleRemoteUpdateRequest({
            requestId: 'b'.repeat(32),
            version: pkg.version,
            requestedBy: '',
            local: true
        })
        expect(mocks.reply).toHaveBeenCalledExactlyOnceWith({
            requestId: 'b'.repeat(32),
            accepted: false,
            reason: 'undone-before'
        })
    })

    it('keeps the earlier record and request when the last answer is no', async () => {
        seed('confirmed')
        seedRequest()
        const before = read()
        const install = installMacUpdate(release, { ...remote, mayContinue: async () => false })
        await expect(install).rejects.toBeInstanceOf(MacInstallDeclined)
        expect(read()).toEqual(before)
        expect(readRequest()).toEqual(earlier)
    })

    it.each([true, false])(
        'aborts before overwriting an unreadable request (record exists: %s)',
        async hasRecord => {
            if (hasRecord) seed('confirmed')
            else fs.mkdirSync(journal(), { mode: 0o700 })
            seedRequest()
            const open = fs.openSync
            vi.spyOn(fs, 'openSync').mockImplementation((file, flags, mode) => {
                if (file === request())
                    throw Object.assign(new Error('read failed'), { code: 'EIO' })
                return open(file, flags, mode)
            })
            const mayContinue = vi.fn(async () => false)
            await expect(
                installMacUpdate(release, { ...remote, mayContinue })
            ).rejects.toMatchObject({
                reason: 'helper-failed'
            })
            expect(mayContinue).not.toHaveBeenCalled()
            expect(readRequest()).toEqual(earlier)
            expect(mocks.spawn).not.toHaveBeenCalled()
            expect(mocks.run).toHaveBeenCalledWith('/bin/rm', expect.arrayContaining(['-rf']))
        }
    )

    it('still treats malformed request content as absent on a decline', async () => {
        seed('confirmed')
        fs.writeFileSync(request(), 'not JSON', { mode: 0o600 })
        const install = installMacUpdate(release, { ...remote, mayContinue: async () => false })
        await expect(install).rejects.toBeInstanceOf(MacInstallDeclined)
        expect(fs.existsSync(request())).toBe(false)
    })

    it('puts back the earlier record and request when the handoff fails', async () => {
        seed('confirmed')
        seedRequest()
        const before = read()
        failSpawn()
        const install = installMacUpdate(release, { ...remote, mayContinue: async () => true })
        await expect(install).rejects.toMatchObject({ reason: 'helper-failed' })
        expect(mocks.spawn).toHaveBeenCalledOnce()
        expect(read()).toEqual(before)
        expect(readRequest()).toEqual(earlier)
    })

    it('leaves no record or request when a failed handoff had none before it', async () => {
        failSpawn()
        const install = installMacUpdate(release, { ...remote, mayContinue: async () => true })
        await expect(install).rejects.toMatchObject({ reason: 'helper-failed' })
        expect(mocks.spawn).toHaveBeenCalledOnce()
        expect(fs.existsSync(record())).toBe(false)
        expect(fs.existsSync(request())).toBe(false)
    })

    it('writes who asked, under the record id, before the last question', async () => {
        let asked: { id: string; recorded: boolean } | undefined
        const install = installMacUpdate(release, {
            ...remote,
            mayContinue: async () => {
                const { id, ...rest } = JSON.parse(fs.readFileSync(request(), 'utf8'))
                expect(rest).toEqual(remote)
                asked = { id, recorded: fs.existsSync(record()) }
                return true
            }
        })
        await started()
        child.emit('spawn')
        child.advance('waiting-for-exit')
        await vi.advanceTimersByTimeAsync(100)
        await install
        expect(asked).toEqual({ id: read().id, recorded: false })
        expect(fs.existsSync(request())).toBe(true)
    })

    it('hands over nothing when the answer is no', async () => {
        const install = installMacUpdate(release, { ...remote, mayContinue: async () => false })
        await expect(install).rejects.toBeInstanceOf(MacInstallDeclined)
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(fs.existsSync(record())).toBe(false)
        expect(fs.existsSync(request())).toBe(false)
        expect(mocks.run).toHaveBeenCalledWith('/bin/rm', expect.arrayContaining(['-rf']))
    })

    it('checks before hashing, stages, copies helper bytes, records, and starts detached before quitting', async () => {
        const install = installMacUpdate(release)
        await started()
        expect(mocks.check.mock.invocationCallOrder[0]).toBeLessThan(
            mocks.verify.mock.invocationCallOrder[0]
        )
        expect(mocks.verify.mock.invocationCallOrder[0]).toBeLessThan(
            mocks.stage.mock.invocationCallOrder[0]
        )
        const prepared = read()
        expect(prepared).toMatchObject({
            schema: 1,
            id: expect.stringMatching(/^[0-9a-f]{16}$/),
            step: 'prepared',
            reason: '',
            fromVersion: '1.4.0',
            toVersion: '1.4.1',
            installedApp: '/Applications/PAIR.app',
            requiredWorkers: ['scanner', 'proxy', 'node-info', 'settings', 'scheduler']
        })
        expect(prepared.stagedApp).toBe(stage(prepared.id))
        expect(fs.readFileSync(helper(), 'utf8')).toBe('helper bytes')
        expect(fs.statSync(journal()).mode & 0o777).toBe(0o700)
        expect(fs.statSync(helper()).mode & 0o777).toBe(0o700)
        expect(fs.statSync(record()).mode & 0o777).toBe(0o600)
        expect(mocks.spawn).toHaveBeenCalledWith(helper(), ['run', '--data-dir', mocks.data], {
            detached: true,
            stdio: 'ignore',
            cwd: '/'
        })
        child.advance('waiting-for-exit')
        await vi.advanceTimersByTimeAsync(500)
        expect(mocks.quit).not.toHaveBeenCalled()
        child.advance('prepared')
        child.emit('spawn')
        await vi.advanceTimersByTimeAsync(500)
        expect(mocks.quit).not.toHaveBeenCalled()
        child.advance('waiting-for-exit')
        await vi.advanceTimersByTimeAsync(500)
        await install
        expect(mocks.quit).toHaveBeenCalledTimes(1)
        expect(mocks.exit).not.toHaveBeenCalled()
    })

    it('ignores a second install while the first is waiting', async () => {
        const first = installMacUpdate(release)
        await started()
        await installMacUpdate(release)
        expect(mocks.stage).toHaveBeenCalledTimes(1)
        child.emit('spawn')
        child.advance('waiting-for-exit')
        await vi.advanceTimersByTimeAsync(500)
        await first
        expect(mocks.quit).toHaveBeenCalledTimes(1)
    })

    it('refuses before even checking when a valid unfinished record exists', async () => {
        seed('waiting-for-exit')
        const before = fs.readFileSync(record())
        await expect(installMacUpdate(release)).rejects.toMatchObject({ reason: 'helper-failed' })
        expect(mocks.check).not.toHaveBeenCalled()
        expect(fs.readFileSync(record())).toEqual(before)
    })

    it('does not replace an unfinished record that appears during preparation', async () => {
        mocks.workers.mockImplementationOnce(async () => {
            seed('waiting-for-exit')
            return []
        })
        // If the safety check regresses, reject at spawn instead of waiting for a fake child.
        mocks.spawn.mockImplementationOnce(() => {
            throw new Error('Should not have spawned')
        })
        await expect(installMacUpdate(release)).rejects.toMatchObject({ reason: 'helper-failed' })
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(read()).toMatchObject({ id: oldId, step: 'waiting-for-exit' })
    })

    it('does not hash the download after a refused Mac check', async () => {
        mocks.check.mockRejectedValueOnce(new MacUpdateError('terminal-open', 'terminal'))
        await expect(installMacUpdate(release)).rejects.toMatchObject({ reason: 'terminal-open' })
        expect(mocks.verify).not.toHaveBeenCalled()
        expect(mocks.stage).not.toHaveBeenCalled()
    })

    it('never stages a download that no longer matches the release', async () => {
        mocks.verify.mockResolvedValueOnce(null)
        mocks.stage.mockRejectedValueOnce(new MacUpdateError('bad-app', 'unexpected staging'))
        const failure = await installMacUpdate(release).catch(err => err)
        expect(mocks.stage).not.toHaveBeenCalled()
        expect(failure).toMatchObject({ reason: 'checksum' })
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(mocks.quit).not.toHaveBeenCalled()
    })

    it('uses a fresh valid update ID on each attempted handoff', async () => {
        mocks.spawn.mockImplementation(() => {
            throw new Error('spawn failed')
        })
        await expect(installMacUpdate(release)).rejects.toMatchObject({ reason: 'helper-failed' })
        await expect(installMacUpdate(release)).rejects.toMatchObject({ reason: 'helper-failed' })
        expect(mocks.stage).toHaveBeenCalledTimes(2)
        const ids = mocks.stage.mock.calls.map(call => call[3])
        expect(ids).toEqual([
            expect.stringMatching(/^[a-f0-9]{16}$/),
            expect.stringMatching(/^[a-f0-9]{16}$/)
        ])
        expect(ids[0]).not.toBe(ids[1])
    })

    it('writes a new helper inode and flushes the prepared file before rename', async () => {
        fs.mkdirSync(journal(), { mode: 0o700 })
        fs.writeFileSync(helper(), 'earlier helper', { mode: 0o700 })
        const prior = fs.openSync(helper(), 'r')
        const synced = vi.spyOn(fs, 'fsyncSync')
        const copy = vi.spyOn(fs, 'copyFileSync')
        const rename = vi.spyOn(fs, 'renameSync')
        try {
            const result = installMacUpdate(release)
            await started()
            expect(fs.readFileSync(prior, 'utf8')).toBe('earlier helper')
            expect(copy).not.toHaveBeenCalled()
            expect(rename.mock.calls.map(([, to]) => to)).toEqual([helper(), record()])
            expect(synced.mock.invocationCallOrder[0]).toBeLessThan(
                rename.mock.invocationCallOrder[0]
            )
            expect(synced.mock.invocationCallOrder[2]).toBeLessThan(
                rename.mock.invocationCallOrder[1]
            )
            expect(rename.mock.invocationCallOrder[1]).toBeLessThan(
                mocks.spawn.mock.invocationCallOrder[0]
            )
            child.emit('spawn')
            child.advance('waiting-for-exit')
            await vi.advanceTimersByTimeAsync(500)
            await result
        } finally {
            fs.closeSync(prior)
        }
    })

    it('keeps an ended record and its backup when staging or helper preparation fails', async () => {
        seed('confirmed')
        const before = fs.readFileSync(record())
        const backup = path.join(journal(), oldId, 'backup')
        fs.mkdirSync(backup, { recursive: true })
        fs.writeFileSync(path.join(backup, 'saved'), 'before')
        mocks.stage.mockRejectedValueOnce(new MacUpdateError('bad-app', 'stage'))
        await expect(installMacUpdate(release)).rejects.toMatchObject({ reason: 'bad-app' })
        vi.spyOn(fs, 'renameSync').mockImplementationOnce(() => {
            throw new Error('copy failed')
        })
        await expect(installMacUpdate(release)).rejects.toMatchObject({ reason: 'helper-failed' })
        expect(mocks.run).toHaveBeenCalledWith('/bin/rm', [
            '-rf',
            '--',
            expect.stringMatching(/^\/Applications\/\.PAIR-update-/)
        ])
        expect(fs.readFileSync(record())).toEqual(before)
        expect(fs.readFileSync(path.join(backup, 'saved'), 'utf8')).toBe('before')
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(mocks.quit).not.toHaveBeenCalled()
    })

    it.each(['spawn error', 'early exit'])('cleans up without quitting on %s', async failure => {
        const result = installMacUpdate(release).catch(err => err)
        await started()
        const { stagedApp } = read()
        if (failure === 'spawn error') {
            child.pid = undefined
            child.emit('error', new Error('not executable'))
        } else {
            child.emit('spawn')
            child.emit('exit', 0)
        }
        await vi.advanceTimersByTimeAsync(100)
        expect(fs.existsSync(record())).toBe(false)
        expect(await result).toMatchObject({ reason: 'helper-failed' })
        expect(mocks.quit).not.toHaveBeenCalled()
        expect(mocks.run).toHaveBeenCalledWith('/bin/rm', ['-rf', '--', stagedApp])
    })

    it.each([false, true])(
        'waits for the child to stop before cleanup (another ID: %s)',
        async another => {
            const result = installMacUpdate(release).catch(err => err)
            await started()
            const { stagedApp } = read()
            child.emit('spawn')
            if (another) child.advance('waiting-for-exit', oldId)
            await vi.advanceTimersByTimeAsync(10_000)
            expect(child.kill).toHaveBeenCalledTimes(1)
            expect(mocks.run).not.toHaveBeenCalled()
            expect(fs.existsSync(record())).toBe(true)
            child.emit('exit', null, 'SIGKILL')
            expect(await result).toMatchObject({ reason: 'helper-failed' })
            expect(mocks.quit).not.toHaveBeenCalled()
            expect(fs.existsSync(record())).toBe(another)
            expect(mocks.run).toHaveBeenCalledWith('/bin/rm', ['-rf', '--', stagedApp])
        }
    )

    it('refuses Intel before any journal access even with an unfinished record', async () => {
        seed('waiting-for-exit')
        Object.defineProperty(process, 'arch', { value: 'x64' })
        const lstat = vi.spyOn(fs, 'lstatSync')
        const open = vi.spyOn(fs, 'openSync')
        const result = await installMacUpdate(release).catch(err => err)
        expect(result).toMatchObject({ reason: 'location' })
        expect(lstat).not.toHaveBeenCalled()
        expect(open).not.toHaveBeenCalled()
    })

    it('refuses a writable app-update directory before looking for its record', async () => {
        seed('confirmed')
        fs.chmodSync(journal(), 0o720)
        const open = vi.spyOn(fs, 'openSync')
        mocks.spawn.mockImplementation(() => {
            throw new Error('unexpected spawn')
        })
        const result = await installMacUpdate(release).catch(err => err)
        expect(result).toMatchObject({ reason: 'helper-failed' })
        expect(open).not.toHaveBeenCalled()
        expect(mocks.check).not.toHaveBeenCalled()
        expect(mocks.stage).not.toHaveBeenCalled()
    })

    it.each(['terminal step', 'exited child', 'PID gone before exit event', 'slow journal read'])(
        'refuses handoff: %s',
        async failure => {
            let fastForward = false
            const now = performance.now.bind(performance)
            vi.spyOn(performance, 'now').mockImplementation(
                () => now() + (fastForward ? 10_000 : 0)
            )
            const result = installMacUpdate(release).catch(err => err)
            await started()
            child.emit('spawn')
            child.advance(failure === 'terminal step' ? 'needs-attention' : 'waiting-for-exit')
            if (failure === 'exited child') child.exitCode = 0
            if (failure === 'PID gone before exit event') {
                vi.mocked(process.kill).mockImplementationOnce(() => {
                    throw Object.assign(new Error('child is gone'), { code: 'ESRCH' })
                })
            }
            if (failure === 'slow journal read') {
                const stat = fs.fstatSync
                vi.spyOn(fs, 'fstatSync').mockImplementation(fd => {
                    fastForward = true
                    return stat(fd)
                })
            }
            await vi.advanceTimersByTimeAsync(10_000)
            child.emit('exit', 0)
            expect(await result).toMatchObject({ reason: 'helper-failed' })
            expect(mocks.quit).not.toHaveBeenCalled()
        }
    )

    it('still accepts a live handoff just before the ten-second deadline', async () => {
        const result = installMacUpdate(release).catch(err => err)
        await started()
        child.emit('spawn')
        await vi.advanceTimersByTimeAsync(9_800)
        child.advance('waiting-for-exit')
        await vi.advanceTimersByTimeAsync(100)
        const quit = mocks.quit.mock.calls.length
        child.emit('exit', 0)
        expect(await result).toBeUndefined()
        expect(quit).toBe(1)
    })

    it('waits ten more seconds and keeps the record and stage if the child cannot be stopped', async () => {
        let settled = false
        const result = installMacUpdate(release)
            .catch(err => err)
            .finally(() => {
                settled = true
            })
        await started()
        child.emit('spawn')
        child.kill.mockReturnValue(false)
        const before = fs.readFileSync(record())
        await vi.advanceTimersByTimeAsync(19_999)
        const settledEarly = settled
        await vi.advanceTimersByTimeAsync(1)
        const settledInTime = settled
        child.emit('exit', 0) // also lets the old unbounded code settle during the red test
        expect(await result).toMatchObject({ reason: 'helper-failed' })
        expect(settledEarly).toBe(false)
        expect(settledInTime).toBe(true)
        expect(fs.existsSync(record())).toBe(true)
        expect(fs.readFileSync(record())).toEqual(before)
        expect(mocks.run).not.toHaveBeenCalled()
        expect(mocks.quit).not.toHaveBeenCalled()
    })

    it('records only the four fixed workers when the broker cannot be read', async () => {
        mocks.workers.mockRejectedValueOnce(new Error('broker closed'))
        const result = installMacUpdate(release)
        await started()
        expect(read().requiredWorkers).toEqual(['scanner', 'proxy', 'node-info', 'settings'])
        child.emit('spawn')
        child.advance('waiting-for-exit')
        await vi.advanceTimersByTimeAsync(500)
        await result
    })
})

describe.skipIf(platformDescriptor?.value === 'win32')('click-time integrity', () => {
    async function offerImage(): Promise<{ dmg: string; host: StageHost }> {
        const { verifiedCachedDmg } = await vi.importActual<
            typeof import('@/electron/updater/mac-download')
        >('@/electron/updater/mac-download')
        const { checkMacInstall } = await vi.importActual<
            typeof import('@/electron/updater/mac-stage')
        >('@/electron/updater/mac-stage')
        const applicationsDir = path.join(fs.realpathSync(mocks.data), 'Applications')
        const execPath = path.join(applicationsDir, 'PAIR.app', 'Contents', 'MacOS', 'PAIR')
        fs.mkdirSync(path.dirname(execPath), { recursive: true })
        fs.writeFileSync(execPath, 'test executable')
        const host: StageHost = {
            execPath,
            arch: 'arm64',
            uid: process.getuid?.() ?? -1,
            pid: process.pid,
            applicationsDir,
            dataDir: mocks.data,
            freeBytes: async () => 2 ** 31,
            run: async command =>
                command === '/usr/bin/du'
                    ? '1\tPAIR.app\n'
                    : JSON.stringify({ uid: process.getuid?.(), pid: process.pid, path: execPath })
        }
        mocks.host.mockReturnValue(host)
        mocks.check.mockImplementation(checkMacInstall)
        mocks.verify.mockImplementation(verifiedCachedDmg)
        const dir = path.join(mocks.data, 'updates')
        fs.mkdirSync(dir)
        const dmg = path.join(dir, imageName)
        fs.writeFileSync(dmg, image)
        expect(await verifiedCachedDmg(release, dir)).toBe(dmg)
        return { dmg, host }
    }

    it('deletes a same-size change after offer instead of staging, spawning or quitting', async () => {
        const { dmg } = await offerImage()
        const changed = Buffer.from(image)
        changed[0] ^= 1
        fs.writeFileSync(dmg, changed)
        mocks.stage.mockRejectedValueOnce(new MacUpdateError('bad-app', 'unexpected staging'))
        const failure = await installMacUpdate(release).catch(err => err)
        expect(failure).toMatchObject({ reason: 'checksum' })
        expect(fs.existsSync(dmg)).toBe(false)
        expect(mocks.stage).not.toHaveBeenCalled()
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(mocks.quit).not.toHaveBeenCalled()
    })

    it('passes exactly the verified image and offered release to staging', async () => {
        const { dmg, host } = await offerImage()
        const install = installMacUpdate(release)
        // The verifier streams the file using real I/O, not the fake clock.
        await vi.waitFor(() => expect(mocks.stage).toHaveBeenCalledOnce())
        const stageCall = mocks.stage.mock.calls[0]
        expect(stageCall?.[0]).toBe(host)
        expect(stageCall?.[1]).toBe(release)
        expect(stageCall?.[2]).toBe(dmg)
        await started()
        child.emit('spawn')
        child.advance('waiting-for-exit')
        await vi.advanceTimersByTimeAsync(100)
        await install
    })
})

describe('non-Mac installation paths', () => {
    it.each([
        ['linux', true],
        ['win32', true],
        ['darwin', false]
    ])('is inert on %s packaged=%s', async (platform, packaged) => {
        Object.defineProperty(process, 'platform', { value: platform })
        mocks.packaged = packaged
        await installMacUpdate(release)
        expect(fs.existsSync(journal())).toBe(false)
        expect(mocks.check).not.toHaveBeenCalled()
    })
})
