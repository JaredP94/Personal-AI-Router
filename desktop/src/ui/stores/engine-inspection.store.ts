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
        const unsubscribe = api.onInspection(next => {
            if (active && next.viewId === viewId) setView(next)
        })
        const request = (action: 'open' | 'refresh') => {
            void api.setInspectionView({ viewId, action }).catch(() => {
                if (active) setView({ viewId, status: 'unavailable' })
            })
        }
        setView({ viewId, status: 'checking' })
        retry.current = () => request('refresh')
        const close = () => {
            if (!active) return
            active = false
            retry.current = null
            unsubscribe()
            void api.setInspectionView({ viewId, action: 'close' }).catch(() => {})
        }
        // Closing or reloading the overview can unload the page without a React unmount.
        window.addEventListener('pagehide', close, { once: true })
        request('open')
        return () => {
            window.removeEventListener('pagehide', close)
            close()
        }
    }, [])

    return { view, refresh: () => retry.current?.() }
}
