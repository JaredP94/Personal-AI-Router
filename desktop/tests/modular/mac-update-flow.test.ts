// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { createHash } from 'crypto'
import fs from 'fs'
import http from 'http'
import os from 'os'
import path from 'path'
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import {
    checkForUpdates,
    downloadUpdate,
    getUpdateStatus,
    initializeUpdater,
    quitAndInstallUpdate
} from '@/electron/updater'
import log from 'electron-log'
import { MacUpdateError } from '@/electron/updater/mac-download'
import { notifyUpdateAvailable } from '@/electron/updater/update-notification'
import { DEFAULT_UPDATE_BASE_URL } from '@/shared/utils/update-feed'
import pkg from '@/../package.json'

const mocks = vi.hoisted(() => {
    const handlers = new Map<string, (info: object) => void>()
    return {
        userData: '',
        handlers,
        setFeedURL: vi.fn(),
        destroyConnector: vi.fn(),
        location: vi.fn((): Promise<void> => Promise.resolve()),
        check: vi.fn(),
        send: vi.fn((_channel: string, _status: { phase: string }): void => {}),
        install: vi.fn((_release: { version: string }): Promise<void> => Promise.resolve())
    }
})

vi.mock('electron', () => ({
    app: { isPackaged: true, getPath: () => mocks.userData },
    BrowserWindow: {
        getAllWindows: () => [{ isDestroyed: () => false, webContents: { send: mocks.send } }]
    }
}))
vi.mock('electron-log', () => ({
    default: { info: vi.fn(), warn: vi.fn(), error: vi.fn(), debug: vi.fn() }
}))
vi.mock('electron-updater', () => ({
    default: {
        autoUpdater: {
            on: (event: string, handler: (info: object) => void) =>
                mocks.handlers.set(event, handler),
            setFeedURL: mocks.setFeedURL,
            checkForUpdates: mocks.check,
            downloadUpdate: vi.fn(),
            quitAndInstall: vi.fn()
        }
    }
}))
vi.mock('@/electron/connector', () => ({ destroyConnector: mocks.destroyConnector }))
vi.mock('@/electron/updater/mac-stage', () => ({
    macStageHost: () => ({}),
    checkMacLocation: mocks.location
}))
vi.mock('@/electron/window', () => ({ showOverviewMessage: vi.fn() }))
vi.mock('@/electron/updater/update-notification', () => ({ notifyUpdateAvailable: vi.fn() }))
vi.mock('@/electron/updater/mac-install', () => ({
    installMacUpdate: mocks.install,
    MacInstallDeclined: class extends Error {}
}))

const BODY = Buffer.from('a disk image '.repeat(1000))
const NEXT = '999.0.0'
const nameOf = (version: string): string => `NVPAIR-Setup-${version}-arm64.dmg`
const platform = Object.getOwnPropertyDescriptor(process, 'platform')

let server: http.Server
let base: string
let requests = 0

beforeAll(async () => {
    server = http.createServer((_req, res) => {
        requests += 1
        res.end(BODY)
    })
    await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve))
    const address = server.address()
    if (!address || typeof address === 'string') throw new Error('no port')
    base = `http://127.0.0.1:${address.port}`
})

afterAll(async () => {
    server.closeAllConnections()
    await new Promise(resolve => server.close(resolve))
})

beforeEach(() => {
    mocks.userData = fs.mkdtempSync(path.join(os.tmpdir(), 'pair-mac-flow-'))
    Object.defineProperty(process, 'platform', { value: 'darwin' })
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval'] })
    vi.stubGlobal('__PAIR_UPDATE_BASE_URL__', base)
    mocks.install.mockImplementation(() => Promise.resolve())
    mocks.location.mockImplementation(() => Promise.resolve())
    mocks.check.mockImplementation(() => Promise.resolve())
    requests = 0
    // The updater's state is module scoped, but each scenario has a new data directory.
    emit('update-not-available', { version: pkg.version })
    vi.clearAllMocks()
})

afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
    if (platform) Object.defineProperty(process, 'platform', platform)
    fs.rmSync(mocks.userData, { recursive: true, force: true })
})

const dmg = (version = NEXT): string => path.join(mocks.userData, 'updates', nameOf(version))
const marker = (): string => path.join(mocks.userData, 'configs', 'pending-update.json')

function cache(contents: Buffer, version = NEXT): void {
    fs.mkdirSync(path.dirname(dmg(version)), { recursive: true })
    fs.writeFileSync(dmg(version), contents)
}

function mark(version = NEXT): void {
    fs.mkdirSync(path.dirname(marker()), { recursive: true })
    fs.writeFileSync(marker(), JSON.stringify({ version }))
}

function emit(event: string, info: object): void {
    mocks.handlers.get(event)?.(info)
}

function start(): void {
    initializeUpdater()
    emit('update-not-available', { version: pkg.version })
}

function offer(version = NEXT, size = BODY.length): void {
    const digest = createHash('sha512').update(BODY).digest('base64')
    emit('update-available', {
        version,
        files: [{ url: nameOf(version), size, sha512: digest }]
    })
}

// Long enough for a cache check of a small file to finish.
async function settle(): Promise<void> {
    vi.useRealTimers()
    await new Promise(resolve => setTimeout(resolve, 100))
}

const phase = (): string => getUpdateStatus().phase
const sentDownloaded = (): number =>
    mocks.send.mock.calls.filter(([, status]) => status.phase === 'downloaded').length
const reaches = (want: string) => vi.waitFor(() => expect(phase()).toBe(want))

// Run with a fresh periodic timer, before the other fake-clock scenarios.
it.skipIf(process.getuid === undefined)(
    'suppresses the periodic check during install and permits retry without another check',
    async () => {
        start()
        await vi.advanceTimersByTimeAsync(5_000)
        expect(mocks.check).toHaveBeenCalledOnce()
        mocks.check.mockClear()
        offer()
        await downloadUpdate()
        let refuse = (): void => {}
        mocks.install.mockImplementationOnce(
            () =>
                new Promise((_resolve, reject) => {
                    refuse = () => reject(new MacUpdateError('terminal-open', 'terminal'))
                })
        )
        const installing = quitAndInstallUpdate()
        expect(getUpdateStatus()).toMatchObject({ phase: 'installing', error: null })
        offer('999.0.1') // A check's delayed event cannot clobber an installation either.
        expect(getUpdateStatus()).toMatchObject({ phase: 'installing', latestVersion: NEXT })
        await vi.advanceTimersByTimeAsync(6 * 60 * 60 * 1_000 - 5_000)
        expect(mocks.check).not.toHaveBeenCalled() // The only attempted check came from the timer.
        await Promise.all([quitAndInstallUpdate(), checkForUpdates(), downloadUpdate()])
        expect(mocks.check).not.toHaveBeenCalled()
        expect(mocks.install).toHaveBeenCalledTimes(1)
        expect(requests).toBe(1)
        refuse()
        await installing
        expect(phase()).toBe('downloaded')
        mocks.install.mockRejectedValueOnce(new MacUpdateError('terminal-open', 'terminal'))
        const retry = quitAndInstallUpdate()
        expect(getUpdateStatus()).toMatchObject({ phase: 'installing', error: null })
        await retry
        expect(mocks.install).toHaveBeenCalledTimes(2)
        emit('update-not-available', { version: pkg.version })
        await vi.advanceTimersByTimeAsync(6 * 60 * 60 * 1_000)
        expect(mocks.check).toHaveBeenCalledOnce()
    }
)

describe.skipIf(process.getuid === undefined)('the cached download at startup', () => {
    it('is not offered on the marker alone, then is offered once verified', async () => {
        cache(BODY)
        mark()
        initializeUpdater()
        await settle()
        await quitAndInstallUpdate()
        expect(mocks.install).not.toHaveBeenCalled()
        expect(sentDownloaded()).toBe(0)
        offer()
        await reaches('downloaded')
        expect(requests).toBe(0)
    })

    it('cleans only the updates folder and keeps only the exact pending image', () => {
        cache(BODY)
        cache(BODY, '999.0.1')
        mark()
        const outside = path.join(mocks.userData, 'outside')
        fs.mkdirSync(outside)
        fs.writeFileSync(path.join(outside, 'keep'), 'data')
        fs.symlinkSync(outside, path.join(path.dirname(dmg()), 'leftover-link'), 'junction')
        fs.mkdirSync(path.join(path.dirname(dmg()), 'leftover-folder'))
        initializeUpdater()
        expect(fs.readdirSync(path.dirname(dmg()))).toEqual([nameOf(NEXT)])
        expect(fs.readFileSync(path.join(outside, 'keep'), 'utf8')).toBe('data')
    })

    it.each([true, false])(
        'does not touch a linked updates folder during cleanup or a pending offer (matches: %s)',
        async matches => {
            const contents = matches ? BODY : BODY.subarray(1)
            const outside = path.join(mocks.userData, 'outside')
            const image = path.join(outside, nameOf(NEXT))
            fs.mkdirSync(outside)
            fs.writeFileSync(path.join(outside, 'keep'), 'data')
            fs.writeFileSync(image, contents)
            fs.symlinkSync(outside, path.dirname(dmg()), 'junction')
            mark()
            initializeUpdater()
            offer()
            await vi.waitFor(() => expect(fs.existsSync(marker())).toBe(false))
            expect(phase()).toBe('available')
            expect(fs.readdirSync(outside).sort()).toEqual([nameOf(NEXT), 'keep'].sort())
            expect(fs.readFileSync(path.join(outside, 'keep'), 'utf8')).toBe('data')
            expect(fs.readFileSync(image)).toEqual(contents)
        }
    )

    it('clears the marker when the installed version is already running', () => {
        cache(BODY, pkg.version)
        mark(pkg.version)
        initializeUpdater()
        expect(fs.existsSync(marker())).toBe(false)
        expect(fs.existsSync(dmg(pkg.version))).toBe(false)
    })

    it('is dropped with its marker when the check fails', async () => {
        cache(BODY.subarray(1))
        mark()
        start()
        offer()
        await vi.waitFor(() => expect(fs.existsSync(marker())).toBe(false))
        expect(phase()).toBe('available')
        expect(fs.existsSync(dmg())).toBe(false)
        expect(notifyUpdateAvailable).toHaveBeenCalledWith(NEXT)
    })

    it('ignores a result overtaken by a newer event', async () => {
        cache(BODY)
        mark()
        start()
        offer()
        offer('999.0.1')
        await settle()
        expect(getUpdateStatus()).toMatchObject({ phase: 'available', latestVersion: '999.0.1' })
    })

    it('ignores a result overtaken by a download', async () => {
        cache(BODY)
        mark()
        start()
        offer()
        await downloadUpdate()
        await settle()
        expect(phase()).toBe('downloaded')
        expect(sentDownloaded()).toBe(1)
        expect(requests).toBe(1)
    })
})

describe('a bad release', () => {
    it('is an error of the check and cannot be downloaded', async () => {
        start()
        offer(NEXT, 0)
        expect(getUpdateStatus()).toMatchObject({
            phase: 'error',
            error: "The update's release information is incomplete. Try again later."
        })
        await downloadUpdate()
        expect(requests).toBe(0)
        expect(phase()).toBe('error')
    })
})

describe.skipIf(process.getuid === undefined)('downloading', () => {
    it('saves a verified file and the marker', async () => {
        start()
        offer()
        await downloadUpdate()
        expect(phase()).toBe('downloaded')
        expect(fs.readFileSync(dmg()).equals(BODY)).toBe(true)
        expect(JSON.parse(fs.readFileSync(marker(), 'utf8'))).toEqual({ version: NEXT })
    })

    it('starts neither the five-second startup check nor a manual check during a download', async () => {
        const location = Promise.withResolvers<void>()
        mocks.location.mockReturnValueOnce(location.promise)
        start()
        offer()
        const download = downloadUpdate()
        await vi.advanceTimersByTimeAsync(5_000)
        await checkForUpdates()
        const duringDownload = mocks.check.mock.calls.length
        location.resolve()
        await download
        expect(duringDownload).toBe(0)
        expect(phase()).toBe('downloaded')
    })

    it.each(['checking-for-update', 'update-available', 'update-not-available', 'error'])(
        'ignores a pending check’s %s and retries a failed download of the same release',
        async event => {
            const location = Promise.withResolvers<void>()
            const metadata = Promise.withResolvers<void>()
            mocks.check.mockReturnValueOnce(metadata.promise)
            mocks.location.mockReturnValueOnce(location.promise)
            start()
            offer()
            const check = checkForUpdates()
            const download = downloadUpdate()
            if (event === 'update-available') offer('999.0.1')
            else
                emit(
                    event,
                    event === 'error'
                        ? new Error('check network request failed')
                        : { version: pkg.version }
                )
            const during = getUpdateStatus()
            location.reject(new MacUpdateError('download-failed', 'transient failure'))
            await download
            metadata.resolve()
            await check
            const failed = getUpdateStatus()
            await downloadUpdate()
            expect(during).toMatchObject({ phase: 'downloading', latestVersion: NEXT, error: null })
            expect(failed).toMatchObject({ phase: 'available', latestVersion: NEXT })
            expect(requests).toBe(1)
            expect(fs.readFileSync(dmg())).toEqual(BODY)
            expect(getUpdateStatus()).toMatchObject({
                phase: 'downloaded',
                latestVersion: NEXT,
                error: null
            })
        }
    )

    it('a rejected check overtaken by a failed download cannot poison its retry', async () => {
        const location = Promise.withResolvers<void>()
        const metadata = Promise.withResolvers<void>()
        mocks.check.mockReturnValueOnce(metadata.promise)
        mocks.location.mockReturnValueOnce(location.promise)
        start()
        offer()
        const check = checkForUpdates()
        const download = downloadUpdate()
        location.reject(new MacUpdateError('download-failed', 'transient failure'))
        await download
        metadata.reject(new Error('late metadata failure'))
        await check
        expect(getUpdateStatus()).toMatchObject({
            phase: 'available',
            latestVersion: NEXT,
            error: "The update couldn't be downloaded. Check your connection and try again."
        })
        await downloadUpdate()
        expect(phase()).toBe('downloaded')
    })

    it('never runs twice at once, even after a newer check', async () => {
        start()
        offer()
        const first = downloadUpdate()
        const second = downloadUpdate()
        offer()
        const third = downloadUpdate()
        await Promise.all([first, second, third])
        expect(requests).toBe(1)
        expect(phase()).toBe('downloaded')
    })
})

describe.skipIf(process.getuid === undefined)('a Mac that cannot be updated', () => {
    it('downloads nothing', async () => {
        mocks.location.mockRejectedValueOnce(new MacUpdateError('location', 'elsewhere'))
        start()
        offer()
        await downloadUpdate()
        expect(requests).toBe(0)
        expect(fs.existsSync(path.dirname(dmg()))).toBe(false)
        expect(getUpdateStatus()).toMatchObject({
            phase: 'available',
            error: 'PAIR can only update itself on Apple Silicon Macs, from the Applications folder, for the user who installed it.'
        })
        await downloadUpdate()
        expect(requests).toBe(1)
        expect(phase()).toBe('downloaded')
    })
})

describe.skipIf(process.getuid === undefined)('a failed cache check', () => {
    it('is logged and blocks no later check or download', async () => {
        cache(BODY)
        mark()
        start()
        const sentinel = 'private-cache-folder-sentinel'
        mocks.send.mockImplementation((_channel, status) => {
            if (status.phase === 'downloaded') {
                throw Object.assign(new Error(`Window gone: /${sentinel}/record.json`), {
                    code: 'EACCES'
                })
            }
        })
        offer()
        await settle()
        expect(log.warn).toHaveBeenCalledWith(expect.stringContaining('Cache check failed'))
        expect(log.warn).toHaveBeenCalledWith(expect.stringContaining('EACCES'))
        expect(JSON.stringify(vi.mocked(log.warn).mock.calls)).not.toContain(sentinel)
        mocks.send.mockImplementation(() => {})
        offer()
        await reaches('downloaded')
        offer()
        await downloadUpdate()
        expect(phase()).toBe('downloaded')
        expect(requests).toBe(1)
    })
})

describe.skipIf(process.getuid === undefined)('overlapping cache checks', () => {
    it('never delete the file a later download wrote', async () => {
        cache(BODY.subarray(1))
        mark()
        start()
        const realRm = fs.promises.rm
        let release = (): void => {}
        const held = new Promise<void>(resolve => (release = resolve))
        let first = true
        const rm = vi.spyOn(fs.promises, 'rm').mockImplementation(async (target, options) => {
            if (first && target === dmg()) {
                first = false
                await held
            }
            return realRm(target, options)
        })
        offer()
        offer()
        const downloading = downloadUpdate()
        await settle()
        release()
        await downloading
        await settle()
        rm.mockRestore()
        expect(fs.existsSync(dmg())).toBe(true)
    })
})

describe.skipIf(process.getuid === undefined)('installing', () => {
    async function downloaded(): Promise<void> {
        start()
        offer()
        await downloadUpdate()
    }

    it('returns to Download update on an install checksum refusal and lets the user retry', async () => {
        await downloaded()
        mocks.install.mockRejectedValueOnce(new MacUpdateError('checksum', 'mismatch'))
        vi.mocked(notifyUpdateAvailable).mockClear()
        await quitAndInstallUpdate()
        expect(getUpdateStatus()).toMatchObject({
            phase: 'available',
            error: "The download didn't match the published checksum and was deleted. Try again."
        })
        expect(fs.existsSync(marker())).toBe(false)
        expect(notifyUpdateAvailable).not.toHaveBeenCalled()
        await downloadUpdate()
        expect(phase()).toBe('downloaded')
    })

    it('does not install an older download once a newer release is offered', async () => {
        await downloaded()
        offer('999.0.1')
        await quitAndInstallUpdate()
        expect(mocks.install).not.toHaveBeenCalled()
    })

    it('quits nothing and keeps the download when this Mac cannot be updated', async () => {
        await downloaded()
        mocks.install.mockRejectedValueOnce(new MacUpdateError('terminal-open', 'terminal'))
        await quitAndInstallUpdate()
        expect(mocks.destroyConnector).not.toHaveBeenCalled()
        expect(getUpdateStatus()).toMatchObject({
            phase: 'downloaded',
            error: 'Quit `nvpair` in Terminal, then try again.'
        })
        expect(log.error).toHaveBeenCalledWith(expect.stringContaining('terminal-open'))
        expect(fs.existsSync(marker())).toBe(true)
        expect(fs.existsSync(dmg())).toBe(true)
        expect(requests).toBe(1)
    })
})

describe('the update feed', () => {
    it('stays on GitHub releases without an override', () => {
        vi.stubGlobal('__PAIR_UPDATE_BASE_URL__', DEFAULT_UPDATE_BASE_URL)
        start()
        expect(mocks.setFeedURL).toHaveBeenLastCalledWith({
            provider: 'github',
            owner: 'JaredP94',
            repo: 'Personal-AI-Router'
        })
    })

    it('reads latest-mac.yml from an override', () => {
        start()
        expect(mocks.setFeedURL).toHaveBeenLastCalledWith({ provider: 'generic', url: base })
    })

    it('ignores an override away from macOS', () => {
        Object.defineProperty(process, 'platform', { value: 'linux' })
        start()
        expect(mocks.setFeedURL).toHaveBeenLastCalledWith(
            expect.objectContaining({ provider: 'github' })
        )
    })
})
