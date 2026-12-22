// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useRef, useState } from 'react'
import type { EngineInspectionView } from '@/shared/types/engine-api'

/** The projection belongs to this mounted local view, not to the node inventory. */
export function useEngineInspection() {
    const [view, setView] = useState<EngineInspectionView | null>(null)
    const retry = useRef<(() => void) | null>(null)

    useEffect(() => {
        const api = window.pairApi?.engines
        if (!api) return
        const viewId = crypto.randomUUID()
        let active = true
        let opened = false
        let opening = false
        const unsubscribe = api.onInspection(next => {
            if (active && next.viewId === viewId) setView(next)
        })
        const request = async () => {
            if (!active || opening) return
            const action = opened ? 'refresh' : 'open'
            if (action === 'open') {
                opening = true
                setView({ viewId, status: 'checking' })
            }
            try {
                await api.setInspectionView({ viewId, action })
                opened = true
            } catch {
                if (active) setView({ viewId, status: 'unavailable' })
            } finally {
                if (action === 'open') opening = false
            }
        }
        retry.current = () => void request()
        const close = () => {
            if (!active) return
            active = false
            retry.current = null
            unsubscribe()
            void api.setInspectionView({ viewId, action: 'close' }).catch(() => {})
        }
        // Closing or reloading the overview can unload the page without a React unmount.
        window.addEventListener('pagehide', close, { once: true })
        void request()
        return () => {
            window.removeEventListener('pagehide', close)
            close()
        }
    }, [])

    return { view, refresh: () => retry.current?.() }
}
