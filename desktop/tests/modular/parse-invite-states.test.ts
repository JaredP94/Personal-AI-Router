// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import { parseInvite } from '@/electron/service-bridge/cluster-json'

// `parseInvite` coerces the cluster-manager's invite payload into the shared
// `Invite` shape. This sync added the terminal `canceled`/`rejected` states and
// the machine-readable `reason`, which the outbound-invite UI branches on.
describe('parseInvite terminal states', () => {
    it('round-trips a rejected invite with its reason', () => {
        const invite = parseInvite({
            inviteId: 'inv-1',
            fromNodeId: 'host-a',
            fromNodeUuid: 'uuid-a',
            fromNodeName: 'Host A',
            toNodeId: null,
            clusterId: 'cluster-1',
            clusterFriendlyName: 'Home',
            pin: null,
            state: 'rejected',
            reason: 'already-clustered',
            createdAt: 10,
            respondedAt: 20
        })
        expect(invite.state).toBe('rejected')
        expect(invite.reason).toBe('already-clustered')
    })

    it('preserves only confirmed retry counts on pending invites', () => {
        for (const attemptsRemaining of [2, 1]) {
            expect(
                parseInvite({ inviteId: 'pending', state: 'pending', attemptsRemaining })
            ).toHaveProperty('attemptsRemaining', attemptsRemaining)
        }
        expect(parseInvite({ inviteId: 'pending', state: 'pending' })).not.toHaveProperty(
            'attemptsRemaining'
        )
        for (const attemptsRemaining of [null, 0, 3, '2']) {
            expect(
                parseInvite({ inviteId: 'pending', state: 'pending', attemptsRemaining })
            ).not.toHaveProperty('attemptsRemaining')
        }
        expect(
            parseInvite({ state: 'failed', attemptsRemaining: 2, reason: 'pin-attempts-exhausted' })
        ).not.toHaveProperty('attemptsRemaining')
    })

    it('drops a supplied reason while pending but keeps terminal reasons', () => {
        const pending = parseInvite({ inviteId: 'p', state: 'pending', reason: 'incorrect-pin' })
        expect(pending.reason).toBe('')
        for (const state of ['failed', 'rejected', 'declined', 'canceled', 'expired']) {
            expect(parseInvite({ state, reason: 'synthetic-reason' }).reason).toBe(
                'synthetic-reason'
            )
        }
    })

    it('recognizes the canceled state', () => {
        expect(parseInvite({ inviteId: 'inv-2', state: 'canceled' }).state).toBe('canceled')
    })

    it('defaults an unknown state to failed and an absent reason to empty', () => {
        const invite = parseInvite({ inviteId: 'inv-3', state: 'not-a-real-state' })
        expect(invite.state).toBe('failed')
        expect(invite.reason).toBe('')
    })
})
