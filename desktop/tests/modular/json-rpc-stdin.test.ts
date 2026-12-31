// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { EventEmitter } from 'node:events'
import { PassThrough, Writable } from 'node:stream'
import { afterEach, expect, it, vi } from 'vitest'
import { JsonRpcSubprocess } from '@/electron/service-bridge/json-rpc-subprocess'

const { spawn } = vi.hoisted(() => ({ spawn: vi.fn() }))
vi.mock('child_process', () => ({ spawn }))

class Child extends EventEmitter {
    exitCode: number | null = null
    signalCode: string | null = null
    stdout = new PassThrough()
    stderr = new PassThrough()
    stdin = new Writable({ write: (_chunk, _encoding, done) => done() })
    kill = vi.fn(() => true)

    exit(code: number): void {
        this.exitCode = code
        this.emit('exit', code)
        this.stdout.end()
        this.stderr.end()
    }
}

function start() {
    const child = new Child()
    spawn.mockReturnValueOnce(child)
    const rpc = new JsonRpcSubprocess('fixture', 'not-a-real-binary')
    const exited = vi.fn()
    rpc.on('exit', exited)
    rpc.start()
    return { child, rpc, exited }
}

const pipeError = () => new Error('EPIPE')

afterEach(() => vi.useRealTimers())

it('rejects every pending call on a write failure and emits exit only once', async () => {
    const { child, rpc, exited } = start()
    const error = pipeError()
    vi.spyOn(child.stdin, 'write').mockImplementationOnce((_chunk, ...args) => {
        const callback = args.at(-1)
        if (typeof callback === 'function') callback(error)
        return false
    })
    const outcomes = Promise.allSettled([rpc.call('app:get-update-run'), rpc.call('nodes:get')])
    await Promise.resolve()
    expect.soft(() => child.stdin.emit('error', error)).not.toThrow()
    child.exit(1)
    expect(await outcomes).toEqual([
        { status: 'rejected', reason: error },
        { status: 'rejected', reason: error }
    ])
    expect(exited).toHaveBeenCalledExactlyOnceWith({ source: 'fixture', code: 1 })
    expect(child.kill).not.toHaveBeenCalled()
})

it('consumes stdin errors even after exit', () => {
    const { child, exited } = start()
    child.exit(1)
    expect(() => child.stdin.emit('error', pipeError())).not.toThrow()
    expect(exited).toHaveBeenCalledTimes(1)
})

it('does not disturb a new child on a late stdin error from the old one', async () => {
    const { child, rpc, exited } = start()
    child.exit(1)
    const next = new Child()
    spawn.mockReturnValueOnce(next)
    rpc.start()
    const answer = rpc.call('ready')
    expect.soft(() => child.stdin.emit('error', pipeError())).not.toThrow()
    next.stdout.write('{"jsonrpc":"2.0","id":1,"result":true}\n')
    await expect(answer).resolves.toBe(true)
    expect(exited).toHaveBeenCalledTimes(1)
    next.exit(0)
})

it('cleans up a child that never exits after stdin breaks before the first write', async () => {
    vi.useFakeTimers()
    const { child, rpc, exited } = start()
    try {
        expect.soft(() => child.stdin.emit('error', pipeError())).not.toThrow()
        await vi.advanceTimersByTimeAsync(5_010)
        expect.soft(child.kill).toHaveBeenCalledExactlyOnceWith('SIGKILL')
        expect.soft(exited).toHaveBeenCalledExactlyOnceWith({ source: 'fixture', code: null })
        expect.soft(rpc.running).toBe(false)
    } finally {
        child.exit(1)
    }
    expect(exited).toHaveBeenCalledTimes(1)
})
