// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { expect, it } from 'vitest'
import type { NodeAppInfo } from '@/shared/types/app-info'
import { appVersionState, type AppVersionState } from '@/shared/utils/app-version-state'

interface VersionCase {
    scenario: string
    app?: NodeAppInfo
    knownLatest: string | null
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
    }
])('reports $expected when $scenario', ({ app, knownLatest, expected }) => {
    expect(appVersionState(app, knownLatest)).toBe(expected)
})
