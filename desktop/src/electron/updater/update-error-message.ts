// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

export const UPDATE_CHECK_ERROR_MESSAGE = 'Error checking for updates'
const UPDATE_DOWNLOAD_ERROR_MESSAGE = 'Error downloading update'
const UPDATE_INSTALL_ERROR_MESSAGE = 'Error installing update'

export type UpdateOperation = 'check' | 'download' | 'install'

const macMessages = {
    'bad-release': "The update's release information is incomplete. Try again later.",
    'download-failed': "The update couldn't be downloaded. Check your connection and try again.",
    checksum: "The download didn't match the published checksum and was deleted. Try again.",
    location:
        'PAIR can only update itself on Apple Silicon Macs, from the Applications folder, for the user who installed it.',
    'disk-space': "There isn't enough free disk space to update safely.",
    'terminal-open': 'Quit `nvpair` in Terminal, then try again.',
    'other-process': 'Another user on this Mac is running PAIR. Quit it there, then try again.',
    'bad-app': "The downloaded app failed its checks and wasn't installed.",
    'helper-failed': "The installer couldn't start. PAIR wasn't changed."
}

export function userFacingUpdateError(
    operation: UpdateOperation,
    reason?: keyof typeof macMessages
): string {
    if (reason) return macMessages[reason]
    if (operation === 'download') return UPDATE_DOWNLOAD_ERROR_MESSAGE
    if (operation === 'install') return UPDATE_INSTALL_ERROR_MESSAGE
    return UPDATE_CHECK_ERROR_MESSAGE
}
