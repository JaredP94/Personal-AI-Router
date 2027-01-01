// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { EventEmitter } from 'events'
import fs from 'fs'
import os from 'os'
import path from 'path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
    handleUnfinishedUpdate,
    confirmUpdateWhenHealthy,
    reportUpdateOutcome
} from '@/electron/updater/mac-recovery'
import {
    currentAppInfo,
    reportInstallAttempt,
    reportMacUpdateGaveUp,
    reportRemoteAttempt
} from '@/electron/updater/app-info'
import { readUpdateRecord } from '@/electron/updater/mac-update-files'
import { requiredWorkers, workersReady } from '@/electron/updater/mac-install'
import type { WorkerStatus } from '@/shared/types/workers'
import type { OverviewMessage } from '@/shared/types/overview'

const mocks = vi.hoisted(() => ({
    data: '',
    version: '1.4.1',
    packaged: true,
    pgrep: vi.fn(),
    spawn: vi.fn(),
    overview: vi.fn((_message: OverviewMessage, delivered?: () => void) => delivered?.())
}))
vi.mock('electron', () => ({
    app: {
        get isPackaged() {
            return mocks.packaged
        },
        getPath: () => mocks.data,
        getVersion: () => mocks.version
    }
}))
vi.mock('electron-log', () => ({ default: { warn: vi.fn() } }))
vi.mock('child_process', () => ({ spawn: mocks.spawn, execFileSync: mocks.pgrep }))
vi.mock('@/electron/window', () => ({
    showOverviewMessage: mocks.overview,
    overviewHasMounted: () => true
}))

const id = '0123456789abcdef'
const other = '1123456789abcdef'
const fixed = ['scanner', 'proxy', 'node-info', 'settings']
const journal = (name = '') => path.join(mocks.data, 'app-update', name)
const helper = () => journal('helper')
// Larger than a JavaScript number holds exactly.
const identities = {
    oldApp: { inode: '18446744073709551615', created: '1798542000123456789' },
    newApp: { inode: '12884901889', created: '0' }
}
const identified = [
    'swapping',
    'opening',
    'confirming',
    'undo-stopping',
    'undo-swapping',
    'undo-restoring'
]
const record = (step: string, reason = '', updateId = id) => ({
    ...(identified.includes(step) ? identities : {}),
    schema: 1,
    id: updateId,
    step,
    reason,
    fromVersion: '1.4.0',
    toVersion: '1.4.1',
    installedApp: '/Applications/PAIR.app',
    stagedApp: `/Applications/.PAIR-update-${updateId}.app`,
    requiredWorkers: [...fixed, 'scheduler']
})
function setJournalAge(name: string, ms: number): void {
    const time = new Date(Date.now() - ms)
    fs.utimesSync(journal(name), time, time)
}
const setRecordAge = (ms: number): void => setJournalAge('record.json', ms)
const save = (step: string, reason = '', updateId = id): void => {
    fs.writeFileSync(journal('record.json'), JSON.stringify(record(step, reason, updateId)))
    setRecordAge(1_000)
}
const noMatch = () => {
    throw Object.assign(new Error('no matches'), { status: 1 })
}
const timedOut = () => {
    throw Object.assign(new Error('timed out'), { code: 'ETIMEDOUT' })
}
const attentionBody =
    "An update didn't finish. The previous app and settings backup may still be available. See “Restoring PAIR by hand” in Known issues before moving any files."
const handle = () => handleUnfinishedUpdate(mocks.data, mocks.version)
const read = (name: string) => JSON.parse(fs.readFileSync(journal(name), 'utf8'))
const running = (name: string, state: WorkerStatus['state'] = 'running'): WorkerStatus => ({
    name,
    state,
    attempts: 0,
    restartOnHang: false,
    healthy: state === 'running',
    since: ''
})
const healthy = () => fixed.map(name => running(name))
const platformDescriptor = Object.getOwnPropertyDescriptor(process, 'platform')
const archDescriptor = Object.getOwnPropertyDescriptor(process, 'arch')
const execPathDescriptor = Object.getOwnPropertyDescriptor(process, 'execPath')
const resourcesPathDescriptor = Object.getOwnPropertyDescriptor(process, 'resourcesPath')

beforeEach(() => {
    vi.resetAllMocks()
    vi.useFakeTimers()
    Object.defineProperty(process, 'platform', { value: 'darwin' })
    Object.defineProperty(process, 'arch', { value: 'arm64' })
    Object.defineProperty(process, 'execPath', {
        value: '/Applications/PAIR.app/Contents/MacOS/PAIR'
    })
    mocks.data = fs.mkdtempSync(path.join(os.tmpdir(), 'pair-recovery-['))
    mocks.packaged = true
    mocks.version = '1.4.1'
    mocks.pgrep.mockImplementation(noMatch)
    mocks.overview.mockImplementation((_message, delivered) => delivered?.())
    mocks.spawn.mockImplementation(() =>
        Object.assign(new EventEmitter(), { pid: 42, unref: vi.fn() })
    )
    fs.mkdirSync(journal(), { mode: 0o700 })
    fs.writeFileSync(helper(), 'helper bytes', { mode: 0o700 })
})

afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
    if (platformDescriptor) Object.defineProperty(process, 'platform', platformDescriptor)
    if (archDescriptor) Object.defineProperty(process, 'arch', archDescriptor)
    if (execPathDescriptor) Object.defineProperty(process, 'execPath', execPathDescriptor)
    if (resourcesPathDescriptor)
        Object.defineProperty(process, 'resourcesPath', resourcesPathDescriptor)
    else Reflect.deleteProperty(process, 'resourcesPath')
    fs.rmSync(mocks.data, { recursive: true, force: true })
})

describe.skipIf(platformDescriptor?.value === 'win32')('recovery startup', () => {
    it.each([
        { updateId: id, requestedBy: 'studio', named: true },
        { updateId: id, requestedBy: '', named: false },
        { updateId: other, requestedBy: 'studio', named: false }
    ])(
        'names who asked ($requestedBy, record $updateId) in the outcome',
        ({ updateId, requestedBy, named }) => {
            save('undone', 'interrupted')
            fs.writeFileSync(
                journal('request.json'),
                JSON.stringify({ id: updateId, requestId: 'f'.repeat(32), requestedBy }),
                { mode: 0o600 }
            )
            reportUpdateOutcome()
            const body = mocks.overview.mock.calls[0]?.[0].body
            expect(body).toBeDefined()
            expect(body?.endsWith(' studio asked for this update.')).toBe(named)
        }
    )

    it('continues without a record, with unreadable JSON, and with an ending', () => {
        expect(handle()).toBe('continue')
        fs.writeFileSync(journal('record.json'), '{')
        expect(handle()).toBe('continue')
        save('confirmed')
        expect(handle()).toBe('continue')
        expect(mocks.spawn).not.toHaveBeenCalled()
    })

    it.each([
        { schema: 2 },
        { step: 'invalid' },
        { reason: 'invalid' },
        { fromVersion: '01.4.0' },
        { fromVersion: '1.4.1' },
        { toVersion: '1.4.1\n' },
        { installedApp: '/tmp/PAIR.app' },
        { stagedApp: '/tmp/new.app' },
        { requiredWorkers: ['scheduler/extra'] }
    ])('does not act on a record with an invalid field: %j', patch => {
        fs.writeFileSync(
            journal('record.json'),
            JSON.stringify({ ...record('swapping'), ...patch })
        )
        expect(handle()).toBe('continue')
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(fs.existsSync(journal('handoff.json'))).toBe(false)
    })

    it.each([...identified, 'confirmed', 'needs-attention'])(
        'keeps both app identities of a record at %s',
        step => {
            fs.writeFileSync(
                journal('record.json'),
                JSON.stringify({ ...record(step), ...identities })
            )
            expect(readUpdateRecord(mocks.data)).toEqual({ ...record(step), ...identities })
        }
    )

    it.each(['prepared', 'waiting-for-exit', 'backing-up', 'aborted', 'undone'])(
        'accepts a record without app identities at %s',
        step => {
            fs.writeFileSync(journal('record.json'), JSON.stringify(record(step)))
            expect(readUpdateRecord(mocks.data)).toEqual(record(step))
        }
    )

    const { oldApp, newApp } = identities
    it.each([
        ['neither identity after the exchange began', 'swapping', {}],
        ['one identity', 'opening', { oldApp }],
        ['one identity on an ending', 'aborted', { newApp }],
        ['identities before the exchange began', 'prepared', identities],
        ['a number', 'opening', { oldApp, newApp: { inode: 7, created: '1' } }],
        ['a zero inode', 'opening', { oldApp, newApp: { inode: '0', created: '1' } }],
        ['a trailing newline', 'opening', { oldApp, newApp: { inode: '7\n', created: '1' } }],
        ['no creation time', 'opening', { oldApp, newApp: { inode: '7' } }],
        ['a null identity', 'aborted', { oldApp: null, newApp: null }]
    ])('rejects a record with %s', (_name, step, apps) => {
        fs.writeFileSync(
            journal('record.json'),
            JSON.stringify({ ...record(step), oldApp: undefined, newApp: undefined, ...apps })
        )
        expect(() => readUpdateRecord(mocks.data)).toThrow('Invalid update record')
    })

    it('does not read a record through a symlink', () => {
        const outside = path.join(mocks.data, 'elsewhere.json')
        fs.writeFileSync(outside, JSON.stringify(record('swapping')))
        fs.symlinkSync(outside, journal('record.json'))
        expect(handle()).toBe('continue')
        expect(mocks.spawn).not.toHaveBeenCalled()
    })

    it('does not act on a valid-looking record beyond the size limit', () => {
        fs.writeFileSync(
            journal('record.json'),
            JSON.stringify({ ...record('swapping'), padding: 'x'.repeat(64 * 1024) })
        )
        expect(handle()).toBe('continue')
        expect(mocks.spawn).not.toHaveBeenCalled()
    })

    it.each(['opening', 'confirming'])('continues at %s and only starts one resume', step => {
        save(step)
        expect(handle()).toBe('continue')
        expect(handle()).toBe('continue')
        expect(mocks.spawn).toHaveBeenCalledExactlyOnceWith(
            helper(),
            ['resume', '--data-dir', mocks.data],
            { detached: true, stdio: 'ignore', cwd: '/' }
        )
        expect(fs.existsSync(journal('handoff.json'))).toBe(false)
    })

    it.each([
        'prepared',
        'waiting-for-exit',
        'backing-up',
        'swapping',
        'undo-stopping',
        'undo-swapping',
        'undo-restoring'
    ])('hands over %s once when no helper is running', step => {
        save(step)
        expect(handle()).toBe('exit')
        expect(read('handoff.json')).toEqual({ id })
        expect(fs.statSync(journal('handoff.json')).mode & 0o777).toBe(0o600)
        expect(mocks.spawn).toHaveBeenCalledTimes(1)
        expect(handle()).toBe('continue')
        expect(mocks.spawn).toHaveBeenCalledTimes(1)
    })

    it('exits on repeated Dock launches without starting another helper or marking the handoff', () => {
        save('swapping')
        mocks.pgrep.mockReturnValue('142\n')
        expect(handle()).toBe('exit')
        expect(handle()).toBe('exit')
        expect(mocks.pgrep).toHaveBeenCalledTimes(2)
        expect(mocks.pgrep).toHaveBeenCalledWith(
            '/usr/bin/pgrep',
            [
                '-U',
                String(process.getuid?.() ?? -1),
                '-u',
                String(process.getuid?.() ?? -1),
                '-f',
                `^${helper().replace('[', '\\[')} (run|resume) --data-dir ${mocks.data.replace('[', '\\[')}$`
            ],
            expect.objectContaining({ timeout: 2_000 })
        )
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(fs.existsSync(journal('handoff.json'))).toBe(false)
    })

    it('looks for a live helper even after an earlier handoff', () => {
        save('swapping')
        fs.writeFileSync(journal('handoff.json'), JSON.stringify({ id }))
        mocks.pgrep.mockReturnValue('142\n')
        expect(handle()).toBe('exit')
        expect(mocks.spawn).not.toHaveBeenCalled()
    })

    it.each([
        ['timeout', timedOut],
        [
            'other exit code',
            () => {
                throw Object.assign(new Error('could not check'), { status: 2 })
            }
        ],
        [
            'could not start',
            () => {
                throw Object.assign(new Error('could not start'), { code: 'ENOENT' })
            }
        ],
        ['successful command without a match', () => '']
    ])(
        'tries twice and exits without marking or resuming a recent restore on %s',
        (_name, probe) => {
            save('undo-restoring')
            fs.writeFileSync(journal('handoff.json'), JSON.stringify({ id: other }))
            mocks.pgrep.mockImplementation(probe)
            expect(handle()).toBe('exit')
            expect(mocks.pgrep).toHaveBeenCalledTimes(2)
            expect(read('handoff.json')).toEqual({ id: other })
            expect(mocks.spawn).not.toHaveBeenCalled()
        }
    )

    it('does not admit startup during an inconclusive recent restore with a spent handoff', () => {
        save('undo-restoring')
        setRecordAge(599_000)
        fs.writeFileSync(journal('handoff.json'), JSON.stringify({ id }))
        setJournalAge('handoff.json', 601_000)
        mocks.pgrep.mockImplementation(timedOut)
        expect(handle()).toBe('exit')
        expect(mocks.spawn).not.toHaveBeenCalled()
    })

    it('does not admit another startup seconds after handing off an old restore', () => {
        save('undo-restoring')
        setRecordAge(601_000)
        expect(handle()).toBe('exit')
        expect(read('handoff.json')).toEqual({ id })
        // Use the actual marker written by the first launch as the clock anchor.
        const markerTime = fs.statSync(journal('handoff.json')).mtimeMs
        vi.setSystemTime(Math.ceil(markerTime) + 3_000)
        const recordTime = fs.statSync(journal('record.json')).mtimeMs
        const rename = vi.spyOn(fs, 'renameSync')
        mocks.pgrep.mockClear().mockImplementation(timedOut)
        expect(handle()).toBe('exit')
        expect(mocks.pgrep).toHaveBeenCalledTimes(2)
        expect(mocks.spawn).toHaveBeenCalledOnce()
        expect(rename).not.toHaveBeenCalled()
        expect(fs.statSync(journal('record.json')).mtimeMs).toBe(recordTime)
        expect(fs.statSync(journal('handoff.json')).mtimeMs).toBe(markerTime)
    })

    it.each(['open', 'fstat', 'read'])(
        'exits without changing files when a fresh handoff fails to %s, then allows expiry',
        failure => {
            save('undo-restoring')
            setRecordAge(601_000)
            const marker = journal('handoff.json')
            fs.writeFileSync(marker, JSON.stringify({ id }))
            setJournalAge('handoff.json', 1_000)
            const snapshot = () =>
                fs
                    .readdirSync(journal())
                    .sort()
                    .map(name => {
                        const file = journal(name)
                        const { ino, mtimeMs } = fs.statSync(file)
                        return { name, ino, mtimeMs, bytes: fs.readFileSync(file) }
                    })
            const before = snapshot()
            const deny = () => {
                throw Object.assign(new Error('cannot read handoff'), { code: 'EACCES' })
            }
            const openFile = fs.openSync
            let injected = false
            const open = vi.spyOn(fs, 'openSync').mockImplementation((file, flags, mode) => {
                if (file === marker && !injected) {
                    injected = true
                    if (failure === 'open') deny()
                    if (failure === 'fstat') vi.spyOn(fs, 'fstatSync').mockImplementationOnce(deny)
                    if (failure === 'read') vi.spyOn(fs, 'readSync').mockImplementationOnce(deny)
                }
                return openFile(file, flags, mode)
            })
            mocks.pgrep.mockImplementation(timedOut)
            expect(handle()).toBe('exit')
            expect(injected).toBe(true)
            expect(mocks.pgrep).toHaveBeenCalledTimes(2)
            expect(mocks.spawn).not.toHaveBeenCalled()
            expect(open.mock.calls.filter(([file]) => file === marker)).toHaveLength(1)
            expect(snapshot()).toEqual(before)

            vi.setSystemTime(Date.now() + 600_000)
            open.mockClear()
            const lstat = vi.spyOn(fs, 'lstatSync')
            expect(handle()).toBe('continue')
            expect(open.mock.calls.filter(([file]) => file === marker)).toHaveLength(1)
            expect(lstat.mock.calls.some(([file]) => file === marker)).toBe(false)
            expect(mocks.spawn).not.toHaveBeenCalled()
            reportUpdateOutcome()
            expect(mocks.overview).toHaveBeenCalledExactlyOnceWith(
                expect.objectContaining({ body: attentionBody }),
                expect.any(Function)
            )
        }
    )

    it('does not exit over recent invalid handoff JSON when a resume cannot start', () => {
        save('undo-restoring')
        setRecordAge(601_000)
        fs.writeFileSync(journal('handoff.json'), '{')
        setJournalAge('handoff.json', 1_000)
        mocks.pgrep.mockImplementation(timedOut)
        mocks.spawn.mockReturnValueOnce(Object.assign(new EventEmitter(), { unref: vi.fn() }))
        expect(handle()).toBe('continue')
        expect(mocks.pgrep).toHaveBeenCalledTimes(2)
        expect(mocks.spawn).toHaveBeenCalledOnce()
        expect(read('handoff.json')).toEqual({ id })
    })

    it('still attempts a handoff after a clear no match even if the old marker cannot be opened', () => {
        save('undo-restoring')
        fs.writeFileSync(journal('handoff.json'), JSON.stringify({ id }))
        const openFile = fs.openSync
        vi.spyOn(fs, 'openSync').mockImplementation((file, flags, mode) => {
            if (file === journal('handoff.json') && typeof flags === 'number')
                throw Object.assign(new Error('cannot open handoff'), { code: 'EACCES' })
            return openFile(file, flags, mode)
        })
        expect(handle()).toBe('exit')
        expect(mocks.pgrep).toHaveBeenCalledOnce()
        expect(mocks.spawn).toHaveBeenCalledOnce()
    })

    it.each([
        ['record.json', -600_000, 'exit'],
        ['record.json', -600_001, 'continue'],
        ['record.json', 600_000, 'continue'],
        ['handoff.json', -600_000, 'exit'],
        ['handoff.json', -600_001, 'continue'],
        ['handoff.json', 599_999, 'exit'],
        ['handoff.json', 600_000, 'continue']
    ])('with two unknown probes and %s age %dms decides %s', (name, age, action) => {
        save('undo-restoring')
        setRecordAge(601_000)
        fs.writeFileSync(journal('handoff.json'), JSON.stringify({ id }))
        setJournalAge('handoff.json', 601_000)
        setJournalAge(name, age)
        mocks.pgrep.mockImplementation(timedOut)
        expect(handle()).toBe(action)
        expect(mocks.pgrep).toHaveBeenCalledTimes(2)
        expect(mocks.spawn).not.toHaveBeenCalled()
    })

    it('does not count recent handoff time for the wrong id', () => {
        save('undo-restoring')
        setRecordAge(601_000)
        fs.writeFileSync(journal('handoff.json'), JSON.stringify({ id: other }))
        setJournalAge('handoff.json', 1_000)
        mocks.pgrep.mockImplementation(timedOut)
        expect(handle()).toBe('exit')
        expect(read('handoff.json')).toEqual({ id })
        expect(mocks.spawn).toHaveBeenCalledOnce()
    })

    it('exits if the record time cannot be read after a successful record read', () => {
        save('undo-restoring')
        setRecordAge(601_000)
        mocks.pgrep.mockImplementation(timedOut)
        const realLstat = fs.lstatSync
        const stat = vi.spyOn(fs, 'lstatSync').mockImplementation(entry => {
            if (entry === journal('record.json'))
                throw Object.assign(new Error(), { code: 'EACCES' })
            return realLstat(entry)
        })
        expect(handle()).toBe('exit')
        expect(mocks.pgrep).toHaveBeenCalledTimes(2)
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(fs.existsSync(journal('handoff.json'))).toBe(false)
        stat.mockRestore()
        expect(handle()).toBe('exit') // A later launch can hand off once the time is readable.
        expect(read('handoff.json')).toEqual({ id })
        expect(mocks.spawn).toHaveBeenCalledOnce()
    })

    it('honors a definitive no match on the retry and hands off', () => {
        save('undo-restoring')
        mocks.pgrep.mockImplementationOnce(timedOut)
        expect(handle()).toBe('exit')
        expect(mocks.pgrep).toHaveBeenCalledTimes(2)
        expect(mocks.spawn).toHaveBeenCalledOnce()
        expect(read('handoff.json')).toEqual({ id })
    })

    it('does not write a handoff if the retry finds the helper', () => {
        save('undo-restoring')
        mocks.pgrep.mockImplementationOnce(timedOut).mockReturnValueOnce('142\n')
        expect(handle()).toBe('exit')
        expect(mocks.pgrep).toHaveBeenCalledTimes(2)
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(fs.existsSync(journal('handoff.json'))).toBe(false)
    })

    it('accepts an owned non-writable directory and restores mode 0700 when writing', () => {
        save('swapping')
        fs.chmodSync(journal(), 0o755)
        expect(handle()).toBe('exit')
        expect(fs.statSync(journal()).mode & 0o777).toBe(0o700)
        expect(read('handoff.json')).toEqual({ id })
    })

    it('uses a new handoff for a different ID', () => {
        save('swapping')
        fs.writeFileSync(journal('handoff.json'), JSON.stringify({ id: other }))
        expect(handle()).toBe('exit')
        expect(read('handoff.json')).toEqual({ id })
    })

    it.each(['link', 'foreign', 'group-writable', 'other-writable'])(
        'ignores an unsafe %s app-update directory',
        kind => {
            save('confirming')
            const getuid = process.getuid
            if (kind === 'link') {
                const elsewhere = path.join(mocks.data, 'elsewhere')
                fs.renameSync(journal(), elsewhere)
                fs.symlinkSync(elsewhere, journal(), 'junction')
            } else if (kind === 'foreign') {
                const foreign = fs.statSync(journal()).uid + 1
                process.getuid = () => foreign
            } else {
                fs.chmodSync(journal(), kind === 'group-writable' ? 0o720 : 0o702)
            }
            const open = vi.spyOn(fs, 'openSync')
            try {
                expect(handle()).toBe('continue')
            } finally {
                process.getuid = getuid
            }
            expect(open).not.toHaveBeenCalled()
            expect(mocks.spawn).not.toHaveBeenCalled()
        }
    )

    it.each([
        'missing',
        'non-executable',
        'group-writable',
        'other-writable',
        'hard link',
        'symbolic link',
        'foreign',
        'directory'
    ])('recreates a %s helper from the running app before resuming', kind => {
        save('confirming')
        if (kind === 'missing') fs.rmSync(helper())
        if (kind === 'non-executable') fs.chmodSync(helper(), 0o600)
        if (kind === 'group-writable') fs.chmodSync(helper(), 0o720)
        if (kind === 'other-writable') fs.chmodSync(helper(), 0o702)
        if (kind === 'hard link') fs.linkSync(helper(), path.join(mocks.data, 'original'))
        if (kind === 'symbolic link') {
            const original = path.join(mocks.data, 'original')
            fs.renameSync(helper(), original)
            fs.symlinkSync(original, helper())
        }
        if (kind === 'foreign') {
            const dir = fs.lstatSync(journal())
            const entry = fs.lstatSync(helper())
            vi.spyOn(fs, 'lstatSync')
                .mockReturnValueOnce(dir)
                .mockReturnValueOnce(dir)
                .mockReturnValueOnce(Object.assign(entry, { uid: entry.uid + 1 }))
        }
        if (kind === 'directory') {
            fs.rmSync(helper())
            fs.mkdirSync(helper())
        }
        const resources = path.join(mocks.data, 'PAIR.app', 'Contents', 'Resources')
        const cliBin = path.join(resources, 'cli-bin')
        fs.mkdirSync(cliBin, { recursive: true })
        fs.writeFileSync(path.join(cliBin, 'nvpair-app-updater'), 'running helper bytes')
        Object.defineProperty(process, 'resourcesPath', { value: resources, configurable: true })
        let executed = ''
        mocks.spawn.mockImplementationOnce(() => {
            executed = fs.readFileSync(helper(), 'utf8')
            return Object.assign(new EventEmitter(), { pid: 42, unref: vi.fn() })
        })
        expect(handle()).toBe('continue')
        expect(mocks.spawn).toHaveBeenCalledOnce()
        expect(executed).toBe('running helper bytes')
        expect(fs.lstatSync(helper()).mode & 0o777).toBe(0o700)
        expect(fs.lstatSync(helper()).nlink).toBe(1)
        if (kind.endsWith(' link'))
            expect(fs.readFileSync(path.join(mocks.data, 'original'), 'utf8')).toBe('helper bytes')
    })

    it('reports needs-attention once if the resume cannot be started', () => {
        save('swapping')
        mocks.spawn.mockReturnValue(Object.assign(new EventEmitter(), { unref: vi.fn() }))
        expect(handle()).toBe('continue')
        reportUpdateOutcome()
        reportUpdateOutcome()
        expect(mocks.overview).toHaveBeenCalledOnce()
        expect(mocks.overview).toHaveBeenCalledWith(
            expect.objectContaining({
                body: attentionBody
            }),
            expect.any(Function)
        )
        expect(read('acknowledged.json')).toEqual({ id, unfinished: true })
        expect(read('record.json').step).toBe('swapping')
    })
})

describe('unsupported recovery paths', () => {
    it.each([
        ['linux', true, 'arm64'],
        ['win32', true, 'arm64'],
        ['darwin', false, 'arm64'],
        ['darwin', true, 'x64']
    ])('never probes app-update on %s packaged=%s arch=%s', async (platform, packaged, arch) => {
        Object.defineProperty(process, 'platform', { value: platform })
        Object.defineProperty(process, 'arch', { value: arch })
        mocks.packaged = packaged
        save('opening')
        const lstat = vi.spyOn(fs, 'lstatSync')
        const open = vi.spyOn(fs, 'openSync')
        const workers = vi.fn(async () => healthy())
        expect(handle()).toBe('continue')
        expect(lstat).not.toHaveBeenCalled()
        expect(open).not.toHaveBeenCalled()
        await confirmUpdateWhenHealthy(workers)
        reportUpdateOutcome()
        expect(lstat).not.toHaveBeenCalled()
        expect(open).not.toHaveBeenCalled()
        expect(workers).not.toHaveBeenCalled()
        expect(mocks.spawn).not.toHaveBeenCalled()
    })
})

describe.skipIf(platformDescriptor?.value === 'win32')('workers and confirmation', () => {
    it('requires the fixed four and only valid names of workers that were running', () => {
        const many = Array.from({ length: 40 }, (_, index) => running(`engine-${index}`))
        expect(
            requiredWorkers([
                running('scheduler'),
                running('engine-manager', 'degraded'),
                running('bad/path'),
                running('a'.repeat(65)),
                running('scanner'),
                ...many
            ])
        ).toEqual([...fixed, 'scheduler', ...many.slice(0, 27).map(worker => worker.name)])
    })

    it('accepts a missing optional worker, but not a missing fixed worker or a degraded or restarting worker', () => {
        const required = [...fixed, 'scheduler']
        expect(workersReady(required, healthy())).toBe(true)
        expect(workersReady(required, healthy().slice(1))).toBe(false)
        expect(workersReady(required, [...healthy(), running('scheduler', 'degraded')])).toBe(false)
        expect(workersReady(required, [...healthy(), running('scheduler', 'restarting')])).toBe(
            false
        )
    })

    it.each(['scanner', 'scheduler'])('requires proof from a present running %s', name => {
        const workers = [...healthy(), running('scheduler')].map(worker =>
            worker.name === name ? { ...worker, healthy: false } : worker
        )
        expect(workersReady([...fixed, 'scheduler'], workers)).toBe(false)
    })

    it.each(['opening', 'confirming'])(
        'retries a broker error and confirms only when healthy at %s',
        async step => {
            save(step)
            const check = vi
                .fn()
                .mockRejectedValueOnce(new Error('RPC failed'))
                .mockResolvedValueOnce(healthy().slice(1))
                .mockResolvedValue(healthy())
            const confirming = confirmUpdateWhenHealthy(check)
            await vi.advanceTimersByTimeAsync(2_000)
            expect(fs.existsSync(journal('confirmed.json'))).toBe(false)
            await vi.advanceTimersByTimeAsync(2_000)
            await confirming
            expect(check).toHaveBeenCalledTimes(3)
            expect(read('confirmed.json')).toEqual({ id, version: '1.4.1' })
            expect(fs.statSync(journal('confirmed.json')).mode & 0o777).toBe(0o600)
        }
    )

    it.each([
        ['confirming', '1.4.0'],
        ['undo-stopping', '1.4.1']
    ])('does not confirm %s from version %s', async (step, version) => {
        save(step)
        mocks.version = version
        const check = vi.fn()
        await confirmUpdateWhenHealthy(check)
        expect(check).not.toHaveBeenCalled()
        expect(fs.existsSync(journal('confirmed.json'))).toBe(false)
    })

    it('does not confirm from another copy of the correct version', async () => {
        save('confirming')
        Object.defineProperty(process, 'execPath', { value: '/tmp/PAIR.app/Contents/MacOS/PAIR' })
        const check = vi.fn(async () => healthy())
        await confirmUpdateWhenHealthy(check)
        expect(check).not.toHaveBeenCalled()
        expect(fs.existsSync(journal('confirmed.json'))).toBe(false)
    })

    it('does not wait beyond the confirmation window for workers to become healthy', async () => {
        save('confirming')
        const check = vi.fn(async () => (performance.now() >= 120_000 ? healthy() : []))
        const confirming = confirmUpdateWhenHealthy(check)
        await vi.advanceTimersByTimeAsync(122_000)
        expect(fs.existsSync(journal('confirmed.json'))).toBe(false)
        await confirming
    })

    it.each([119_999, 120_000])(
        'checks the deadline after a healthy read completing at %dms',
        async duration => {
            save('confirming')
            const response = Promise.withResolvers<WorkerStatus[]>()
            const confirming = confirmUpdateWhenHealthy(() => response.promise)
            await vi.advanceTimersByTimeAsync(duration)
            response.resolve(healthy())
            await confirming
            expect(fs.existsSync(journal('confirmed.json'))).toBe(duration < 120_000)
        }
    )

    it('checks the record again after reading healthy workers', async () => {
        save('confirming')
        const check = vi.fn(async () => {
            save('undo-stopping')
            return healthy()
        })
        await confirmUpdateWhenHealthy(check)
        expect(fs.existsSync(journal('confirmed.json'))).toBe(false)
    })
})

describe.skipIf(platformDescriptor?.value === 'win32')('update outcome', () => {
    it.each([
        ['confirmed', '', 'PAIR was updated to 1.4.1.'],
        [
            'undone',
            'not-confirmed',
            "PAIR 1.4.1 didn't start correctly, so the previous version and its settings were restored. If you just changed paired nodes, check them."
        ],
        ['aborted', 'did-not-quit', "PAIR didn't quit in time, so it wasn't updated."],
        ['aborted', 'swap-failed', "The update was interrupted. PAIR wasn't changed."],
        ['needs-attention', 'restore-failed', attentionBody],
        ['needs-attention', 'unexpected-app', attentionBody]
    ])('shows an existing %s/%s ending once', (step, reason, body) => {
        save(step, reason)
        reportUpdateOutcome()
        reportUpdateOutcome()
        expect(mocks.overview).toHaveBeenCalledExactlyOnceWith(
            expect.objectContaining({ body }),
            expect.any(Function)
        )
        expect(read('acknowledged.json')).toEqual({ id })
    })

    it('honors an acknowledgment left by an earlier app process', () => {
        save('confirmed')
        fs.writeFileSync(journal('acknowledged.json'), JSON.stringify({ id }))
        reportUpdateOutcome()
        expect(mocks.overview).not.toHaveBeenCalled()
    })

    it('follows the unfinished record once a second', async () => {
        save('confirming')
        reportUpdateOutcome()
        save('confirmed')
        await vi.advanceTimersByTimeAsync(999)
        expect(mocks.overview).not.toHaveBeenCalled()
        await vi.advanceTimersByTimeAsync(1)
        expect(mocks.overview).toHaveBeenCalledOnce()
    })

    it('does not acknowledge a queued notice before delivery, including across a restart', async () => {
        mocks.overview.mockImplementation(() => {})
        save('confirmed')
        reportUpdateOutcome()
        expect(mocks.overview).toHaveBeenCalledOnce()
        expect(fs.existsSync(journal('acknowledged.json'))).toBe(false)
        vi.resetModules()
        const restarted = await vi.importActual<typeof import('@/electron/updater/mac-recovery')>(
            '@/electron/updater/mac-recovery'
        )
        restarted.reportUpdateOutcome()
        expect(mocks.overview).toHaveBeenCalledTimes(2)
        expect(fs.existsSync(journal('acknowledged.json'))).toBe(false)
        mocks.overview.mock.calls[1]?.[1]?.()
        expect(read('acknowledged.json')).toEqual({ id })
    })

    it('shows an unfinished notice immediately after a spent handoff and still shows its ending', async () => {
        save('undo-restoring')
        fs.writeFileSync(journal('handoff.json'), JSON.stringify({ id }))
        expect(handle()).toBe('continue')
        expect(mocks.spawn).not.toHaveBeenCalled()
        reportUpdateOutcome()
        expect(mocks.overview).toHaveBeenCalledExactlyOnceWith(
            expect.objectContaining({ body: attentionBody }),
            expect.any(Function)
        )
        expect(read('acknowledged.json')).toEqual({ id, unfinished: true })
        save('undone', 'not-confirmed')
        await vi.advanceTimersByTimeAsync(1_000)
        expect(mocks.overview).toHaveBeenCalledTimes(2)
        expect(mocks.overview).toHaveBeenLastCalledWith(
            expect.objectContaining({ body: expect.stringContaining('were restored') }),
            expect.any(Function)
        )
        expect(read('acknowledged.json')).toEqual({ id })
    })

    it.each(['opening', 'confirming'])(
        'failed resume at %s is quiet until the five-minute limit',
        async step => {
            save(step)
            mocks.spawn.mockReturnValueOnce(Object.assign(new EventEmitter(), { unref: vi.fn() }))
            expect(handle()).toBe('continue')
            reportUpdateOutcome()
            await vi.advanceTimersByTimeAsync(299_999)
            expect(mocks.overview).not.toHaveBeenCalled()
            await vi.advanceTimersByTimeAsync(1)
            expect(mocks.overview).toHaveBeenCalledExactlyOnceWith(
                expect.objectContaining({ body: attentionBody }),
                expect.any(Function)
            )
            expect(read('acknowledged.json')).toEqual({ id, unfinished: true })
            save('confirmed')
            await vi.advanceTimersByTimeAsync(1_000)
            expect(mocks.overview).toHaveBeenCalledOnce()
        }
    )

    it('reports a terminal change even just before the five-minute limit instead of attention', async () => {
        save('confirming')
        fs.writeFileSync(journal('acknowledged.json'), JSON.stringify({ id, unfinished: true }))
        reportUpdateOutcome()
        await vi.advanceTimersByTimeAsync(299_999)
        expect(mocks.overview).not.toHaveBeenCalled()
        save('confirmed')
        await vi.advanceTimersByTimeAsync(1)
        expect(mocks.overview).toHaveBeenCalledExactlyOnceWith(
            expect.objectContaining({ body: 'PAIR was updated to 1.4.1.' }),
            expect.any(Function)
        )
        expect(read('acknowledged.json')).toEqual({ id })
    })
})

describe.skipIf(platformDescriptor?.value === 'win32')('an unreadable record', () => {
    const requestId = 'f'.repeat(32)
    const corrupt = (): void => fs.writeFileSync(journal('record.json'), '{')

    beforeEach(() => {
        reportRemoteAttempt(null)
        reportInstallAttempt()
    })

    it('is installing until it reads, then is followed to its ending and notice', async () => {
        const updateId = '6123456789abcdef'
        corrupt()
        fs.writeFileSync(
            journal('request.json'),
            JSON.stringify({ id: updateId, requestId, requestedBy: 'studio' }),
            { mode: 0o600 }
        )
        reportUpdateOutcome()
        expect(currentAppInfo()).toMatchObject({ updateStep: 'installing' })
        expect(currentAppInfo().requestId).toBeUndefined()
        await vi.advanceTimersByTimeAsync(5_000)
        save('swapping', '', updateId)
        await vi.advanceTimersByTimeAsync(1_000)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'installing', requestId })
        save('confirmed', '', updateId)
        await vi.advanceTimersByTimeAsync(1_000)
        expect(currentAppInfo().updateStep).toBeUndefined()
        expect(mocks.overview).toHaveBeenCalledExactlyOnceWith(
            expect.objectContaining({
                body: 'PAIR was updated to 1.4.1. studio asked for this update.'
            }),
            expect.any(Function)
        )
    })

    it('is confirmed once it reads, resuming the helper', async () => {
        const updateId = '7123456789abcdef'
        corrupt()
        const check = vi.fn(async () => healthy())
        const confirming = confirmUpdateWhenHealthy(check)
        await vi.advanceTimersByTimeAsync(150_000)
        expect(check).not.toHaveBeenCalled()
        save('confirming', '', updateId)
        await vi.advanceTimersByTimeAsync(1_000)
        await confirming
        expect(read('confirmed.json')).toEqual({ id: updateId, version: '1.4.1' })
        expect(mocks.spawn).toHaveBeenCalledOnce()
    })

    it('clears the step when the record turns out to be missing', async () => {
        corrupt()
        reportUpdateOutcome()
        expect(currentAppInfo().updateStep).toBe('installing')
        fs.rmSync(journal('record.json'))
        await vi.advanceTimersByTimeAsync(1_000)
        expect(currentAppInfo().updateStep).toBeUndefined()
        expect(mocks.overview).not.toHaveBeenCalled()
    })

    it('stays clean when the record is missing', () => {
        reportUpdateOutcome()
        expect(currentAppInfo().updateStep).toBeUndefined()
    })

    it('is failed after the five-minute limit', async () => {
        corrupt()
        reportUpdateOutcome()
        await vi.advanceTimersByTimeAsync(299_999)
        expect(currentAppInfo().updateStep).toBe('installing')
        await vi.advanceTimersByTimeAsync(1)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed' })
        expect(currentAppInfo().requestId).toBeUndefined()
    })
})

describe.skipIf(platformDescriptor?.value === 'win32')('a record read late or in part', () => {
    const requestId = 'c'.repeat(32)
    const corrupt = (): void => fs.writeFileSync(journal('record.json'), '{')
    const asked = (updateId: string): void =>
        fs.writeFileSync(
            journal('request.json'),
            JSON.stringify({ id: updateId, requestId, requestedBy: 'studio' }),
            { mode: 0o600 }
        )
    const version = currentAppInfo().version

    beforeEach(() => {
        reportRemoteAttempt(null)
        // A failure is reported once per id in a process, and tests here share one.
        reportMacUpdateGaveUp('earlier-test')
        reportInstallAttempt()
    })

    it('gives the outcome and the confirmation one limit', async () => {
        const updateId = '8123456789abcdef'
        corrupt()
        reportUpdateOutcome()
        await vi.advanceTimersByTimeAsync(5_000)
        const check = vi.fn(async () => healthy())
        let settled = false
        void confirmUpdateWhenHealthy(check).then(() => (settled = true))
        await vi.advanceTimersByTimeAsync(295_000)
        expect(currentAppInfo().updateStep).toBe('failed')
        expect(settled).toBe(true)
        save('confirming', '', updateId)
        await vi.advanceTimersByTimeAsync(5_000)
        expect(check).not.toHaveBeenCalled()
        expect(fs.existsSync(journal('confirmed.json'))).toBe(false)
        expect(mocks.spawn).not.toHaveBeenCalled()
    })

    it('follows a record that reads late for the whole window', async () => {
        const updateId = '9123456789abcdef'
        asked(updateId)
        corrupt()
        reportUpdateOutcome()
        await vi.advanceTimersByTimeAsync(298_000)
        save('confirming', '', updateId)
        await vi.advanceTimersByTimeAsync(1_000)
        await vi.advanceTimersByTimeAsync(100_000)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'installing', requestId })
        fs.writeFileSync(
            journal('record.json'),
            JSON.stringify({
                ...record('confirmed', '', updateId),
                fromVersion: '0.0.1',
                toVersion: version
            })
        )
        await vi.advanceTimersByTimeAsync(1_000)
        expect(currentAppInfo().updateStep).toBeUndefined()
        expect(currentAppInfo().requestId).toBe(requestId)
        expect(mocks.overview).toHaveBeenCalledOnce()
    })

    it('resumes the helper when only the first read at startup failed', async () => {
        const updateId = 'a123456789abcdef'
        corrupt()
        expect(handle()).toBe('continue')
        save('confirming', '', updateId)
        const confirming = confirmUpdateWhenHealthy(async () => healthy())
        reportUpdateOutcome()
        await vi.advanceTimersByTimeAsync(1_000)
        await confirming
        expect(mocks.spawn).toHaveBeenCalledOnce()
    })

    it('keeps the first read for the confirmation when the record stops reading', async () => {
        const updateId = 'c123456789abcdef'
        save('confirming', '', updateId)
        reportUpdateOutcome()
        corrupt()
        await vi.advanceTimersByTimeAsync(5_000)
        const confirming = confirmUpdateWhenHealthy(async () => healthy())
        await vi.advanceTimersByTimeAsync(296_000)
        save('confirming', '', updateId)
        await vi.advanceTimersByTimeAsync(5_000)
        await confirming
        expect(fs.existsSync(journal('confirmed.json'))).toBe(false)
    })

    it('keeps who asked when a later read of the request fails', async () => {
        const updateId = 'd123456789abcdef'
        asked(updateId)
        save('confirming', '', updateId)
        reportUpdateOutcome()
        expect(currentAppInfo()).toMatchObject({ requestId })
        const openFile = fs.openSync
        let failed = false
        vi.spyOn(fs, 'openSync').mockImplementation((file, flags, mode) => {
            if (file === journal('request.json') && !failed) {
                failed = true
                throw Object.assign(new Error('cannot read request'), { code: 'EACCES' })
            }
            return openFile(file, flags, mode)
        })
        fs.writeFileSync(
            journal('record.json'),
            JSON.stringify({
                ...record('confirmed', '', updateId),
                fromVersion: '0.0.1',
                toVersion: version
            })
        )
        await vi.advanceTimersByTimeAsync(1_000)
        expect(currentAppInfo().updateStep).toBeUndefined()
        expect(currentAppInfo().requestId).toBe(requestId)
        expect(mocks.overview.mock.calls[0]?.[0].body).toMatch(/studio asked for this update\.$/)
    })

    it('never hands a late record to the helper', async () => {
        const updateId = 'b123456789abcdef'
        corrupt()
        reportUpdateOutcome()
        save('undo-restoring', '', updateId)
        await vi.advanceTimersByTimeAsync(1_000)
        expect(mocks.pgrep).not.toHaveBeenCalled()
        expect(mocks.spawn).not.toHaveBeenCalled()
        expect(fs.existsSync(journal('handoff.json'))).toBe(false)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'installing' })
    })
})

describe.skipIf(platformDescriptor?.value === 'win32')('an update given up on', () => {
    const requestId = 'f'.repeat(32)
    const later = 'e'.repeat(32)
    const asked = (updateId: string): void =>
        fs.writeFileSync(
            journal('request.json'),
            JSON.stringify({ id: updateId, requestId, requestedBy: 'studio' }),
            { mode: 0o600 }
        )
    const spentHandoff = (updateId: string): void => {
        save('undo-restoring', '', updateId)
        fs.writeFileSync(journal('handoff.json'), JSON.stringify({ id: updateId }))
        expect(handle()).toBe('continue')
    }

    beforeEach(() => {
        reportRemoteAttempt(null)
        reportInstallAttempt()
    })

    it('reports a spent handoff as failed, until the record ends', async () => {
        const updateId = '2123456789abcdef'
        asked(updateId)
        spentHandoff(updateId)
        reportUpdateOutcome()
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', requestId })
        await vi.advanceTimersByTimeAsync(1_000)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', requestId })
        save('confirmed', '', updateId)
        await vi.advanceTimersByTimeAsync(1_000)
        expect(currentAppInfo().updateStep).toBeUndefined()
    })

    it('does not bring back a failure that a later action cleared', async () => {
        const updateId = '5123456789abcdef'
        asked(updateId)
        spentHandoff(updateId)
        reportUpdateOutcome()
        reportInstallAttempt()
        await vi.advanceTimersByTimeAsync(2_000)
        expect(currentAppInfo().updateStep).toBeUndefined()
    })

    it('reports failed at the five-minute limit, and lets a later request show', async () => {
        const updateId = '3123456789abcdef'
        asked(updateId)
        save('confirming', '', updateId)
        mocks.spawn.mockReturnValueOnce(Object.assign(new EventEmitter(), { unref: vi.fn() }))
        handle()
        reportUpdateOutcome()
        await vi.advanceTimersByTimeAsync(299_999)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'installing', requestId })
        await vi.advanceTimersByTimeAsync(1)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', requestId })
        reportRemoteAttempt({ requestId: later, step: 'waiting' })
        expect(currentAppInfo()).toMatchObject({ updateStep: 'waiting', requestId: later })
    })

    it('names no request when none asked for it', () => {
        spentHandoff('4123456789abcdef')
        reportUpdateOutcome()
        expect(currentAppInfo().updateStep).toBe('failed')
        expect(currentAppInfo().requestId).toBeUndefined()
    })
})
