// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { JsonValue } from '@/shared/types/json'

const mocks = vi.hoisted(() => ({
    state: {
        getSelfId: vi.fn(() => 'local-node'),
        beginLocalEngineOp: vi.fn(),
        clearPendingEngineOp: vi.fn(),
        getLocalEngineRevision: vi.fn(() => 0),
        applyEngineManagerStatus: vi.fn()
    },
    supervisor: {
        hasProcess: vi.fn(() => true),
        callProcess: vi.fn().mockResolvedValue({ running: true }),
        sendProcess: vi.fn(),
        reportError: vi.fn()
    }
}))

vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => mocks.supervisor
}))
vi.mock('@/electron/service-bridge/modular-state', () => ({
    getModularBridgeState: () => mocks.state,
    isProxyEngine: () => false,
    isUpstreamUnreachableError: () => false,
    parseServiceErrors: () => []
}))
vi.mock('@/electron/model-hub', () => ({ getEngineHubModels: vi.fn() }))

import { handleServiceBridgeInvoke } from '@/electron/service-bridge/empty-handlers'

describe('local engine recovery handlers', () => {
    it('validates the repair reply and applies its status', async () => {
        const status = { engine: 'lmstudio', blocked: true, recovery_action: 'restart_computer' }
        const reply = {
            engine: 'lmstudio',
            outcome: 'restart_needed',
            restart_first: true,
            message: 'Restart the computer.',
            status
        }
        mocks.supervisor.callProcess.mockResolvedValueOnce(reply)
        expect(
            await handleServiceBridgeInvoke('engines:repair', { engineType: 'lm-studio' })
        ).toEqual(reply)
        expect(mocks.supervisor.callProcess).toHaveBeenLastCalledWith(
            'broker',
            'engine:repair',
            { engine: 'lmstudio' },
            expect.any(Number)
        )
        expect(mocks.state.applyEngineManagerStatus).toHaveBeenLastCalledWith(status)
    })

    it('allows reset only for damaged choices and relays the reset receipt', async () => {
        mocks.supervisor.callProcess
            .mockResolvedValueOnce({
                state: 'damaged',
                can_reset: true,
                message: 'Choices are damaged.'
            })
            .mockResolvedValueOnce({ state: 'unsafe', can_reset: true })
            .mockResolvedValueOnce({ reset: true, message: 'Choices reset.' })
        expect(await handleServiceBridgeInvoke('engines:intent-status', undefined)).toMatchObject({
            state: 'damaged',
            canReset: true,
            message: 'Choices are damaged.'
        })
        expect(mocks.supervisor.callProcess).toHaveBeenLastCalledWith(
            'broker',
            'engine:intent-status',
            {}
        )
        expect(await handleServiceBridgeInvoke('engines:intent-status', undefined)).toMatchObject({
            state: 'unsafe',
            canReset: false
        })
        expect(await handleServiceBridgeInvoke('engines:reset-intent', undefined)).toEqual({
            reset: true,
            message: 'Choices reset.'
        })
        expect(mocks.supervisor.callProcess).toHaveBeenLastCalledWith(
            'broker',
            'engine:reset-intent',
            {},
            expect.any(Number)
        )
    })
})

describe('truthful local stop', () => {
    beforeEach(() => {
        vi.clearAllMocks()
    })
    it('observes a rejected stop, clears pending state, and reports the error', async () => {
        mocks.state.getSelfId.mockReturnValue('local-node')
        mocks.supervisor.hasProcess.mockReturnValue(true)
        mocks.supervisor.callProcess.mockClear().mockResolvedValue({ running: true })

        await handleServiceBridgeInvoke('engine:command', {
            command: 'toggle',
            engineType: 'lm-studio',
            nodeId: 'local-node'
        })

        await vi.waitFor(() => expect(mocks.supervisor.sendProcess).toHaveBeenCalledOnce())
        const [name, method, params, onFailure, observeResponse] =
            mocks.supervisor.sendProcess.mock.calls[0]
        expect([name, method, params, observeResponse]).toEqual([
            'broker',
            'engine:stop',
            { engine: 'lmstudio' },
            true
        ])

        const refreshed = { engine: 'lmstudio', running: true, blocked: true }
        mocks.supervisor.callProcess.mockResolvedValueOnce(refreshed)
        onFailure('cannot stop an externally managed process', true)

        expect(mocks.state.clearPendingEngineOp).toHaveBeenCalledWith('lm-studio')
        expect(mocks.supervisor.reportError).toHaveBeenCalledWith(
            'Failed to stop lmstudio: cannot stop an externally managed process',
            'error',
            'engine-cmd:toggle:lmstudio'
        )
        expect(mocks.supervisor.callProcess).toHaveBeenNthCalledWith(2, 'broker', 'engine:status', {
            engine: 'lmstudio'
        })
        await vi.waitFor(() =>
            expect(mocks.state.applyEngineManagerStatus).toHaveBeenCalledWith(refreshed)
        )
    })

    it('ignores a late Stop refresh when a newer lifecycle operation starts', async () => {
        const toggle = () =>
            handleServiceBridgeInvoke('engine:command', {
                command: 'toggle',
                engineType: 'lm-studio',
                nodeId: 'local-node'
            })
        let resolveRefresh: (value: JsonValue) => void = () => {}
        const refresh = new Promise<JsonValue>(resolve => {
            resolveRefresh = resolve
        })
        mocks.supervisor.callProcess
            .mockResolvedValueOnce({ running: true })
            .mockReturnValueOnce(refresh)
            .mockResolvedValueOnce({ running: false })
        mocks.state.getLocalEngineRevision.mockReturnValue(1)

        await toggle()
        await vi.waitFor(() => expect(mocks.supervisor.sendProcess).toHaveBeenCalledOnce())
        mocks.supervisor.sendProcess.mock.calls[0][3]('intent write failed', true)
        await toggle()
        await vi.waitFor(() =>
            expect(mocks.state.beginLocalEngineOp).toHaveBeenLastCalledWith('lm-studio', 'starting')
        )
        mocks.state.getLocalEngineRevision.mockReturnValue(2)
        resolveRefresh({ engine: 'lmstudio', running: false, blocked: true })
        await refresh
        expect(mocks.state.applyEngineManagerStatus).not.toHaveBeenCalled()
    })
})
