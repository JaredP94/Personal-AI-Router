// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { Invite } from '@/shared/types/cluster'
import type { getEngineHubModels } from '@/electron/model-hub'
import type { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import type { getModularBridgeState } from '@/electron/service-bridge/modular-state'

type Supervisor = ReturnType<typeof getModularSupervisor>
type BridgeState = ReturnType<typeof getModularBridgeState>

const mocks = vi.hoisted(() => ({
    state: {
        capturePendingInviteStatus: vi.fn<BridgeState['capturePendingInviteStatus']>(),
        reconcile: vi.fn<(invite: Invite | null) => void>()
    },
    supervisor: {
        callProcess: vi.fn<Supervisor['callProcess']>(),
        markAutoCreatedSoloForInvite: vi.fn<Supervisor['markAutoCreatedSoloForInvite']>()
    }
}))

vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => mocks.supervisor,
    bridgeEpoch: () => 'test-epoch'
}))
vi.mock('@/electron/service-bridge/modular-state', () => ({
    getModularBridgeState: () => mocks.state,
    isProxyEngine: () => false,
    isUpstreamUnreachableError: () => false,
    parseServiceErrors: () => []
}))
vi.mock('@/electron/model-hub', () => ({
    getEngineHubModels: vi.fn<typeof getEngineHubModels>()
}))

import { handleServiceBridgeInvoke } from '@/electron/service-bridge/empty-handlers'

const pendingInvite = {
    inviteId: 'invite-1',
    fromNodeId: 'sender.local',
    fromNodeUuid: 'sender-uuid',
    fromNodeName: 'Sender',
    toNodeId: null,
    clusterId: 'cluster-1',
    clusterFriendlyName: 'Home',
    pin: null,
    state: 'pending',
    reason: '',
    createdAt: 1,
    respondedAt: null
} satisfies Invite

function timeoutFor(method: string): number | undefined {
    const call = mocks.supervisor.callProcess.mock.calls.find(([, name]) => name === method)
    expect(call).toBeDefined()
    return call?.[3]
}

describe('cluster pairing RPC timeouts', () => {
    beforeEach(() => {
        mocks.state.capturePendingInviteStatus.mockReturnValue(mocks.state.reconcile)
        mocks.supervisor.callProcess.mockImplementation((_process, method) => {
            if (method === 'cluster:get-node-id') {
                return Promise.resolve({ clusterId: 'cluster-1' })
            }
            return Promise.resolve(pendingInvite)
        })
    })

    it('allows an outbound invite to finish beyond the default RPC timeout', async () => {
        await handleServiceBridgeInvoke('cluster:invite-node', { ipAddress: '192.168.1.2' })

        expect(timeoutFor('cluster:invite-node')).toBe(35_000)
    })

    it('allows an invite response to finish beyond the default RPC timeout', async () => {
        await handleServiceBridgeInvoke('cluster:respond-to-invite', {
            inviteId: 'invite-1',
            accept: true,
            pin: '123456'
        })

        expect(timeoutFor('cluster:respond-to-invite')).toBe(35_000)
    })

    it('returns explicit correction counts and reconciles both RPCs with the inbound cache', async () => {
        mocks.supervisor.callProcess.mockResolvedValueOnce({
            ...pendingInvite,
            attemptsRemaining: 2
        })
        const corrected = await handleServiceBridgeInvoke('cluster:respond-to-invite', {
            inviteId: 'invite-1',
            accept: true,
            pin: '123456'
        })
        expect(corrected).toMatchObject({ state: 'pending', attemptsRemaining: 2 })
        expect(mocks.state.capturePendingInviteStatus).toHaveBeenCalledExactlyOnceWith('invite-1')
        expect(mocks.state.reconcile).toHaveBeenLastCalledWith(corrected)

        mocks.supervisor.callProcess.mockResolvedValueOnce({
            ...pendingInvite,
            attemptsRemaining: 1
        })
        const status = await handleServiceBridgeInvoke('cluster:invite-status', {
            inviteId: 'invite-1'
        })
        expect(status).toMatchObject({ state: 'pending', attemptsRemaining: 1 })
        expect(mocks.state.reconcile).toHaveBeenLastCalledWith(status)
    })

    it('allows only one main-process submission for the same invite', async () => {
        const payload = { inviteId: 'invite-1', accept: true, pin: '123456' }
        const first = handleServiceBridgeInvoke('cluster:respond-to-invite', payload)
        const second = handleServiceBridgeInvoke('cluster:respond-to-invite', payload)
        await expect(second).rejects.toThrow('A response is already in progress.')
        await expect(first).resolves.toMatchObject({ state: 'pending' })
        expect(mocks.supervisor.callProcess).toHaveBeenCalledTimes(1)
    })

    it('keeps ordinary cluster calls on the default RPC timeout', async () => {
        await handleServiceBridgeInvoke('cluster:invite-status', { inviteId: 'invite-1' })

        expect(timeoutFor('cluster:invite-status')).toBeUndefined()
    })
})
