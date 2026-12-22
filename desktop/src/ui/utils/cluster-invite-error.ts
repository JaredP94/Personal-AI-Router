// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { APP_DISPLAY_NAME } from '@/shared/constants/app'

const DEFAULT_INVITE_ERROR = `Could not invite that node. Check the IP address, port, and that ${APP_DISPLAY_NAME} is running on the other machine, then try again.`

/**
 * Shown when a pairing session has ended and can no longer be answered.
 */
const INVITE_SESSION_ENDED_MESSAGE =
    'This invitation is no longer valid — ask the inviting node to send a new one.'

export function formatInboundInviteFailure(reason: string): string {
    if (reason === 'pin-attempts-exhausted')
        return `No PIN attempts remain. ${INVITE_SESSION_ENDED_MESSAGE}`
    if (reason === 'incorrect-pin') return `Incorrect PIN. ${INVITE_SESSION_ENDED_MESSAGE}`
    return `Pairing failed. ${INVITE_SESSION_ENDED_MESSAGE}`
}

export function formatClusterInviteError(message: string | null | undefined): string {
    const normalizedMessage = message ?? DEFAULT_INVITE_ERROR
    const normalized = normalizedMessage.toLowerCase()

    // Normalize terminal session errors without exposing an internal code.
    if (
        normalized.includes('-32001') ||
        normalized.includes('invite session evicted') ||
        normalized.includes('incorrect pin')
    ) {
        return INVITE_SESSION_ENDED_MESSAGE
    }

    if (normalized.includes('deadline_exceeded') || normalized.includes('deadline exceeded')) {
        return `Could not reach that node before the connection timed out. Check the IP address, port, and that ${APP_DISPLAY_NAME} is running on the other machine, then try again.`
    }

    if (
        normalized.includes('unavailable') ||
        normalized.includes('econnrefused') ||
        normalized.includes('connection refused') ||
        normalized.includes('name resolution')
    ) {
        return 'Could not connect to that node. Check the IP address, join port, and that the other machine is online.'
    }

    return normalizedMessage
}
