// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { safeHandle } from '@/electron/ipc/safe-handle'
import {
    checkForUpdates,
    downloadUpdate,
    getUpdateStatus,
    quitAndInstallUpdate
} from '@/electron/updater'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import { macUpdateEnabled } from '@/electron/updater/mac-update-files'

export function registerUpdateIpc(): void {
    safeHandle('update:get-status', async () => getUpdateStatus())

    safeHandle('update:check', async () => {
        await checkForUpdates()
    })

    safeHandle('update:download', async () => {
        await downloadUpdate()
    })

    safeHandle('update:install', async () => {
        await quitAndInstallUpdate()
    })

    // null: this computer can't take update requests, so there is no setting to show.
    safeHandle('update:get-remote-allowed', async () =>
        macUpdateEnabled() && process.arch === 'arm64'
            ? { allowed: await getModularSupervisor().remoteUpdatesSetting() }
            : null
    )

    safeHandle('update:set-remote-allowed', async (_event, allowed) =>
        getModularSupervisor().setRemoteUpdatesSetting(allowed === true)
    )
}
