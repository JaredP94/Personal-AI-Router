// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

export type AppUpdateStep = 'downloading' | 'waiting' | 'installing' | 'failed'

/** Why a remote update request failed. */
export type AppUpdateStepReason = 'busy' | 'stopped'

/** Display-only PAIR application details. */
export interface NodeAppInfo {
    version: string
    latestVersion?: string
    updateStep?: AppUpdateStep
    /** Set only where a paired node's request could be accepted. */
    remoteUpdates?: boolean
    /** The remote request this step belongs to; with no step, its update was confirmed. */
    requestId?: string
    stepReason?: AppUpdateStepReason
}
