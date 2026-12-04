// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useMemo, useRef } from 'react'
import { useWindowFocused } from '@/ui/hooks/useWindowFocused'
import { setLoopRunning, steppedEasing } from '@/ui/utils/looping-animation'
import './NodeActive.css'

export default function NodeActive({ show, color }: { show: boolean; color: string }) {
    const windowFocused = useWindowFocused()
    const containerRef = useRef<HTMLDivElement>(null)

    // The rings are CSS animations; this takes over their clock. They step at
    // the shared loop frame rate and stop while the window is unfocused.
    useEffect(() => {
        const container = containerRef.current
        if (!show || !container) return
        for (const animation of container.getAnimations({ subtree: true })) {
            // Skips the box-shadow and opacity transitions, which run once and end.
            if (!(animation instanceof CSSAnimation)) continue
            const duration = animation.effect?.getComputedTiming().duration
            if (typeof duration !== 'number') continue
            animation.effect?.updateTiming({ easing: steppedEasing(duration) })
            setLoopRunning(animation, windowFocused)
        }
    }, [show, windowFocused])

    const borderColor = useMemo(() => {
        if (!show) return { first: '', second: '', third: '', fourth: '' }
        const first = `${color}87`
        const second = `${color}30`
        const third = `${color}75`
        const fourth = `${color}35`
        return {
            first,
            second,
            third,
            fourth
        }
    }, [color, show])

    const activeShadow = useMemo(() => {
        if (!show) return ''
        return `0 0 2px 1px ${borderColor.first}, 0 0 15px ${borderColor.second}, 0 0 30px ${borderColor.third}, 0 0 60px ${borderColor.fourth}`
    }, [borderColor, show])

    const ringClass = useMemo(() => {
        return `ring-item`
    }, [])

    const style = useMemo(() => {
        return {
            // borderColor: color
            color
        }
    }, [color])

    const glowStyle = useMemo(() => {
        return {
            boxShadow: activeShadow
        }
    }, [activeShadow])

    if (!show) {
        return null
    }

    return (
        <div
            ref={containerRef}
            className={`ring-outer-container transition-opacity duration-300`}
            style={{ opacity: 1 }}
        >
            <div className="ring-inner-container">
                <div className="ring-glow" style={glowStyle} />
                <div className={ringClass} style={style} data-index="0" />
                <div className={ringClass} style={style} data-index="1" />
                <div className={ringClass} style={style} data-index="2" />
                <div className={ringClass} style={style} data-index="3" />
                <div className={ringClass} style={style} data-index="4" />
                <div className={ringClass} style={style} data-index="5" />
            </div>
        </div>
    )
}
