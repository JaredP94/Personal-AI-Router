// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { NodeAppInfo } from '@/shared/types/app-info'
import type { NodeItem } from '@/shared/types/nodes'
import { compareAppVersions } from '@/shared/utils/app-version-state'
import { isPairPeer } from '@/shared/utils/node-record-key'

export type UpdateSkipReason =
    | 'offline'
    | 'unverified'
    | 'unknown-version'
    | 'updating'
    | 'not-allowed'
    | 'outside-applications'

interface UpdatePlan {
    update: NodeItem[]
    skip: { node: NodeItem; reason: UpdateSkipReason }[]
}

/** The newest version this computer runs or has seen. */
export function updateTarget(app?: NodeAppInfo): string | null {
    if (!app) return null
    const { version, latestVersion } = app
    return latestVersion && compareAppVersions(latestVersion, version) > 0 ? latestVersion : version
}

/** 'current' means there is nothing to do, which puts the node in neither list. */
function classify(
    node: NodeItem,
    selfId: string,
    version: string,
    canInstallHere: boolean
): UpdateSkipReason | 'current' | null {
    if (node.status === 'offline') return 'offline'
    if (!isPairPeer(node)) return 'unverified'
    if (!node.app) return 'unknown-version'
    if (compareAppVersions(node.app.version, version) >= 0) return 'current'
    if (node.id === selfId && !canInstallHere) return 'outside-applications'
    const step = node.app.updateStep
    if (step === 'downloading' || step === 'waiting' || step === 'installing') return 'updating'
    if (node.id !== selfId && !node.app.remoteUpdates) return 'not-allowed'
    return null
}

function compareStrings(a: string, b: string): number {
    return a < b ? -1 : a > b ? 1 : 0
}

/** Who a run to `version` would update, in order, and who it would leave out. */
export function updatePlan(
    nodes: NodeItem[],
    selfId: string,
    version: string,
    canInstallHere: boolean
): UpdatePlan {
    const plan: UpdatePlan = { update: [], skip: [] }
    for (const node of nodes) {
        const reason = classify(node, selfId, version, canInstallHere)
        if (reason === 'current') continue
        if (reason) plan.skip.push({ node, reason })
        else plan.update.push(node)
    }
    // This computer restarts PAIR, so it goes last.
    plan.update.sort(
        (a, b) =>
            Number(a.id === selfId) - Number(b.id === selfId) ||
            compareStrings(a.name, b.name) ||
            compareStrings(a.id, b.id)
    )
    return plan
}
