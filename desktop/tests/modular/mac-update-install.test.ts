// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { EventEmitter } from 'events'
import fs from 'fs'
import os from 'os'
import path from 'path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { installMacUpdate } from '@/electron/updater/mac-install'
import { MacUpdateError } from '@/electron/updater/mac-download'

const mocks = vi.hoisted(() => ({
    data: '',
    packaged: true,
    check: vi.fn(),
    verify: vi.fn(),
    stage: vi.fn(),
    run: vi.fn(),
    workers: vi.fn(),
    spawn: vi.fn(),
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
vi.mock('electron-log', () => ({ default: { warn: vi.fn() } }))
vi.mock('child_process', () => ({ spawn: mocks.spawn }))
vi.mock('@/electron/updater/mac-download', async importOriginal => ({
    ...(await importOriginal<typeof import('@/electron/updater/mac-download')>()),
    verifiedCachedDmg: mocks.verify
}))
vi.mock('@/electron/updater/mac-stage', () => ({
    checkMacInstall: mocks.check,
    stageMacApp: mocks.stage,
    macStageHost: () => ({ applicationsDir: '/Applications', dataDir: mocks.data, run: mocks.run })
}))
vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => ({ readWorkersSnapshot: mocks.workers })
}))

const release = { version: '1.4.1', size: 1, sha512: '', url: '' }
const oldId = '0123456789abcdef'
const journal = () => path.join(mocks.data, 'app-update')
const helper = () => path.join(journal(), 'helper')
const record = () => path.join(journal(), 'record.json')
const read = () => JSON.parse(fs.readFileSync(record(), 'utf8'))
const stage = (id: string) => `/Applications/.PAIR-update-${id}.app`
function seed(step: string) {
    fs.mkdirSync(journal(), { mode: 0o700, recursive: true })
    fs.writeFileSync(
        record(),
        JSON.stringify({
            schema: 1,
            id: oldId,
            step,
            reason: '',
            fromVersion: '1.3.9',
            toVersion: '1.4.0',
            installedApp: '/Applications/PAIR.app',
            stagedApp: stage(oldId),
            requiredWorkers: ['scanner', 'proxy', 'node-info', 'settings']
        })
    )
}

class FakeChild extends EventEmitter {
    pid: number | undefined = 9012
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

beforeEach(() => {
    vi.resetAllMocks()
    vi.useFakeTimers()
    Object.defineProperty(process, 'platform', { value: 'darwin' })
    mocks.data = fs.mkdtempSync(path.join(os.tmpdir(), 'pair-install-'))
    mocks.packaged = true
    child = new FakeChild()
    mocks.verify.mockResolvedValue('/fake/image.dmg')
    mocks.stage.mockImplementation(
        (_host, _release, _dmg, id: string, onStaged: (discard: () => Promise<void>) => void) => {
            onStaged(() => mocks.run('/bin/rm', ['-rf', '--', stage(id)]))
            return stage(id)
        }
    )
    mocks.workers.mockResolvedValue([{ name: 'scheduler', state: 'running' }])
    mocks.spawn.mockReturnValue(child)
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
    fs.rmSync(mocks.data, { recursive: true, force: true })
})

async function started() {
    await vi.waitFor(() => expect(mocks.spawn).toHaveBeenCalledTimes(1))
}

describe.skipIf(platformDescriptor?.value === 'win32')('install handoff', () => {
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
        fs.mkdirSync(helper()) // rename cannot overwrite this directory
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
            const result = expect(installMacUpdate(release)).rejects.toMatchObject({
                reason: 'helper-failed'
            })
            await started()
            const { stagedApp } = read()
            child.emit('spawn')
            if (another) child.advance('waiting-for-exit', oldId)
            await vi.advanceTimersByTimeAsync(10_000)
            expect(child.kill).toHaveBeenCalledTimes(1)
            expect(mocks.run).not.toHaveBeenCalled()
            expect(fs.existsSync(record())).toBe(true)
            child.emit('exit', null, 'SIGKILL')
            await result
            expect(mocks.quit).not.toHaveBeenCalled()
            expect(fs.existsSync(record())).toBe(another)
            expect(mocks.run).toHaveBeenCalledWith('/bin/rm', ['-rf', '--', stagedApp])
        }
    )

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
