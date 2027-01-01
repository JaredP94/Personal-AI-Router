// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import type { MacUpdateRecord } from '@/electron/updater/mac-update-files'
import { currentAppInfo, reportRemoteAttempt } from '@/electron/updater/app-info'
import {
    handleRemoteUpdateRequest,
    stopRemoteUpdates,
    type RemoteUpdateRequest
} from '@/electron/updater/remote-update'
import type { RemoteHold, InstallResult } from '@/electron/updater'
import type { RemoteInstall } from '@/electron/updater/mac-install'
import type { MacRelease } from '@/electron/updater/mac-download'
import pkg from '@/../package.json'

const NEXT = '999.0.0'
const release: MacRelease = { version: NEXT, url: 'u', size: 1, sha512: 's' }
const REQUEST_ID = '0123456789abcdef0123456789abcdef'

const mocks = vi.hoisted(() => ({
    canAccept: vi.fn<() => boolean>(),
    allowed: vi.fn<() => Promise<boolean>>(),
    record: vi.fn<() => MacUpdateRecord | null>(),
    latest: vi.fn<(timeoutMs: number) => Promise<string | null>>(),
    release: vi.fn<() => MacRelease | null>(),
    busy: vi.fn<() => boolean>(),
    download: vi.fn<(release: MacRelease, signal: AbortSignal) => Promise<boolean>>(),
    install: vi.fn<(release: MacRelease, remote: RemoteInstall) => Promise<InstallResult>>(),
    hold: vi.fn<(hold: RemoteHold | null) => void>(),
    lost: vi.fn<(release: MacRelease) => boolean>(),
    call: vi.fn<(method: string, params: JsonValue, timeoutMs: number) => Promise<JsonValue>>(),
    message: vi.fn<(message: { body: string }) => void>(),
    setHandler: vi.fn()
}))

vi.mock('electron', () => ({ app: { getPath: () => '/nonexistent-pair-test', isPackaged: true } }))
vi.mock('electron-log', () => ({ default: { info: vi.fn(), warn: vi.fn(), error: vi.fn() } }))
vi.mock('@/electron/window', () => ({ showOverviewMessage: mocks.message }))
vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => ({
        setUpdateRequestHandler: mocks.setHandler,
        remoteUpdatesAllowed: mocks.allowed,
        replyToUpdateRequest: async (reply: JsonValue) => {
            await mocks.call('app:update-reply', reply, 5_000)
        },
        readUpdateGate: (requestId: string) =>
            mocks.call('app:get-update-gate', { requestId }, 5_000)
    })
}))
vi.mock('@/electron/updater', () => ({
    freshLatestVersion: mocks.latest,
    currentRelease: mocks.release,
    updaterBusy: mocks.busy,
    downloadRemoteRelease: mocks.download,
    installRemoteRelease: mocks.install,
    holdRemoteRequest: mocks.hold,
    downloadLost: mocks.lost
}))
vi.mock('@/electron/updater/mac-update-files', async importOriginal => ({
    ...(await importOriginal<typeof import('@/electron/updater/mac-update-files')>()),
    canAcceptRemoteUpdates: mocks.canAccept,
    readUpdateRecord: mocks.record
}))

let gate = { allowed: true, busy: false }
let gateCalls = 0
let gateFailure: Error | 'hang' | null = null

const replies = (): JsonValue[] =>
    mocks.call.mock.calls.filter(c => c[0] === 'app:update-reply').map(c => c[1])

const request = (over: Partial<RemoteUpdateRequest> = {}): RemoteUpdateRequest => ({
    requestId: REQUEST_ID,
    version: NEXT,
    requestedBy: 'studio',
    local: false,
    ...over
})

const record = (step: string, toVersion = NEXT): MacUpdateRecord => ({
    schema: 1,
    id: '0123456789abcdef',
    step,
    reason: '',
    fromVersion: pkg.version,
    toVersion,
    installedApp: '/Applications/PAIR.app',
    stagedApp: '/Applications/.PAIR-update-0123456789abcdef.app',
    requiredWorkers: []
})

const advance = (ms: number) => vi.advanceTimersByTimeAsync(ms)

function deferred<T>() {
    let resolve: (value: T) => void = () => {}
    let reject: (error: Error) => void = () => {}
    const promise = new Promise<T>((done, fail) => {
        resolve = done
        reject = fail
    })
    return { promise, resolve, reject }
}

/** Hands over unless the last gate question says no. */
async function handOver(_release: MacRelease, remote: RemoteInstall): Promise<InstallResult> {
    return (await remote.mayContinue()) ? 'handed-off' : 'declined'
}

beforeEach(() => {
    vi.useFakeTimers()
    vi.resetAllMocks()
    gate = { allowed: true, busy: false }
    gateCalls = 0
    gateFailure = null
    mocks.canAccept.mockReturnValue(true)
    mocks.allowed.mockResolvedValue(true)
    mocks.record.mockReturnValue(null)
    mocks.latest.mockResolvedValue(NEXT)
    mocks.release.mockReturnValue(release)
    mocks.busy.mockReturnValue(false)
    mocks.download.mockResolvedValue(true)
    mocks.lost.mockReturnValue(false)
    mocks.install.mockImplementation(handOver)
    mocks.call.mockImplementation((method, _params, timeoutMs): Promise<JsonValue> => {
        if (method !== 'app:get-update-gate') return Promise.resolve({ ok: true })
        gateCalls++
        // A silent broker: the call rejects at its own timeout.
        if (gateFailure === 'hang')
            return new Promise((_, reject) => setTimeout(() => reject(new Error('t')), timeoutMs))
        if (gateFailure) return Promise.reject(gateFailure)
        return Promise.resolve({ ...gate })
    })
})

afterEach(() => {
    stopRemoteUpdates()
    reportRemoteAttempt(null)
    vi.useRealTimers()
})

describe('refusals', () => {
    const cases: [string, string, () => void, Partial<RemoteUpdateRequest>?][] = [
        ['unsupported', 'unsupported', () => mocks.canAccept.mockReturnValue(false)],
        ['switch off', 'disabled', () => mocks.allowed.mockResolvedValue(false)],
        [
            'unreadable record',
            'updating',
            () =>
                mocks.record.mockImplementation(() => {
                    throw new Error('bad')
                })
        ],
        ['unfinished record', 'updating', () => mocks.record.mockReturnValue(record('opening'))],
        ['download under way', 'updating', () => mocks.busy.mockReturnValue(true)],
        ['same version', 'already-current', () => {}, { version: pkg.version }],
        ['older version', 'already-current', () => {}, { version: '0.0.1' }],
        ['undone before', 'undone-before', () => mocks.record.mockReturnValue(record('undone'))],
        [
            'needs attention',
            'undone-before',
            () => mocks.record.mockReturnValue(record('needs-attention'))
        ],
        [
            'needs attention at the running version',
            'undone-before',
            () => mocks.record.mockReturnValue(record('needs-attention', pkg.version)),
            { version: pkg.version }
        ],
        [
            'needs attention below the running version',
            'undone-before',
            () => mocks.record.mockReturnValue(record('needs-attention', pkg.version)),
            { version: '0.0.1' }
        ],
        [
            'confirmed at the running version',
            'already-current',
            () => mocks.record.mockReturnValue(record('confirmed', pkg.version)),
            { version: pkg.version }
        ],
        [
            'newer than a needs-attention record',
            'not-latest',
            () => {
                mocks.record.mockReturnValue(record('needs-attention', pkg.version))
                mocks.latest.mockResolvedValue('999.0.1')
            }
        ],
        ['feed differs', 'not-latest', () => mocks.latest.mockResolvedValue('999.0.1')],
        ['feed silent', 'check-failed', () => mocks.latest.mockResolvedValue(null)],
        ['no release', 'check-failed', () => mocks.release.mockReturnValue(null)],
        ['throws', 'unavailable', () => mocks.latest.mockRejectedValue(new Error('x'))]
    ]
    it.each(cases)('%s replies %s and starts nothing', async (_name, reason, arrange, over) => {
        arrange()
        await handleRemoteUpdateRequest(request(over))
        await advance(60_000)
        expect(replies()).toEqual([{ requestId: REQUEST_ID, accepted: false, reason }])
        expect(mocks.download).not.toHaveBeenCalled()
        expect(currentAppInfo().updateStep).toBeUndefined()
    })

    it('lets this computer ask with the switch off', async () => {
        mocks.allowed.mockResolvedValue(false)
        await handleRemoteUpdateRequest(request({ local: true, requestedBy: '' }))
        expect(replies()).toEqual([{ requestId: REQUEST_ID, accepted: true }])
    })

    it('leaves the version check under 15 seconds', async () => {
        await handleRemoteUpdateRequest(request())
        expect(mocks.latest.mock.calls[0][0]).toBeLessThanOrEqual(15_000)
    })

    it('answers the second of two requests with updating', async () => {
        const latest = deferred<string | null>()
        mocks.latest.mockReturnValue(latest.promise)
        const first = handleRemoteUpdateRequest(request())
        await advance(0)
        const second = 'f'.repeat(32)
        await handleRemoteUpdateRequest(request({ requestId: second }))
        latest.resolve(NEXT)
        await first
        expect(replies()).toEqual([
            { requestId: second, accepted: false, reason: 'updating' },
            { requestId: REQUEST_ID, accepted: true }
        ])
    })

    it('starts nothing when the reply cannot be delivered', async () => {
        mocks.call.mockRejectedValue(new Error('gone'))
        await handleRemoteUpdateRequest(request())
        await advance(60_000)
        expect(mocks.download).not.toHaveBeenCalled()
        expect(mocks.message).not.toHaveBeenCalled()
        expect(currentAppInfo().updateStep).toBeUndefined()
        mocks.call.mockResolvedValue({ ok: true })
        await handleRemoteUpdateRequest(request())
        expect(replies().at(-1)).toEqual({ requestId: REQUEST_ID, accepted: true })
    })
})

describe('an accepted request', () => {
    it('checks, replies, downloads, waits 10 s idle and installs', async () => {
        const order: string[] = []
        mocks.latest.mockImplementation(async () => (order.push('check'), NEXT))
        mocks.call.mockImplementation(async (method): Promise<JsonValue> => {
            if (method === 'app:update-reply') order.push('reply')
            return method === 'app:get-update-gate' ? { ...gate } : { ok: true }
        })
        const downloaded = deferred<boolean>()
        mocks.download.mockImplementation(() => (order.push('download'), downloaded.promise))
        mocks.install.mockImplementation(
            (r, remote) => (order.push('install'), handOver(r, remote))
        )

        await handleRemoteUpdateRequest(request())
        await advance(0)
        expect(currentAppInfo()).toMatchObject({ requestId: REQUEST_ID, updateStep: 'downloading' })
        downloaded.resolve(true)
        await advance(0)
        expect(currentAppInfo()).toMatchObject({ requestId: REQUEST_ID, updateStep: 'waiting' })
        await advance(8_000)
        expect(mocks.install).not.toHaveBeenCalled()
        await advance(4_000)
        expect(order).toEqual(['check', 'reply', 'download', 'install'])
        expect(mocks.install).toHaveBeenCalledWith(
            release,
            expect.objectContaining({ requestId: REQUEST_ID, requestedBy: 'studio' })
        )
        expect(currentAppInfo()).toMatchObject({ requestId: REQUEST_ID, updateStep: 'installing' })
        const asked = gateCalls
        await advance(60_000)
        expect(gateCalls).toBe(asked)
        expect(mocks.install).toHaveBeenCalledTimes(1)
    })

    it('asks nothing when no request is live', async () => {
        await advance(60_000)
        expect(gateCalls).toBe(0)
    })

    it('restarts the idle count when a job appears at 9 s', async () => {
        await handleRemoteUpdateRequest(request())
        await advance(9_000)
        gate.busy = true
        await advance(1_500)
        gate.busy = false
        await advance(9_000)
        expect(mocks.install).not.toHaveBeenCalled()
        await advance(4_000)
        expect(mocks.install).toHaveBeenCalledTimes(1)
    })

    it('gives up as busy 30 minutes after the download', async () => {
        gate.busy = true
        const downloaded = deferred<boolean>()
        mocks.download.mockReturnValue(downloaded.promise)
        await handleRemoteUpdateRequest(request())
        await advance(20 * 60_000)
        downloaded.resolve(true)
        await advance(29 * 60_000)
        expect(currentAppInfo().updateStep).toBe('waiting')
        await advance(61_000)
        expect(currentAppInfo()).toMatchObject({
            updateStep: 'failed',
            stepReason: 'busy',
            requestId: REQUEST_ID
        })
        expect(mocks.install).not.toHaveBeenCalled()
        const asked = gateCalls
        await advance(60_000)
        expect(gateCalls).toBe(asked)
        expect(mocks.hold).toHaveBeenLastCalledWith(null)
    })

    it('fails without a reason when the download fails', async () => {
        mocks.download.mockResolvedValue(false)
        await handleRemoteUpdateRequest(request())
        await advance(60_000)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', requestId: REQUEST_ID })
        expect(currentAppInfo().stepReason).toBeUndefined()
        expect(mocks.install).not.toHaveBeenCalled()
    })

    it.each(['refusal', 'error', 'hang'])(
        'stops for good on a gate %s during the download, and aborts it',
        async kind => {
            const downloaded = deferred<boolean>()
            let signal: AbortSignal | undefined
            mocks.download.mockImplementation((_r, s) => ((signal = s), downloaded.promise))
            await handleRemoteUpdateRequest(request())
            await advance(1_000)
            if (kind === 'refusal') gate.allowed = false
            else gateFailure = kind === 'hang' ? 'hang' : new Error('x')
            await advance(10_000)
            expect(signal?.aborted).toBe(true)
            gate.allowed = true
            gateFailure = null
            downloaded.resolve(true)
            await advance(60_000)
            expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', stepReason: 'stopped' })
            expect(mocks.install).not.toHaveBeenCalled()
        }
    )

    it('asks one gate question at a time', async () => {
        gateFailure = 'hang'
        mocks.download.mockReturnValue(new Promise(() => {}))
        await handleRemoteUpdateRequest(request())
        await advance(4_000)
        expect(gateCalls).toBe(1)
    })

    it('stops while waiting when no longer allowed', async () => {
        gate.busy = true
        await handleRemoteUpdateRequest(request())
        await advance(4_000)
        gate = { allowed: false, busy: false }
        await advance(2_000)
        gate.allowed = true
        await advance(60_000)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', stepReason: 'stopped' })
        expect(mocks.install).not.toHaveBeenCalled()
    })

    it('declines the handoff when refused just before it', async () => {
        const results: InstallResult[] = []
        mocks.install.mockImplementation(async (r, remote) => {
            gate.allowed = false
            const result = await handOver(r, remote)
            results.push(result)
            return result
        })
        await handleRemoteUpdateRequest(request())
        await advance(20_000)
        expect(results).toEqual(['declined'])
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', stepReason: 'stopped' })
    })

    it('stays refused when the gate says no during preparation, then yes', async () => {
        const staged = deferred<void>()
        const results: InstallResult[] = []
        mocks.install.mockImplementation(async (r, remote) => {
            await staged.promise
            const result = await handOver(r, remote)
            results.push(result)
            return result
        })
        await handleRemoteUpdateRequest(request())
        await advance(12_000)
        gate.allowed = false
        await advance(4_000)
        gate.allowed = true
        staged.resolve()
        await advance(4_000)
        expect(results).toEqual(['declined'])
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', stepReason: 'stopped' })
    })

    it('shows only waiting through staging, a decline, and 12 more busy minutes', async () => {
        const results: InstallResult[] = []
        const beforeGate: (string | undefined)[] = []
        const afterGate: (string | undefined)[] = []
        mocks.install.mockImplementation(async (r, remote) => {
            beforeGate.push(currentAppInfo().updateStep)
            if (!results.length) gate.busy = true
            const result = await handOver(r, remote)
            afterGate.push(currentAppInfo().updateStep)
            results.push(result)
            return result
        })
        await handleRemoteUpdateRequest(request())
        await advance(0)
        expect(currentAppInfo().updateStep).toBe('waiting')
        await advance(12_000)
        expect(results).toEqual(['declined'])
        expect(currentAppInfo().updateStep).toBe('waiting')
        await advance(12 * 60_000)
        expect(results).toEqual(['declined'])
        expect(currentAppInfo().updateStep).toBe('waiting')
        gate.busy = false
        await advance(14_000)
        expect(results).toEqual(['declined', 'handed-off'])
        expect(beforeGate).toEqual(['waiting', 'waiting'])
        expect(afterGate).toEqual(['waiting', 'installing'])
    })

    it('fails at 30:00 when the first idle question at 29:50 was answered 1 ms later', async () => {
        const firstIdleQuestion = 29 * 60_000 + 50_000
        const firstIdle = deferred<JsonValue>()
        const asked = vi.fn()
        const startedAt = performance.now()
        mocks.call.mockImplementation(method => {
            if (method !== 'app:get-update-gate') return Promise.resolve({ ok: true })
            const elapsed = performance.now() - startedAt
            if (elapsed === firstIdleQuestion) {
                asked()
                return firstIdle.promise
            }
            return Promise.resolve({ allowed: true, busy: elapsed < firstIdleQuestion })
        })
        await handleRemoteUpdateRequest(request())
        await advance(firstIdleQuestion)
        expect(asked).toHaveBeenCalledOnce()
        await advance(1)
        firstIdle.resolve({ allowed: true, busy: false })
        await advance(9_999)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', stepReason: 'busy' })
        expect(mocks.install).not.toHaveBeenCalled()
    })

    it.each([
        { idleAt: 29 * 60_000 + 39_000, interrupted: true, result: 'declined' },
        { idleAt: 29 * 60_000 + 39_000, interrupted: false, result: 'handed-off' },
        { idleAt: 29 * 60_000 + 49_000, interrupted: false, result: 'handed-off' }
    ])(
        'finishes staging at 30:14 after idle started at $idleAt ms (interrupted: $interrupted)',
        async ({ idleAt, interrupted, result }) => {
            const staged = deferred<void>()
            const results: InstallResult[] = []
            mocks.install.mockImplementation(async (r, remote) => {
                await staged.promise
                const outcome = await handOver(r, remote)
                results.push(outcome)
                return outcome
            })
            gate.busy = true
            await handleRemoteUpdateRequest(request())
            await advance(idleAt)
            gate.busy = false
            const qualifiedAt = idleAt + 11_000 // first idle sample is one second after idleAt
            await advance(qualifiedAt - idleAt)
            expect(mocks.install).toHaveBeenCalledTimes(1)
            if (interrupted) {
                gate.busy = true
                await advance(30 * 60_000 - qualifiedAt)
                expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', stepReason: 'busy' })
                expect(results).toEqual([]) // The stage is still blocked.
                await advance(2_000)
                gate.busy = false
                await advance(12_000)
            } else {
                await advance(30 * 60_000 + 14_000 - qualifiedAt)
            }
            staged.resolve()
            await advance(0)
            expect(results).toEqual([result])
            expect(currentAppInfo()).toMatchObject(
                interrupted
                    ? { updateStep: 'failed', stepReason: 'busy' }
                    : { updateStep: 'installing' }
            )
        }
    )

    it('keeps the 30 minutes after a declined handoff', async () => {
        mocks.install.mockImplementation(async (r, remote) => {
            gate.busy = true
            return handOver(r, remote)
        })
        await handleRemoteUpdateRequest(request())
        await advance(30 * 60_000 + 4_000)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', stepReason: 'busy' })
    })

    it('fails without a reason when the release is replaced', async () => {
        gate.busy = true
        await handleRemoteUpdateRequest(request())
        await advance(4_000)
        mocks.release.mockReturnValue({ ...release, version: '999.0.1' })
        gate.busy = false
        await advance(60_000)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed' })
        expect(currentAppInfo().stepReason).toBeUndefined()
        expect(mocks.install).not.toHaveBeenCalled()
    })

    it.each([{ url: 'other' }, { sha512: 'other' }])(
        'fails when the same version is replaced by %o',
        async change => {
            gate.busy = true
            await handleRemoteUpdateRequest(request())
            await advance(4_000)
            mocks.release.mockReturnValue({ ...release, ...change })
            gate.busy = false
            await advance(60_000)
            expect(currentAppInfo()).toMatchObject({ updateStep: 'failed' })
            expect(mocks.install).not.toHaveBeenCalled()
        }
    )

    it('fails without a reason when the install fails', async () => {
        mocks.install.mockResolvedValue('failed')
        await handleRemoteUpdateRequest(request())
        await advance(60_000)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', requestId: REQUEST_ID })
        expect(mocks.install).toHaveBeenCalledTimes(1)
    })

    it.each(['handed-off', 'failed'] as const)(
        'lets a local Restart & install take over (%s)',
        async result => {
            gate.busy = true
            await handleRemoteUpdateRequest(request())
            await advance(4_000)
            const hold = mocks.hold.mock.calls[0][0]
            expect(hold).toMatchObject({ requestId: REQUEST_ID, requestedBy: 'studio' })
            hold?.onLocalInstall(Promise.resolve(result))
            gate.busy = false
            const asked = gateCalls
            await advance(60_000)
            expect(gateCalls).toBe(asked)
            expect(mocks.install).not.toHaveBeenCalled()
            expect(currentAppInfo()).toMatchObject({
                requestId: REQUEST_ID,
                updateStep: result === 'failed' ? 'failed' : 'installing'
            })
        }
    )

    it('leaves no timer behind when the app quits', async () => {
        gate.busy = true
        let signal: AbortSignal | undefined
        mocks.download.mockImplementation((_r, s) => ((signal = s), new Promise(() => {})))
        await handleRemoteUpdateRequest(request())
        await advance(4_000)
        stopRemoteUpdates()
        expect(signal?.aborted).toBe(true)
        expect(vi.getTimerCount()).toBe(0)
        expect(currentAppInfo().updateStep).toBe('downloading')
    })

    it('shows who asked, with a hostile name cleaned', async () => {
        const hostile = `\u0007<b>‮${'x'.repeat(100)}\n`
        await handleRemoteUpdateRequest(request({ requestedBy: hostile }))
        const name = `<b>${'x'.repeat(61)}`
        expect(mocks.message.mock.calls[0][0].body).toBe(
            `${name} asked this Mac to update PAIR to ${NEXT}. PAIR restarts when running jobs finish.`
        )
        expect(mocks.hold.mock.calls[0][0]?.requestedBy).toBe(name)
    })

    it('calls an empty name Another computer', async () => {
        await handleRemoteUpdateRequest(request({ requestedBy: '​ \n' }))
        expect(mocks.message.mock.calls[0][0].body).toMatch(/^Another computer asked/)
    })

    it('shows no notice or name for this computer', async () => {
        await handleRemoteUpdateRequest(request({ local: true, requestedBy: 'studio' }))
        expect(mocks.message).not.toHaveBeenCalled()
        expect(mocks.hold.mock.calls[0][0]?.requestedBy).toBe('')
    })
})

describe('the idle period before the handoff', () => {
    async function stageSlowly() {
        const staged = deferred<void>()
        const results: InstallResult[] = []
        mocks.install.mockImplementation(async (r, remote) => {
            await staged.promise
            const result = await handOver(r, remote)
            results.push(result)
            return result
        })
        await handleRemoteUpdateRequest(request())
        await advance(10_000)
        expect(mocks.install).toHaveBeenCalledTimes(1)
        return { staged, results }
    }

    it('starts again after a job that ran while the update was staged', async () => {
        const { staged, results } = await stageSlowly()
        gate.busy = true
        await advance(4_000)
        gate.busy = false
        await advance(2_500)
        staged.resolve()
        await advance(0)
        expect(results).toEqual(['declined'])
        expect(currentAppInfo().updateStep).toBe('waiting')
        await advance(9_500)
        expect(mocks.install).toHaveBeenCalledTimes(2)
        expect(results).toEqual(['declined', 'handed-off'])
    })

    it('hands over at once when this Mac stayed idle through staging', async () => {
        const { staged, results } = await stageSlowly()
        await advance(6_000)
        staged.resolve()
        await advance(0)
        expect(results).toEqual(['handed-off'])
        expect(mocks.install).toHaveBeenCalledTimes(1)
    })
})

it('fails without a reason when the download is lost while waiting', async () => {
    gate.busy = true
    await handleRemoteUpdateRequest(request())
    await advance(4_000)
    mocks.lost.mockReturnValue(true)
    await advance(2_000)
    expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', requestId: REQUEST_ID })
    expect(currentAppInfo().stepReason).toBeUndefined()
})

describe('while the reply is on its way', () => {
    function replyLater() {
        const reply = deferred<JsonValue>()
        const answer = mocks.call.getMockImplementation()
        mocks.call.mockImplementation((method, params, timeoutMs) =>
            method === 'app:update-reply'
                ? reply.promise
                : (answer?.(method, params, timeoutMs) ?? Promise.resolve(null))
        )
        return reply
    }

    it('lets a local Restart & install take over', async () => {
        const reply = replyLater()
        const handled = handleRemoteUpdateRequest(request())
        await advance(0)
        const hold = mocks.hold.mock.calls[0]?.[0]
        expect(hold).toMatchObject({ requestId: REQUEST_ID, requestedBy: 'studio' })
        hold?.onLocalInstall(new Promise(() => {}))
        reply.resolve({ ok: true })
        await handled
        await advance(60_000)
        expect(mocks.download).not.toHaveBeenCalled()
        expect(currentAppInfo()).toMatchObject({ updateStep: 'installing' })
    })

    it('keeps following that install when the reply cannot be delivered', async () => {
        const reply = replyLater()
        const handled = handleRemoteUpdateRequest(request())
        await advance(0)
        const installed = deferred<InstallResult>()
        mocks.hold.mock.calls[0]?.[0]?.onLocalInstall(installed.promise)
        reply.reject(new Error('gone'))
        await handled
        expect(currentAppInfo()).toMatchObject({ updateStep: 'installing' })
        installed.resolve('failed')
        await advance(0)
        expect(currentAppInfo()).toMatchObject({ updateStep: 'failed', requestId: REQUEST_ID })
    })

    it('gives the hold back when the reply cannot be delivered', async () => {
        const reply = replyLater()
        const handled = handleRemoteUpdateRequest(request())
        await advance(0)
        reply.reject(new Error('gone'))
        await handled
        await advance(60_000)
        expect(mocks.hold.mock.calls.length).toBeGreaterThan(1)
        expect(mocks.hold.mock.calls.at(-1)?.[0]).toBeNull()
        expect(mocks.download).not.toHaveBeenCalled()
    })
})
