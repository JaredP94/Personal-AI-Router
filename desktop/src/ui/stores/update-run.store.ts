// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { create } from 'zustand'
import type { UpdateRun, UpdateRunView } from '@/shared/types/update-run'

interface UpdateRunStore {
    supported: boolean
    run: UpdateRun | null
    /** A start is waiting for its answer. */
    sending: boolean
    startFailed: boolean
    dismissedRunId: string | null
    initialize: () => Promise<void>
    refresh: () => Promise<void>
    start: (nodes: string[], version: string) => Promise<void>
    dismiss: () => void
    clearStartError: () => void
    cleanup: () => void
    reset: () => void
}

const DISMISSED_RUN_KEY = 'pair.dismissedUpdateRunId'

const EMPTY = {
    supported: false,
    run: null,
    sending: false,
    startFailed: false,
    dismissedRunId: null
}

let unsubscribe: (() => void) | null = null
let revision = 0

/** The broker's update run as the main process reports it; no run logic lives here. */
export const useUpdateRunStore = create<UpdateRunStore>((set, get) => {
    const apply = ({ supported, run }: UpdateRunView) => {
        revision++
        const isNew = run !== null && run.id !== get().run?.id
        set({ supported, run, ...(isNew ? { startFailed: false } : {}) })
    }

    return {
        ...EMPTY,

        initialize: async () => {
            get().cleanup()
            if (!window.pairApi) return
            try {
                const dismissedRunId = window.localStorage?.getItem(DISMISSED_RUN_KEY)
                if (dismissedRunId) set({ dismissedRunId })
            } catch {
                // Storage may be disabled. Dismissal still works in this window.
            }
            // Subscribe first: a push during the read is newer than its answer.
            unsubscribe = window.pairApi.updates.onRun(apply)
            await get().refresh()
        },

        refresh: async () => {
            const baseline = revision
            try {
                const view = await window.pairApi.updates.getRun()
                if (baseline === revision) apply(view)
            } catch {
                console.error('Failed to read the update run')
            }
        },

        start: async (nodes, version) => {
            const { sending, run } = get()
            if (sending || (run && !run.finished)) return
            set({ sending: true, startFailed: false })
            let accepted = false
            try {
                accepted = await window.pairApi.updates.start(nodes, version)
            } catch {
                // Report a failed request like a refusal, unless a run is already underway.
            } finally {
                const current = get().run
                set({ sending: false, startFailed: !accepted && (!current || current.finished) })
            }
        },

        dismiss: () => {
            const run = get().run
            if (!run?.finished) return
            set({ dismissedRunId: run.id })
            try {
                window.localStorage?.setItem(DISMISSED_RUN_KEY, run.id)
            } catch {
                // Keep the in-memory dismissal even if storage is unavailable.
            }
        },

        clearStartError: () => set({ startFailed: false }),

        cleanup: () => {
            revision++
            unsubscribe?.()
            unsubscribe = null
        },

        reset: () => {
            get().cleanup()
            set(EMPTY)
        }
    }
})
