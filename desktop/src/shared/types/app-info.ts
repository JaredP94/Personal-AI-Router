// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

export type AppUpdateStep = 'downloading' | 'installing' | 'failed'

/** Display-only PAIR application details. */
export interface NodeAppInfo {
    version: string
    latestVersion?: string
    updateStep?: AppUpdateStep
}
