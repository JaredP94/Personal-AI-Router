// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import fs from 'fs'
import { EventEmitter } from 'events'
import { PassThrough } from 'stream'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { MODULAR_HEARTBEAT_TIMEOUT_MS } from '@/shared/constants/modular-runtime'

class FakeChildProcess extends EventEmitter {
    stdin = new PassThrough()
    stdout = new PassThrough()
    stderr = new PassThrough()
    killed = false
    kill = vi.fn(() => {
        this.killed = true
        return true
    })
}

const mocks = vi.hoisted(() => {
    const handlers = new Map<string, Set<() => void>>()
    return {
        powerMonitor: {
            on: (event: string, listener: () => void) => {
                let set = handlers.get(event)
                if (!set) {
                    set = new Set()
                    handlers.set(event, set)
                }
                set.add(listener)
            },
            removeListener: (event: string, listener: () => void) => {
                handlers.get(event)?.delete(listener)
            },
            emit: (event: string) => {
                for (const listener of [...(handlers.get(event) ?? [])]) listener()
            },
            listenerCount: (event: string) => handlers.get(event)?.size ?? 0,
            removeAllListeners: () => {
                handlers.clear()
            },
            isOnBatteryPower: () => false
        },
        spawned: [] as FakeChildProcess[]
    }
})

vi.mock('electron', () => ({
    app: { isPackaged: false, getAppPath: () => process.cwd() },
    BrowserWindow: { getAllWindows: () => [] },
    powerMonitor: mocks.powerMonitor
}))

vi.mock('child_process', () => ({
    spawn: () => {
        const proc = new FakeChildProcess()
        mocks.spawned.push(proc)
        return proc
    }
}))

vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))
vi.mock('@/shared/utils/log', () => ({
    createStructuredLogger: () => ({
        info: vi.fn(),
        warn: vi.fn(),
        error: vi.fn(),
        verbose: vi.fn()
    })
}))
vi.mock('@/electron/config/ui-config', () => ({ isFirstRun: () => false }))
vi.mock('@/electron/service-bridge/broadcaster', () => ({ emitBridgePush: vi.fn() }))
vi.mock('@/electron/service-bridge/node-info-poller', () => ({
    startNodeInfoPoller: vi.fn(),
    stopNodeInfoPoller: vi.fn()
}))

import { JsonRpcSubprocess } from '@/electron/service-bridge/json-rpc-subprocess'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'

async function flushMicrotasks(): Promise<void> {
    for (let i = 0; i < 20; i++) await Promise.resolve()
}

describe('sleep/wake silence watchdog resilience', () => {
    const supervisor = getModularSupervisor()
    const originalStopProcesses = supervisor['stopProcesses']

    beforeEach(() => {
        vi.useFakeTimers()
        mocks.spawned.length = 0
        mocks.powerMonitor.removeAllListeners()
        supervisor['processes'].clear()
        supervisor['silenceRetryAvailable'] = true
        supervisor['silenceRestart'] = null
        supervisor['stopTask'] = null
        supervisor['isReady'] = false
        supervisor['brokerReady'] = false
        supervisor['shuttingDown'] = false
        supervisor['stopProcesses'] = originalStopProcesses
    })

    afterEach(async () => {
        await supervisor.stop()
        supervisor['processes'].clear()
        supervisor['stopProcesses'] = originalStopProcesses
        supervisor['onBrokerCrash'] = undefined
        supervisor['onBrokerReconnecting'] = undefined
        supervisor['onBrokerReconnectTimeout'] = undefined
        mocks.powerMonitor.removeAllListeners()
        vi.useRealTimers()
        vi.restoreAllMocks()
    })

    it('pauses and re-arms JsonRpcSubprocess silence deadline across sleep', async () => {
        const rpc = new JsonRpcSubprocess('broker', '/isolated-fixture-broker')
        const unresponsive = vi.fn()
        rpc.on('unresponsive', unresponsive)

        rpc.start([])
        const proc = mocks.spawned.at(-1)
        if (!proc) throw new Error('Expected spawned child process')

        // Advance partway through the initial 45s window, then pause for sleep.
        await vi.advanceTimersByTimeAsync(20_000)
        rpc.pauseSilenceDeadline()

        // Even an inbound frame while paused must not arm a timer during sleep.
        proc.stdout.write(
            JSON.stringify({
                jsonrpc: '2.0',
                method: 'broker:heartbeat',
                epoch: 'e1',
                seq: 1
            }) + '\n'
        )
        await flushMicrotasks()

        await vi.advanceTimersByTimeAsync(120_000)
        expect(unresponsive).not.toHaveBeenCalled()

        // Resuming starts a fresh 45s deadline.
        rpc.resumeSilenceDeadline()
        await vi.advanceTimersByTimeAsync(MODULAR_HEARTBEAT_TIMEOUT_MS - 1_000)
        expect(unresponsive).not.toHaveBeenCalled()

        // A heartbeat before the deadline resets it cleanly.
        proc.stdout.write(
            JSON.stringify({
                jsonrpc: '2.0',
                method: 'broker:heartbeat',
                epoch: 'e1',
                seq: 2
            }) + '\n'
        )
        await flushMicrotasks()
        await vi.advanceTimersByTimeAsync(2_000)
        expect(unresponsive).not.toHaveBeenCalled()

        // Unbroken 45s silence after resume triggers unresponsive once.
        await vi.advanceTimersByTimeAsync(MODULAR_HEARTBEAT_TIMEOUT_MS)
        expect(unresponsive).toHaveBeenCalledTimes(1)

        proc.emit('exit', 0)
    })

    it('keeps broker and workers alive across system suspend/resume and unsubscribes on stop', async () => {
        vi.spyOn(fs, 'existsSync').mockReturnValue(true)
        const reconnecting = vi.fn()
        const crashed = vi.fn()
        supervisor.setOnBrokerReconnecting(reconnecting)
        supervisor.setOnBrokerCrash(crashed)

        const stopProcessesSpy = vi.fn().mockResolvedValue(undefined)
        supervisor['stopProcesses'] = stopProcessesSpy

        supervisor.start()
        expect(mocks.powerMonitor.listenerCount('suspend')).toBe(1)

        // Suspend for 120s (> 2.6x heartbeat deadline) — broker must NOT be killed/restarted.
        mocks.powerMonitor.emit('suspend')
        await vi.advanceTimersByTimeAsync(120_000)
        expect(reconnecting).not.toHaveBeenCalled()
        expect(crashed).not.toHaveBeenCalled()
        expect(stopProcessesSpy).not.toHaveBeenCalled()

        // Resume gives a fresh 45s window.
        mocks.powerMonitor.emit('resume')
        await vi.advanceTimersByTimeAsync(MODULAR_HEARTBEAT_TIMEOUT_MS - 1_000)
        expect(reconnecting).not.toHaveBeenCalled()

        // If the broker genuinely stays silent for 45s after resume, recovery fires once.
        await vi.advanceTimersByTimeAsync(1_000)
        await flushMicrotasks()
        expect(reconnecting).toHaveBeenCalledTimes(1)
        expect(stopProcessesSpy).toHaveBeenCalledTimes(1)

        // Calling stop() (with real stopProcesses) detaches powerMonitor listeners.
        supervisor['stopProcesses'] = originalStopProcesses
        for (const proc of mocks.spawned) proc.emit('exit', 0)
        await supervisor.stop()
        expect(mocks.powerMonitor.listenerCount('suspend')).toBe(0)
        expect(mocks.powerMonitor.listenerCount('resume')).toBe(0)
    })
})
