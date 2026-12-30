// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { NodeAppInfo } from '@/shared/types/app-info'

// Match the broker's canonical, ASCII-only app version format.
const APP_VERSION = /^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$(?!\s)/

export function isAppVersion(version: string): boolean {
    return version.length <= 32 && APP_VERSION.test(version)
}

export function isRequestId(id: string): boolean {
    return /^[0-9a-f]{32}$(?!\s)/.test(id)
}

/** Compare canonical versions without losing precision on long components. */
export function compareAppVersions(left: string, right: string): number {
    const leftParts = left.split('.')
    const rightParts = right.split('.')
    for (let index = 0; index < 3; index++) {
        const a = leftParts[index]
        const b = rightParts[index]
        if (a.length !== b.length) return a.length - b.length
        if (a !== b) return a < b ? -1 : 1
    }
    return 0
}

export type AppVersionState =
    | 'unknown'
    | 'updating'
    | 'waiting'
    | 'failed'
    | 'available'
    | 'unchecked'
    | 'current'

export function appVersionState(
    app: NodeAppInfo | undefined,
    knownLatest: string | null,
    localVersion: string | null
): AppVersionState {
    if (!app) return 'unknown'
    if (app.updateStep === 'downloading' || app.updateStep === 'installing') return 'updating'

    if (app.updateStep === 'waiting') return 'waiting'

    const peerLatest = app.latestVersion
    const newerExists =
        (knownLatest !== null && compareAppVersions(knownLatest, app.version) > 0) ||
        (peerLatest !== undefined && compareAppVersions(peerLatest, app.version) > 0) ||
        // Running a newer version is evidence of one, but not an update check.
        (localVersion !== null && compareAppVersions(localVersion, app.version) > 0)

    if (app.updateStep === 'failed' && newerExists) return 'failed'
    if (newerExists) return 'available'
    if (knownLatest === null && peerLatest === undefined) return 'unchecked'
    return 'current'
}

export function sameAppInfo(left?: NodeAppInfo, right?: NodeAppInfo): boolean {
    return (
        left === right ||
        (left?.version === right?.version &&
            left?.latestVersion === right?.latestVersion &&
            left?.updateStep === right?.updateStep &&
            left?.remoteUpdates === right?.remoteUpdates &&
            left?.requestId === right?.requestId &&
            left?.stepReason === right?.stepReason)
    )
}
