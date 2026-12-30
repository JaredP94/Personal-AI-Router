// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { createHash } from 'crypto'
import fs from 'fs'
import http from 'http'
import https from 'https'
import path from 'path'
import type { UpdateInfo } from 'electron-updater'
import { systemErrorCode } from '@/electron/updater/system-error-code'
import { isLoopbackHost } from '@/shared/utils/update-feed'

export interface MacRelease {
    version: string
    url: string
    size: number
    sha512: string
}

type MacUpdateReason =
    | 'bad-release'
    | 'download-failed'
    | 'checksum'
    | 'location'
    | 'disk-space'
    | 'terminal-open'
    | 'other-process'
    | 'bad-app'
    | 'helper-failed'

export class MacUpdateError extends Error {
    readonly reason: MacUpdateReason

    constructor(reason: MacUpdateReason, message: string) {
        super(message)
        this.name = 'MacUpdateError'
        this.reason = reason
    }
}

const VERSION = /^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$(?!\s)/
const MAX_REDIRECTS = 5
const REDIRECT_STATUSES = [301, 302, 303, 307, 308]
const STALL_TIMEOUT_MS = 60_000

const dmgName = (version: string): string => `NVPAIR-Setup-${version}-arm64.dmg`

export const getMacUpdatesDir = (dataDir: string): string => path.join(dataDir, 'updates')

function updatesDirectory(dir: string): 'owned' | 'missing' | 'unsafe' {
    const stat = fs.lstatSync(dir, { throwIfNoEntry: false })
    if (!stat) return 'missing'
    return stat.isDirectory() && stat.uid === process.getuid?.() ? 'owned' : 'unsafe'
}

export function cleanOldMacDmgs(dir: string, pendingVersion: string | null): void {
    if (updatesDirectory(dir) !== 'owned') return
    const pending = pendingVersion && VERSION.test(pendingVersion) ? dmgName(pendingVersion) : null
    let failed = false
    for (const name of fs.readdirSync(dir)) {
        const entry = path.join(dir, name)
        try {
            if (name === pending && fs.lstatSync(entry, { throwIfNoEntry: false })?.isFile())
                continue
            fs.rmSync(entry, { recursive: true, force: true })
        } catch {
            failed = true
        }
    }
    if (failed) throw new Error('Could not remove every old download')
}

function isNewer(version: string, current: string): boolean {
    const [a, b] = [version, current].map(v => v.split('.').map(Number))
    const differs = a.findIndex((part, i) => part !== b[i])
    return differs >= 0 && a[differs] > b[differs]
}

/** Takes the disk image for Apple Silicon from the release's `latest-mac.yml`. */
export function macReleaseFrom(
    info: UpdateInfo,
    currentVersion: string,
    baseUrl: string
): MacRelease {
    const bad = (why: string): MacUpdateError => new MacUpdateError('bad-release', why)
    const { version } = info
    if (!VERSION.test(version) || !VERSION.test(currentVersion)) throw bad('Unexpected version')
    if (!isNewer(version, currentVersion)) throw bad('Not a newer version')
    const name = dmgName(version)
    const file = info.files.find(candidate => candidate.url === name)
    if (!file) throw bad(`The release has no ${name}`)
    const { size, sha512 } = file
    if (size === undefined || !Number.isSafeInteger(size) || size <= 0) throw bad('Bad size')
    const digest = Buffer.from(String(sha512), 'base64')
    if (digest.length !== 64 || digest.toString('base64') !== sha512) throw bad('Bad checksum')
    return { version, url: `${baseUrl}/v${version}/${name}`, size, sha512 }
}

const isLoopbackHttp = (url: URL): boolean =>
    url.protocol === 'http:' && isLoopbackHost(url.hostname)

function get(url: URL, signal: AbortSignal): Promise<http.IncomingMessage> {
    const client = url.protocol === 'https:' ? https : http
    const headers = {
        'User-Agent': 'Personal-AI-Router-Updater',
        Accept: 'application/octet-stream'
    }
    return new Promise((resolve, reject) => {
        client.get(url, { signal, headers }, resolve).on('error', reject)
    })
}

// Errors here never name a redirect address: it holds a signed link.
async function openResponse(
    start: string,
    signal: AbortSignal,
    alive: () => void
): Promise<http.IncomingMessage> {
    const failed = (why: string): MacUpdateError => new MacUpdateError('download-failed', why)
    let url = new URL(start)
    const testFeed = isLoopbackHttp(url)
    for (let redirects = 0; ; redirects++) {
        if (url.protocol !== 'https:' && !(testFeed && isLoopbackHttp(url))) {
            throw failed('Refused an insecure download address')
        }
        const response = await get(url, signal)
        alive()
        const status = response.statusCode ?? 0
        if (status === 200) return response
        response.destroy()
        const { location } = response.headers
        if (!REDIRECT_STATUSES.includes(status) || !location) {
            throw failed(`Download failed: HTTP ${status}`)
        }
        if (redirects === MAX_REDIRECTS) throw failed('Too many redirects')
        url = new URL(location, url)
    }
}

async function receive(
    release: MacRelease,
    file: fs.promises.FileHandle,
    onProgress: (percent: number) => void,
    signal?: AbortSignal
): Promise<void> {
    const mismatch = (): MacUpdateError =>
        new MacUpdateError('checksum', 'The download does not match the published release')
    const stall = new AbortController()
    let timer = setTimeout(() => stall.abort(), STALL_TIMEOUT_MS)
    const alive = (): void => {
        clearTimeout(timer)
        timer = setTimeout(() => stall.abort(), STALL_TIMEOUT_MS)
    }
    const abort = (): void => stall.abort()
    signal?.addEventListener('abort', abort)
    if (signal?.aborted) abort()
    try {
        const response = await openResponse(release.url, stall.signal, alive)
        const hash = createHash('sha512')
        let received = 0
        let reported = -1
        // Reading only after each write keeps a slow disk from buffering the image.
        for await (const chunk of response) {
            alive()
            received += chunk.length
            if (received > release.size) throw mismatch()
            hash.update(chunk)
            await file.writeFile(chunk)
            const percent = Math.floor((received / release.size) * 100)
            if (percent !== reported) {
                reported = percent
                onProgress(percent)
            }
        }
        if (received !== release.size || hash.digest('base64') !== release.sha512) {
            throw mismatch()
        }
    } catch (err) {
        if (!stall.signal.aborted) throw err
        throw new MacUpdateError('download-failed', 'No data arrived for 60 seconds')
    } finally {
        clearTimeout(timer)
        signal?.removeEventListener('abort', abort)
        stall.abort()
    }
}

const remove = (target: string): Promise<void> =>
    fs.promises.rm(target, { recursive: true, force: true })

/** Downloads the disk image. Only a file that matches the release gets its final name. */
export async function downloadMacRelease(
    release: MacRelease,
    dir: string,
    onProgress: (percent: number) => void,
    signal?: AbortSignal
): Promise<string> {
    const finalPath = path.join(dir, dmgName(release.version))
    const partPath = `${finalPath}.downloading`
    const requireDirectory = (): void => {
        if (updatesDirectory(dir) !== 'owned')
            throw new MacUpdateError('download-failed', 'Unsafe updates directory')
    }
    let beganDownload = false
    try {
        if (updatesDirectory(dir) === 'missing') await fs.promises.mkdir(dir, { recursive: true })
        requireDirectory()
        beganDownload = true
        await remove(partPath)
        requireDirectory()
        const file = await fs.promises.open(partPath, 'wx', 0o600)
        try {
            await receive(release, file, onProgress, signal)
        } finally {
            await file.close()
        }
        requireDirectory()
        await fs.promises.rename(partPath, finalPath)
        return finalPath
    } catch (err) {
        if (beganDownload) {
            try {
                requireDirectory()
                await remove(partPath)
            } catch {
                // The original failure is authoritative; never clean an unsafe directory.
            }
        }
        if (err instanceof MacUpdateError) throw err
        throw new MacUpdateError('download-failed', `Download failed: ${systemErrorCode(err)}`)
    }
}

/** The cached disk image, if it still matches the release. Anything else is deleted. */
export async function verifiedCachedDmg(release: MacRelease, dir: string): Promise<string | null> {
    const cached = path.join(dir, dmgName(release.version))
    try {
        if (updatesDirectory(dir) !== 'owned') return null
        const stat = await fs.promises.lstat(cached)
        if (updatesDirectory(dir) !== 'owned') return null
        if (stat.isFile() && stat.size === release.size) {
            const hash = createHash('sha512')
            for await (const chunk of fs.createReadStream(cached)) hash.update(chunk)
            if (hash.digest('base64') === release.sha512) return cached
        }
        if (updatesDirectory(dir) === 'owned') await remove(cached)
        return null
    } catch {
        return null
    }
}
