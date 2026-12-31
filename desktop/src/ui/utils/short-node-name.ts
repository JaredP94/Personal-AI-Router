// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

const MAX_NAME_LENGTH = 32

/** A computer's name comes from that computer, so bound what a sentence shows. */
export function shortNodeName(name: string): string {
    const characters = Array.from(name)
    if (characters.length === 0) return 'Another computer'
    if (characters.length <= MAX_NAME_LENGTH) return name
    return `${characters.slice(0, MAX_NAME_LENGTH - 1).join('')}…`
}
