// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { BrowserWindow } from 'electron'
import { createStructuredLogger } from '@/shared/utils/log'

const log = createStructuredLogger('app')

const ACTIVE_SAMPLE_INTERVAL_MS = 500
const IDLE_SAMPLE_INTERVAL_MS = 2_000

// Report only stalls long enough to be user-visible or to distort a timing
// measurement. Ordinary scheduling jitter sits in the tens of milliseconds.
const STALL_REPORT_THRESHOLD_MS = 1_000

let timer: ReturnType<typeof setTimeout> | null = null

function currentSampleIntervalMs(): number {
    try {
        return BrowserWindow.getAllWindows().some(
            w => !w.isDestroyed() && w.isVisible() && !w.isMinimized() && w.isFocused()
        )
            ? ACTIVE_SAMPLE_INTERVAL_MS
            : IDLE_SAMPLE_INTERVAL_MS
    } catch {
        return IDLE_SAMPLE_INTERVAL_MS
    }
}

/**
 * Report when the main process's event loop stops running.
 *
 * A blocked main process is invisible in the structured log by construction:
 * every backend line reaches the log through this process, so while it is stuck
 * the whole tree appears silent, and shutdown or startup timings measured with
 * setTimeout are inflated by however long the loop was away. That produces field
 * logs where a gap looks like a backend hang and a grace period looks like a
 * child refusing to exit.
 *
 * The timeout is deliberately the instrument: when the loop is blocked this
 * callback runs late, and how late is the measurement. It is unref'd so it never
 * holds the process open, and it is never stopped — teardown is exactly when the
 * measurement matters most — while slowing to 2 s when no window is focused.
 */
export function startEventLoopMonitor(): void {
    if (timer) return

    const scheduleNext = (): void => {
        const intervalMs = currentSampleIntervalMs()
        const scheduledAt = Date.now()
        timer = setTimeout(() => {
            const now = Date.now()
            const blockedMs = now - scheduledAt - intervalMs
            if (blockedMs >= STALL_REPORT_THRESHOLD_MS) {
                log.warn({
                    sublevel: 'lifecycle',
                    message: `Main process event loop blocked for ${blockedMs}ms`
                })
            }
            scheduleNext()
        }, intervalMs)
        timer.unref()
    }

    scheduleNext()
}
