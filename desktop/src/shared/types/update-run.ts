// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

export type UpdateRunState =
    | 'pending'
    | 'asking'
    | 'updating'
    | 'updated'
    | 'failed'
    | 'not-started'

export interface UpdateRunNode {
    nodeId: string
    name: string
    state: UpdateRunState
    reason: string
}

/** The broker's one-at-a-time update of several computers. */
export interface UpdateRun {
    id: string
    version: string
    nodes: UpdateRunNode[]
    finished: boolean
}

export interface UpdateRunView {
    /** Whether this computer can start an update on others. */
    supported: boolean
    /** Whether an update run can install on this Mac too. */
    canInstallHere: boolean
    run: UpdateRun | null
}
