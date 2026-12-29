// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { constants } from 'os'

/** Never return an arbitrary error message or application-supplied code. */
export function systemErrorCode<T>(err: T): string {
    if (!(err instanceof Error) || !('code' in err)) return 'unknown'
    const { code } = err
    return typeof code === 'string' && Object.hasOwn(constants.errno, code) ? code : 'unknown'
}
