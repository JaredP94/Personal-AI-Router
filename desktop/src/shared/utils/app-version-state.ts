// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { NodeAppInfo } from '@/shared/types/app-info'

// Match the broker's canonical, ASCII-only app version format.
const APP_VERSION = /^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$(?!\s)/

export function isAppVersion(version: string): boolean {
    return version.length <= 32 && APP_VERSION.test(version)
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

export function sameAppInfo(left?: NodeAppInfo, right?: NodeAppInfo): boolean {
    return (
        left === right ||
        (left?.version === right?.version &&
            left?.latestVersion === right?.latestVersion &&
            left?.updateStep === right?.updateStep)
    )
}
