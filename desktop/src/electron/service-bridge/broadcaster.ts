// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { BrowserWindow } from 'electron'
import type { ServiceBridgePushMessage } from '@/shared/types/service-bridge'
import type { WsPushChannel, WsPushPayload } from '@/shared/types/ws-channels'
import { publishPush } from './push-bus'

interface PushTargetWindow {
    isDestroyed: () => boolean
    webContents: {
        isDestroyed: () => boolean
        send: (channel: string, message: ServiceBridgePushMessage<'state:request-refresh'>) => void
    }
}

const PUSH_CHANNEL = 'service-bridge:push'
const staleHiddenWindows = new WeakSet<PushTargetWindow>()

export function emitBridgePush<C extends WsPushChannel>(
    channel: C,
    payload: WsPushPayload<C>
): void {
    const message: ServiceBridgePushMessage<C> = { channel, payload }
    for (const window of BrowserWindow.getAllWindows()) {
        if (window.isDestroyed() || window.webContents.isDestroyed()) continue
        if (!window.isVisible() || window.isMinimized()) {
            staleHiddenWindows.add(window)
            continue
        }
        window.webContents.send(PUSH_CHANNEL, message)
    }
    // Mirror to in-process subscribers so non-window consumers see the same
    // reactive stream as the UI.
    publishPush(channel, payload)
}

/**
 * Ask a window that missed pushes while hidden or minimized to resync its
 * snapshots once when it becomes visible again.
 */
export function flushHiddenWindowIfStale(window: PushTargetWindow): void {
    if (window.isDestroyed() || window.webContents.isDestroyed()) return
    if (!staleHiddenWindows.delete(window)) return
    const message: ServiceBridgePushMessage<'state:request-refresh'> = {
        channel: 'state:request-refresh',
        payload: undefined
    }
    window.webContents.send(PUSH_CHANNEL, message)
}
