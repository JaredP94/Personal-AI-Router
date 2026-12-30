// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { createHash } from 'crypto'
import fs from 'fs'
import http from 'http'
import https from 'https'
import os from 'os'
import path from 'path'
import type { UpdateInfo } from 'electron-updater'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
    type MacRelease,
    MacUpdateError,
    cleanOldMacDmgs,
    downloadMacRelease,
    macReleaseFrom,
    verifiedCachedDmg
} from '@/electron/updater/mac-download'
import { DEFAULT_UPDATE_BASE_URL, updateBaseUrl } from '@/shared/utils/update-feed'

const NAME = 'NVPAIR-Setup-1.4.1-arm64.dmg'
const BODY = Buffer.from('a disk image '.repeat(4096))
const sha512 = (data: Buffer): string => createHash('sha512').update(data).digest('base64')

let dir: string
let outside: string
let server: http.Server
let base: string
let requests: string[]
let handler: (req: http.IncomingMessage, res: http.ServerResponse) => void

beforeEach(async () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), 'pair-mac-download-'))
    dir = path.join(root, 'updates')
    outside = path.join(root, 'outside')
    fs.mkdirSync(dir)
    requests = []
    handler = (_req, res) => res.end(BODY)
    server = http.createServer((req, res) => {
        requests.push(req.url ?? '')
        handler(req, res)
    })
    await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve))
    const address = server.address()
    if (!address || typeof address === 'string') throw new Error('no port')
    base = `http://127.0.0.1:${address.port}`
})

afterEach(async () => {
    vi.useRealTimers()
    vi.restoreAllMocks()
    server.closeAllConnections()
    await new Promise(resolve => server.close(resolve))
    fs.rmSync(path.dirname(dir), { recursive: true, force: true })
})

function release(patch: Partial<MacRelease> = {}): MacRelease {
    return {
        version: '1.4.1',
        url: `${base}/v1.4.1/${NAME}`,
        size: BODY.length,
        sha512: sha512(BODY),
        ...patch
    }
}

const finalPath = (): string => path.join(dir, NAME)
const download = (patch: Partial<MacRelease> = {}): Promise<string> =>
    downloadMacRelease(release(patch), dir, () => {})

async function expectReason(promise: Promise<string>, reason: string, message = ''): Promise<void> {
    const error = await promise.then(
        () => null,
        (err: Error) => err
    )
    expect(error).toBeInstanceOf(MacUpdateError)
    expect(error).toMatchObject({ reason, message: expect.stringContaining(message) })
}

describe('accepts only the expected disk image', () => {
    const file = (patch: Partial<UpdateInfo['files'][number]> = {}) => ({
        url: NAME,
        size: 12,
        sha512: sha512(BODY),
        ...patch
    })
    const info = (files: UpdateInfo['files'], version = '1.4.1'): UpdateInfo => ({
        version,
        files,
        path: 'ignored',
        sha512: 'ignored',
        releaseDate: ''
    })
    const from = (updateInfo: UpdateInfo, current = '1.4.0') =>
        macReleaseFrom(updateInfo, current, 'https://example.test/download')

    it('takes the disk image from a list that also has the zip', () => {
        const zip = file({ url: 'NVPAIR-Setup-1.4.1-arm64.zip', size: 99 })
        expect(from(info([zip, file()]))).toEqual({
            version: '1.4.1',
            url: `https://example.test/download/v1.4.1/${NAME}`,
            size: 12,
            sha512: sha512(BODY)
        })
    })

    it('compares versions as numbers', () => {
        const next = info([file({ url: 'NVPAIR-Setup-1.10.0-arm64.dmg' })], '1.10.0')
        expect(from(next, '1.9.0').version).toBe('1.10.0')
    })

    const rejected: Array<[string, UpdateInfo, string?]> = [
        ['no such file', info([file({ url: 'NVPAIR-Setup-1.4.1-x64.dmg' })])],
        ['a path to the name', info([file({ url: `../${NAME}` })])],
        ['a url ending in the name', info([file({ url: `https://elsewhere.test/${NAME}` })])],
        ['missing size', info([file({ size: undefined })])],
        ['zero size', info([file({ size: 0 })])],
        ['fractional size', info([file({ size: 1.5 })])],
        ['unsafe size', info([file({ size: 2 ** 53 })])],
        ['missing sha512', info([file({ sha512: '' })])],
        ['short sha512', info([file({ sha512: Buffer.alloc(63).toString('base64') })])],
        ['hex sha512', info([file({ sha512: 'ab'.repeat(64) })])],
        ['base64url sha512', info([file({ sha512: `${'_'.repeat(85)}w==` })])],
        ['a pre-release', info([file({ url: 'NVPAIR-Setup-1.4.1-beta-arm64.dmg' })], '1.4.1-beta')],
        [
            'a newer pre-release',
            info([file({ url: 'NVPAIR-Setup-2.0.0-beta-arm64.dmg' })], '2.0.0-beta')
        ],
        ['a path as version', info([file()], '../1')],
        ['the same version', info([file()]), '1.4.1'],
        ['an older version', info([file()]), '1.5.0'],
        ['an unreadable current version', info([file()]), '1.4']
    ]
    it.each(rejected)('rejects %s', (_name, updateInfo, current) => {
        expect(() => from(updateInfo, current)).toThrowError(
            expect.objectContaining({ reason: 'bad-release' })
        )
    })
})

describe.skipIf(process.getuid === undefined)('downloads', () => {
    it.each(['before', 'during'])('stops a download aborted %s the transfer', async when => {
        const cancel = new AbortController()
        handler = (_req, res) => {
            res.writeHead(200)
            res.write(BODY.subarray(0, 8), () => cancel.abort())
        }
        if (when === 'before') cancel.abort()
        const aborted = downloadMacRelease(release(), dir, () => {}, cancel.signal)
        await expect(aborted).rejects.toBeInstanceOf(MacUpdateError)
        expect(fs.readdirSync(dir)).toEqual([])
    })

    it('keeps a download that matches', async () => {
        await expect(download()).resolves.toBe(finalPath())
        expect(fs.readFileSync(finalPath()).equals(BODY)).toBe(true)
        expect(fs.statSync(finalPath()).mode & 0o777).toBe(0o600)
        expect(fs.readdirSync(dir)).toEqual([NAME])
        expect(requests).toEqual([`/v1.4.1/${NAME}`])
    })

    it('reports progress against the published size', async () => {
        handler = (_req, res) => {
            res.write(BODY.subarray(0, 10))
            res.end(BODY.subarray(10))
        }
        const seen: number[] = []
        await downloadMacRelease(release(), dir, percent => seen.push(percent))
        expect(seen.at(-1)).toBe(100)
        expect(seen.every(p => p >= 0 && p <= 100)).toBe(true)
    })

    it('reports each whole percent once', async () => {
        const halfway = BODY.length / 2
        const first = Promise.withResolvers<void>()
        const second = Promise.withResolvers<void>()
        const middle = Promise.withResolvers<void>()
        const open = fs.promises.open
        const spy = vi.spyOn(fs.promises, 'open').mockImplementation(async (...args) => {
            const file = await open(...args)
            const writeFile = file.writeFile.bind(file)
            vi.spyOn(file, 'writeFile').mockImplementation(async (...writeArgs) => {
                await writeFile(...writeArgs)
                // Acknowledge a chunk even if it did not generate a progress event.
                const { size } = await file.stat()
                if (size === 10) first.resolve()
                if (size === 20) second.resolve()
                if (size === halfway) middle.resolve()
            })
            return file
        })
        handler = async (_req, res) => {
            res.write(BODY.subarray(0, 10))
            await first.promise
            res.write(BODY.subarray(10, 20))
            await second.promise
            res.write(BODY.subarray(20, halfway))
            await middle.promise
            res.end(BODY.subarray(halfway))
        }
        const seen: number[] = []
        try {
            await downloadMacRelease(release(), dir, percent => seen.push(percent))
        } finally {
            spy.mockRestore()
        }
        expect(seen).toEqual([...new Set(seen)])
        expect(seen[0]).toBe(0)
        expect(seen).toContain(50)
        expect(seen.at(-1)).toBe(100)
    })

    it('counts the stall limit from the last data', async () => {
        vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
        let response: http.ServerResponse | undefined
        let arrived = (): void => {}
        const next = (): Promise<void> => new Promise(resolve => (arrived = resolve))
        handler = (_req, res) => {
            response = res
            res.write(BODY.subarray(0, 10_000))
        }
        let waiting = next()
        const result = downloadMacRelease(release(), dir, () => arrived())
        result.catch(() => {})
        await waiting
        await vi.advanceTimersByTimeAsync(59_000)
        waiting = next()
        response?.write(BODY.subarray(10_000, 20_000))
        await waiting
        await vi.advanceTimersByTimeAsync(59_000)
        response?.end(BODY.subarray(20_000))
        await expect(result).resolves.toBe(finalPath())
    })

    const changed = Buffer.from(BODY)
    changed[100] ^= 1
    it.each([
        ['one changed byte', changed],
        ['one byte short', BODY.subarray(1)],
        ['one byte long', Buffer.concat([BODY, Buffer.from('x')])]
    ])('deletes a download with %s', async (_name, sent) => {
        handler = (_req, res) => res.end(sent)
        await expectReason(download(), 'checksum')
        expect(fs.readdirSync(dir)).toEqual([])
    })

    it('stops reading past the published size', async () => {
        let closed: Promise<unknown> = Promise.resolve()
        handler = (_req, res) => {
            closed = new Promise(resolve => res.on('close', resolve))
            res.write(BODY)
            res.write('x') // Never ends: only the size limit can finish this.
        }
        await expectReason(download(), 'checksum')
        await closed
        expect(fs.readdirSync(dir)).toEqual([])
    })

    it('reports a failed download without touching an earlier good file', async () => {
        fs.writeFileSync(finalPath(), BODY)
        handler = (_req, res) => {
            res.writeHead(200, { 'content-length': BODY.length })
            res.write(BODY.subarray(0, 10), () => res.destroy())
        }
        await expectReason(download(), 'download-failed')
        expect(fs.readdirSync(dir)).toEqual([NAME])
        expect(fs.readFileSync(finalPath()).equals(BODY)).toBe(true)
    })

    it('rejects an error status', async () => {
        handler = (_req, res) => res.writeHead(404).end()
        await expectReason(download(), 'download-failed')
        expect(fs.readdirSync(dir)).toEqual([])
    })

    it('replaces leftovers and links without writing through them', async () => {
        fs.writeFileSync(outside, 'keep')
        fs.symlinkSync(outside, `${finalPath()}.downloading`)
        fs.symlinkSync(outside, finalPath())
        await download()
        expect(fs.readFileSync(outside, 'utf8')).toBe('keep')
        expect(fs.lstatSync(finalPath()).isFile()).toBe(true)
        expect(fs.readdirSync(dir)).toEqual([NAME])
    })

    it.each(['headers', 'the body'])('gives up on a download stalled before %s', async stage => {
        vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
        let arrived = (): void => {}
        const waiting = new Promise<void>(resolve => (arrived = resolve))
        handler = (_req, res) => {
            if (stage === 'headers') arrived()
            else res.write(BODY.subarray(0, 10))
        }
        let settled = false
        const result = expectReason(
            downloadMacRelease(release(), dir, () => arrived()),
            'download-failed',
            'No data arrived for 60 seconds'
        ).finally(() => (settled = true))
        await waiting
        await vi.advanceTimersByTimeAsync(59_999)
        expect(settled).toBe(false)
        await vi.advanceTimersByTimeAsync(1)
        await result
        expect(fs.readdirSync(dir)).toEqual([])
    })

    const redirect = (res: http.ServerResponse, location: string): void => {
        res.writeHead(302, { location }).end()
    }

    it('follows five redirects', async () => {
        handler = (_req, res) =>
            requests.length <= 5 ? redirect(res, `/hop${requests.length}`) : res.end(BODY)
        await expect(download()).resolves.toBe(finalPath())
    })

    it('gives up on a redirect loop', async () => {
        handler = (req, res) => redirect(res, req.url ?? '/')
        await expectReason(download(), 'download-failed')
        expect(requests).toHaveLength(6)
    })

    it.each(['http://192.0.2.1/x', 'file:///etc/hosts', 'http://[nonsense'])(
        'refuses a redirect to %s without naming it',
        async location => {
            const get = vi.spyOn(http, 'get')
            handler = (_req, res) => redirect(res, `${location}?sig=secret`)
            const error = await download().catch((err: Error) => err)
            expect(error).toMatchObject({ reason: 'download-failed' })
            expect(String(error)).not.toContain('secret')
            expect(get).toHaveBeenCalledTimes(1)
        }
    )

    it('refuses a redirect from https to http, even to loopback', async () => {
        const realGet = http.get
        vi.spyOn(https, 'get').mockImplementation((_url, options, callback) => {
            if (typeof options === 'function' || !callback) throw new Error('unexpected call')
            return realGet(`${base}/secure`, options, callback)
        })
        handler = (_req, res) => redirect(res, `${base}/plain`)
        await expectReason(download({ url: `https://127.0.0.1/v1.4.1/${NAME}` }), 'download-failed')
        expect(requests).toEqual(['/secure'])
    })

    it('refuses a plain http address that is not loopback', async () => {
        const get = vi.spyOn(http, 'get')
        await expectReason(download({ url: `http://192.0.2.1/${NAME}` }), 'download-failed')
        expect(get).not.toHaveBeenCalled()
    })
})

describe.skipIf(process.getuid === undefined)('updates directory containment', () => {
    it('refuses a linked directory without deleting its partial or starting the request', async () => {
        fs.renameSync(dir, outside)
        const partial = path.join(outside, `${NAME}.downloading`)
        fs.writeFileSync(partial, 'keep')
        fs.symlinkSync(outside, dir, 'junction')
        await expectReason(download(), 'download-failed')
        expect(requests).toEqual([])
        expect(fs.readFileSync(partial, 'utf8')).toBe('keep')
        expect(fs.readdirSync(outside)).toEqual([`${NAME}.downloading`])
    })

    it('neither cleans, verifies nor downloads into a foreign directory', async () => {
        fs.writeFileSync(finalPath(), BODY)
        const partial = `${finalPath()}.downloading`
        fs.writeFileSync(partial, 'keep')
        const getuid = process.getuid
        const foreign = fs.statSync(dir).uid + 1
        process.getuid = () => foreign
        const { cache, error } = await (async () => {
            try {
                cleanOldMacDmgs(dir, '1.4.1')
                return {
                    cache: await verifiedCachedDmg(release(), dir),
                    error: await download().catch(err => err)
                }
            } finally {
                process.getuid = getuid
            }
        })()
        expect(cache).toBeNull()
        expect(error).toMatchObject({ reason: 'download-failed' })
        expect(requests).toEqual([])
        expect(fs.readFileSync(partial, 'utf8')).toBe('keep')
        expect(fs.readFileSync(finalPath())).toEqual(BODY)
    })

    it('does not expose a raw system error code in the download error', async () => {
        vi.spyOn(fs.promises, 'open').mockRejectedValueOnce(
            Object.assign(new Error('private path'), { code: '/private/path/in-code' })
        )
        await expectReason(download(), 'download-failed', 'Download failed: unknown')
    })
})

describe.skipIf(process.getuid === undefined)('rechecks a cached file', () => {
    it('accepts a file that still matches', async () => {
        fs.writeFileSync(finalPath(), BODY)
        await expect(verifiedCachedDmg(release(), dir)).resolves.toBe(finalPath())
    })

    it('gives null when there is no file', async () => {
        await expect(verifiedCachedDmg(release(), dir)).resolves.toBeNull()
    })

    const damaged = Buffer.from(BODY)
    damaged[0] ^= 1
    it.each([
        ['changed', damaged],
        ['truncated', BODY.subarray(1)]
    ])('deletes a %s file', async (_name, contents) => {
        fs.writeFileSync(finalPath(), contents)
        await expect(verifiedCachedDmg(release(), dir)).resolves.toBeNull()
        expect(fs.readdirSync(dir)).toEqual([])
    })

    it('deletes a link, not its target', async () => {
        fs.writeFileSync(outside, BODY)
        fs.symlinkSync(outside, finalPath())
        await expect(verifiedCachedDmg(release(), dir)).resolves.toBeNull()
        expect(fs.readdirSync(dir)).toEqual([])
        expect(fs.readFileSync(outside).equals(BODY)).toBe(true)
    })

    it('deletes a folder at the path', async () => {
        fs.mkdirSync(path.join(finalPath(), 'inside'), { recursive: true })
        await expect(verifiedCachedDmg(release(), dir)).resolves.toBeNull()
        expect(fs.readdirSync(dir)).toEqual([])
    })

    it.skipIf(process.getuid?.() === 0)('gives null when the file cannot be read', async () => {
        fs.writeFileSync(finalPath(), BODY, { mode: 0o000 })
        await expect(verifiedCachedDmg(release(), dir)).resolves.toBeNull()
    })
})

describe('test feed override', () => {
    it('defaults to the fork releases', () => {
        expect(updateBaseUrl(undefined)).toBe(DEFAULT_UPDATE_BASE_URL)
        expect(DEFAULT_UPDATE_BASE_URL).toBe(
            'https://github.com/JaredP94/Personal-AI-Router/releases/download'
        )
    })

    it.each([
        ['http://127.0.0.1:8080/feed/', 'http://127.0.0.1:8080/feed'],
        ['http://127.9.8.7', 'http://127.9.8.7'],
        ['https://localhost:9/a', 'https://localhost:9/a'],
        ['http://[::1]:8080', 'http://[::1]:8080']
    ])('accepts the loopback address %s', (override, want) => {
        expect(updateBaseUrl(override)).toBe(want)
    })

    it.each([
        '',
        'not a url',
        'https://example.com/releases',
        DEFAULT_UPDATE_BASE_URL,
        'http://127.0.0.1.example.com',
        'http://localhost.example.com',
        'http://192.168.1.4:8080',
        'http://0.0.0.0',
        'http://[::2]',
        'ftp://127.0.0.1',
        'file:///tmp/feed',
        'http://user@127.0.0.1',
        'http://:pass@127.0.0.1',
        'http://127.0.0.1/?a=1',
        'http://127.0.0.1/?',
        'http://127.0.0.1/#x',
        'http://127.0.0.1/#'
    ])('stops the build for %j', override => {
        expect(() => updateBaseUrl(override)).toThrow(/PAIR_UPDATE_BASE_URL/)
    })
})
