// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { NodeStatuses } from '@/shared/constants/nodes'
import { SystemTopology } from '@/shared/types/hardware'
import type { EngineNativeView } from '@/shared/types/metrics'
import type { NodeAppInfo } from '@/shared/types/app-info'
import { PlatformDisplayName } from '@/shared/types/platform'

import type { NodeRecordIdentity } from '@/shared/utils/node-record-key'

export type NodeStatus = (typeof NodeStatuses)[number]

export interface NodeItem extends NodeRecordIdentity {
    id: string
    name: string
    status: NodeStatus
    ipAddress: string
    port: number
    allIpAddresses: string[]
    topology: SystemTopology
    os: PlatformDisplayName
    /**
     * The engine's own view of itself, as the engine published it.
     *
     * Absent means the engine has no native view — it publishes no admin API,
     * or it could not be reached and never produced one. It is the engine's
     * own account of its work, so it includes traffic PAIR did not route and
     * is shown beside PAIR's own counters, never merged into them.
     */
    engineNative?: EngineNativeView
    app?: NodeAppInfo
    /** The broker confirmed a current verified remote source without an app record. */
    appUnreported?: boolean
}
