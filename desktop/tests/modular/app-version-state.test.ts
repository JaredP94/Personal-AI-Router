// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { expect, it } from 'vitest'
import type { NodeAppInfo } from '@/shared/types/app-info'
import {
    appVersionState,
    isRequestId,
    sameAppInfo,
    type AppVersionState
} from '@/shared/utils/app-version-state'

interface VersionCase {
    scenario: string
    app?: NodeAppInfo
    knownLatest: string | null
    localVersion?: string
    expected: AppVersionState
}

it.each<VersionCase>([
    { scenario: 'no record', knownLatest: '1.5.0', expected: 'unknown' },
    {
        scenario: 'downloading takes precedence over available',
        app: { version: '1.4.0', latestVersion: '1.5.0', updateStep: 'downloading' },
        knownLatest: null,
        expected: 'updating'
    },
    {
        scenario: 'waiting for jobs, even with a newer version known',
        app: { version: '1.4.0', updateStep: 'waiting', requestId: 'a'.repeat(32) },
        knownLatest: '1.5.0',
        expected: 'waiting'
    },
    {
        scenario: 'installing takes precedence over unchecked',
        app: { version: '1.4.0', updateStep: 'installing' },
        knownLatest: null,
        expected: 'updating'
    },
    {
        scenario: 'failed takes precedence over available',
        app: { version: '1.4.0', updateStep: 'failed' },
        knownLatest: '1.5.0',
        expected: 'failed'
    },
    {
        scenario: 'failed with no newer version known',
        app: { version: '1.4.0', latestVersion: '1.4.0', updateStep: 'failed' },
        knownLatest: null,
        expected: 'current'
    },
    {
        scenario: 'failed with no latest version known',
        app: { version: '1.4.0', updateStep: 'failed' },
        knownLatest: null,
        expected: 'unchecked'
    },
    {
        scenario: 'peer knows of a newer version than the local feed',
        app: { version: '1.4.0', latestVersion: '1.5.0' },
        knownLatest: '1.4.0',
        expected: 'available'
    },
    {
        scenario: '1.10.0 is newer than 1.9.0 even with an older peer feed',
        app: { version: '1.9.0', latestVersion: '1.8.0' },
        knownLatest: '1.10.0',
        expected: 'available'
    },
    {
        scenario: 'version parts too long for Number compare exactly',
        app: { version: '1.9007199254740992.0' },
        knownLatest: '1.9007199254740993.0',
        expected: 'available'
    },
    {
        scenario: 'neither side has checked for an update',
        app: { version: '1.4.0' },
        knownLatest: null,
        expected: 'unchecked'
    },
    {
        scenario: 'peer runs the known latest version',
        app: { version: '1.4.0' },
        knownLatest: '1.4.0',
        expected: 'current'
    },
    {
        scenario: 'peer runs a newer version than either feed knows',
        app: { version: '1.5.0', latestVersion: '1.4.0' },
        knownLatest: '1.3.0',
        expected: 'current'
    },
    {
        scenario: 'this computer runs a newer version than a stale feed on both sides',
        app: { version: '1.4.0', latestVersion: '1.4.0' },
        knownLatest: null,
        localVersion: '1.5.0',
        expected: 'available'
    },
    {
        scenario: 'this computer is newer and neither side has checked',
        app: { version: '1.4.0' },
        knownLatest: null,
        localVersion: '1.5.0',
        expected: 'available'
    },
    {
        scenario: 'this computer runs the same version and neither side has checked',
        app: { version: '1.4.0' },
        knownLatest: null,
        localVersion: '1.4.0',
        expected: 'unchecked'
    },
    {
        scenario: 'this computer is older and neither side has checked',
        app: { version: '1.4.0' },
        knownLatest: null,
        localVersion: '1.3.0',
        expected: 'unchecked'
    },
    {
        scenario: 'a failed peer is older than this computer',
        app: { version: '1.4.0', updateStep: 'failed' },
        knownLatest: null,
        localVersion: '1.5.0',
        expected: 'failed'
    }
])('reports $expected when $scenario', ({ app, knownLatest, localVersion, expected }) => {
    expect(appVersionState(app, knownLatest, localVersion ?? null)).toBe(expected)
})

it.each<{ field: string; change: Partial<NodeAppInfo> }>([
    { field: 'requestId', change: { requestId: 'b'.repeat(32) } },
    { field: 'stepReason', change: { stepReason: 'busy' } },
    { field: 'remoteUpdates', change: { remoteUpdates: true } }
])('counts a changed $field as a new record', ({ change }) => {
    const record: NodeAppInfo = { version: '1.4.0', updateStep: 'failed' }
    expect(sameAppInfo(record, { ...record })).toBe(true)
    expect(sameAppInfo(record, { ...record, ...change })).toBe(false)
})

it('accepts only a 32-digit lowercase hex request id', () => {
    const id = '0123456789abcdef'.repeat(2)
    expect(isRequestId(id)).toBe(true)
    for (const bad of [`${id}\n`, `\n${id}`, id.toUpperCase(), id.slice(1), `${id}0`])
        expect(isRequestId(bad)).toBe(false)
})
