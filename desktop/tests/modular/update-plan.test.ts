// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import type { NodeAppInfo } from '@/shared/types/app-info'
import type { NodeItem } from '@/shared/types/nodes'
import { updatePlan, updateTarget } from '@/shared/utils/update-plan'

function node(id: string, app?: NodeAppInfo, extra: Partial<NodeItem> = {}): NodeItem {
    return {
        id,
        hostUuid: id,
        identityVerification: id === 'self' ? 'local' : 'verified',
        name: id,
        status: 'active',
        ipAddress: '192.0.2.1',
        port: 14318,
        allIpAddresses: [],
        os: 'MacOS',
        topology: { gpus: [], cpu: { model: '', cores: 0, threads: 0 }, ram: 0, storage: [] },
        app,
        ...extra
    }
}

const old: NodeAppInfo = { version: '1.4.0', remoteUpdates: true }
const plan = (...nodes: NodeItem[]) => updatePlan(nodes, 'self', '1.5.0', true)
const reasons = (...nodes: NodeItem[]) => plan(...nodes).skip.map(s => [s.node.id, s.reason])

describe('updatePlan', () => {
    it('lists peers that allow it by name, with this Mac last and without permission', () => {
        const result = plan(
            node('self', { version: '1.4.0' }, { name: 'AAA' }),
            node('a', old, { name: 'alpha' }),
            node('b', old, { name: 'Zeta' })
        )
        expect(result.update.map(n => n.id)).toEqual(['b', 'a', 'self'])
        expect(result.skip).toEqual([])
    })

    it.each([
        ['offline', node('x', undefined, { status: 'offline' })],
        ['offline', node('x', old, { status: 'offline' })],
        [
            'unverified',
            node('x', old, { identityVerification: 'manual', peerRecordId: 'manual:x' })
        ],
        ['unknown-version', node('x')],
        ['updating', node('x', { ...old, updateStep: 'downloading' })],
        ['updating', node('x', { version: '1.4.0', updateStep: 'waiting' })],
        ['updating', node('x', { ...old, updateStep: 'installing' })],
        ['not-allowed', node('x', { version: '1.4.0' })]
    ])('skips with %s', (reason, row) => {
        expect(reasons(row)).toEqual([['x', reason]])
        expect(plan(row).update).toEqual([])
    })

    it('offers a node whose last update failed', () => {
        expect(plan(node('x', { ...old, updateStep: 'failed' })).update).toHaveLength(1)
    })

    it.each([
        ['offline', node('x', { version: '1.5.0' }, { status: 'offline' })],
        [
            'unverified',
            node(
                'x',
                { version: '1.5.0' },
                { identityVerification: 'manual', peerRecordId: 'manual:x' }
            )
        ]
    ])('reports %s before looking at the version', (reason, row) => {
        expect(reasons(row)).toEqual([['x', reason]])
    })

    it.each(['1.5.0', '1.6.0'])('leaves a node on %s out of both lists', version => {
        expect(plan(node('x', { version, updateStep: 'installing' }))).toEqual({
            update: [],
            skip: []
        })
    })
})

describe('updateTarget', () => {
    it.each([
        [undefined, null],
        [{ version: '1.4.0' }, '1.4.0'],
        [{ version: '1.4.0', latestVersion: '1.5.0' }, '1.5.0'],
        [{ version: '1.6.0', latestVersion: '1.5.0' }, '1.6.0']
    ])('of %o is %s', (app, target) => {
        expect(updateTarget(app)).toBe(target)
    })
})
