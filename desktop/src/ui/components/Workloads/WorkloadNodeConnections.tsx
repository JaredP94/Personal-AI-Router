// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useRef, useState, memo } from 'react'
import { useAssignedWorkloads } from '@/ui/stores/workloads.store'
import type { Workload } from '@/shared/types/workloads'
import { workloadExecutionNodeId, workloadKey } from '@/shared/utils/workloads'
import { getWorkloadStateColor } from '@/ui/utils/colors'
import { connectionPath, sampleConnectionCurve, type CurvePoint } from '@/ui/utils/connection-curve'
import { useWindowFocused } from '@/ui/hooks/useWindowFocused'
import { WORKLOAD_COLOR_MAP } from '@/ui/constants/colors'
import { CONNECTIONS_WIDTH } from '@/ui/constants/app'

// Above this many concurrently *running* connections we drop the per-line
// Gaussian-blur glow (lineGlow) and shrink each glowing bead to a plain dot. Every
// change to the job set repaints all the lines, and a blur per line adds up when a
// burst of jobs lands; the plain dot keeps the "running" signal visible under
// load instead of disappearing.
const HEAVY_LINE_LIMIT = 12

// The bead is a `transform` animation the compositor runs by itself: no script,
// style, layout, or repaint per frame. It replaced an SVG `<animateMotion>`, which
// forced all four on every frame for as long as a job ran.
const BEAD_DURATION_MS = 1000
// Straight steps that approximate the curve. Enough that the bead never visibly
// leaves the line, even on a connector several hundred pixels tall.
const BEAD_SEGMENTS = 32
const BEAD_SIZE = 32
const PLAIN_BEAD_SIZE = 5

// Reproduces the old filtered bead (three stacked circles under three merged
// Gaussian blurs): a white core, the solid dot, its halo, then the fading glow.
function beadBackground(color: string): string {
    const tint = (percent: number) => `color-mix(in srgb, ${color} ${percent}%, transparent)`
    return [
        'radial-gradient(circle, rgb(255 255 255 / 0.5) 0 0.9px, transparent 1.2px)',
        `radial-gradient(circle, ${tint(66)} 0 2.3px, ${tint(38)} 2.7px, ${tint(27)} 4.8px, ${tint(12)} 5.2px, ${tint(8)} 6px, ${tint(5.5)} 7px, ${tint(3.5)} 8px, ${tint(2.2)} 9px, ${tint(0.6)} 12px, transparent 15px)`
    ].join(', ')
}

// The job-card list sits below a fixed filter row + divider that occupy ~52px at
// the top of the column. Lines on the job-card side must never anchor above this,
// or they'd cross into the header/divider and rise over the top of the first
// card. (The connector SVG shares its top edge with the job-list column, so this
// is measured from svg y=0.)
const JOB_LIST_TOP_Y = 54

interface Connection {
    workloadId: string
    nodeId: string
    color: string
    start: CurvePoint
    end: CurvePoint
    path: string
    isRunning: boolean
    animateForward: boolean
}

function connectionsEqual(a: readonly Connection[], b: readonly Connection[]): boolean {
    if (a.length !== b.length) return false
    for (let i = 0; i < a.length; i++) {
        const x = a[i]
        const y = b[i]
        if (
            x.workloadId !== y.workloadId ||
            x.nodeId !== y.nodeId ||
            x.color !== y.color ||
            x.path !== y.path ||
            x.isRunning !== y.isRunning ||
            x.animateForward !== y.animateForward
        )
            return false
    }
    return true
}

function computeConnections(svg: SVGSVGElement, workloads: readonly Workload[]): Connection[] {
    const svgRect = svg.getBoundingClientRect()
    const result: Connection[] = []

    // One pass over the DOM instead of two querySelector calls per workload per
    // frame. With N running jobs the old path issued 2 * N selector queries every
    // animation frame; this issues two querySelectorAll calls total.
    const workloadElByKey = new Map<string, Element>()
    for (const el of document.querySelectorAll('[data-workload-key]')) {
        const key = el.getAttribute('data-workload-key')
        if (key !== null) workloadElByKey.set(key, el)
    }
    const nodeElById = new Map<string, Element>()
    for (const el of document.querySelectorAll('[data-node-id]')) {
        const id = el.getAttribute('data-node-id')
        if (id !== null) nodeElById.set(id, el)
    }

    for (const workload of workloads) {
        const executionNodeId = workloadExecutionNodeId(workload)
        if (!executionNodeId) continue

        const workloadEl = workloadElByKey.get(workloadKey(workload))
        const nodeEl = nodeElById.get(executionNodeId)
        if (!workloadEl || !nodeEl) continue

        const workloadRect = workloadEl.getBoundingClientRect()
        const nodeRect = nodeEl.getBoundingClientRect()

        const chartEl = nodeEl.querySelector('[data-node-gpu-chart-anchor]')
        const chartRect = chartEl?.getBoundingClientRect()
        const nodeAnchorY =
            chartRect && chartRect.width > 0 && chartRect.height > 0
                ? chartRect.top + chartRect.height / 2 - svgRect.top
                : nodeRect.top + nodeRect.height / 2 - svgRect.top

        const nodeIsLeft = nodeRect.left < workloadRect.left
        // Clamp the job anchor between the top of the job-card list (below the
        // filter row + divider) and the connector's bottom edge. A running job
        // scrolled out of view keeps its line pinned to the edge it scrolled past
        // instead of vanishing (which reads as "nothing running") or shooting up
        // over the list header/divider.
        const workloadAnchorY = Math.max(
            JOB_LIST_TOP_Y,
            Math.min(svgRect.height, workloadRect.top + 10 - svgRect.top)
        )

        let startX: number, startY: number, endX: number, endY: number
        if (nodeIsLeft) {
            startX = nodeRect.right - svgRect.left
            startY = nodeAnchorY
            endX = workloadRect.left - svgRect.left
            endY = workloadAnchorY
        } else {
            startX = workloadRect.right - svgRect.left
            startY = workloadAnchorY
            endX = nodeRect.left - svgRect.left
            endY = nodeAnchorY
        }

        const start = { x: startX, y: startY }
        const end = { x: endX, y: endY }

        const color = getWorkloadStateColor(workload.state)
        result.push({
            workloadId: workloadKey(workload),
            nodeId: executionNodeId,
            color: `${WORKLOAD_COLOR_MAP[color]}${workload.state === 'running' ? 'FF' : '88'}`,
            start,
            end,
            path: connectionPath(start, end),
            isRunning: workload.state === 'running',
            animateForward: !nodeIsLeft
        })
    }

    return result
}

/**
 * The dot that travels a running job's connector, from the job card to the node.
 *
 * One animation lives for as long as the bead is mounted. When the connector
 * moves (scroll, resize, a card expanding) only its keyframes are replaced, so
 * the bead carries on from where it was instead of jumping back to the start.
 */
function ConnectionBead({
    connection,
    plain,
    paused
}: {
    connection: Connection
    plain: boolean
    paused: boolean
}) {
    const beadRef = useRef<HTMLDivElement>(null)
    const animationRef = useRef<Animation | null>(null)
    const { start, end, animateForward, color } = connection

    useEffect(() => {
        const bead = beadRef.current
        if (!bead) return
        const animation = bead.animate([], {
            duration: BEAD_DURATION_MS,
            iterations: Infinity
        })
        animationRef.current = animation
        return () => {
            animation.cancel()
            animationRef.current = null
        }
    }, [])

    useEffect(() => {
        const effect = animationRef.current?.effect
        if (!(effect instanceof KeyframeEffect)) return
        const points = sampleConnectionCurve(start, end, BEAD_SEGMENTS)
        if (!animateForward) points.reverse()
        effect.setKeyframes(
            points.map(point => ({
                transform: `translate(${point.x.toFixed(2)}px, ${point.y.toFixed(2)}px)`
            }))
        )
    }, [start, end, animateForward])

    useEffect(() => {
        const animation = animationRef.current
        if (!animation) return
        if (paused) animation.pause()
        else animation.play()
    }, [paused])

    const size = plain ? PLAIN_BEAD_SIZE : BEAD_SIZE
    return (
        <div
            ref={beadRef}
            className="absolute top-0 left-0 rounded-full"
            style={{
                width: `${size}px`,
                height: `${size}px`,
                margin: `${-size / 2}px 0 0 ${-size / 2}px`,
                background: plain ? color : beadBackground(color),
                opacity: plain ? 0.7 : 1,
                willChange: 'transform'
            }}
        />
    )
}

function WorkloadNodeConnections({
    className,
    style
}: {
    className?: string
    style?: React.CSSProperties
}) {
    const [connections, setConnections] = useState<Connection[]>([])
    const wrapperRef = useRef<HTMLDivElement>(null)
    const svgRef = useRef<SVGSVGElement>(null)
    const rafId = useRef(0)
    const loopRunning = useRef(false)

    const assignedWorkloads = useAssignedWorkloads()
    const windowFocused = useWindowFocused()
    const workloadsRef = useRef(assignedWorkloads)
    workloadsRef.current = assignedWorkloads

    const connectionsRef = useRef(connections)
    connectionsRef.current = connections

    // The connector only needs to re-measure while something is actually moving:
    // the job set changing, a scroll in either list, or a layout resize. A
    // permanent 60fps loop thrashed layout with getBoundingClientRect every frame
    // for every job even when nothing moved. Instead we run the rAF loop only
    // inside a short "awake" window that interactions extend, and let it sleep
    // once geometry settles. The beads keep animating while the loop sleeps.
    //
    // The loop reads live data from refs, so it only needs to start/stop with
    // `assignedWorkloads`; defining `tick`/`wake` inside the effect keeps them off
    // the dependency list. The cleanup cancels the frame and listeners on both
    // restart and unmount.
    useEffect(() => {
        if (assignedWorkloads.length === 0) {
            setConnections([])
            return
        }

        const QUIET_MS = 350
        let wakeUntil = performance.now() + QUIET_MS

        function ensureRunning() {
            if (loopRunning.current) return
            loopRunning.current = true
            rafId.current = requestAnimationFrame(tick)
        }

        function wake() {
            wakeUntil = performance.now() + QUIET_MS
            ensureRunning()
        }

        function tick() {
            const workloads = workloadsRef.current

            // No work to do: stop cleanly. This effect restarts the loop when jobs return.
            if (workloads.length === 0) {
                loopRunning.current = false
                rafId.current = 0
                if (connectionsRef.current.length > 0) setConnections([])
                return
            }

            let changed = false
            try {
                const svg = svgRef.current
                if (svg) {
                    const next = computeConnections(svg, workloads)
                    // Avoid a re-render every frame: only commit when something moved.
                    if (!connectionsEqual(connectionsRef.current, next)) {
                        changed = true
                        setConnections(next)
                    }
                }
            } catch {
                // A transient compute/DOM error must never kill the loop (otherwise
                // `loopRunning` would latch and lines would vanish for the session).
            } finally {
                const now = performance.now()
                // Keep the loop awake while geometry is still settling.
                if (changed) wakeUntil = now + QUIET_MS
                if (now < wakeUntil && workloadsRef.current.length > 0) {
                    rafId.current = requestAnimationFrame(tick)
                } else {
                    loopRunning.current = false
                    rafId.current = 0
                }
            }
        }

        // Initial measure when the job set changes.
        loopRunning.current = true
        rafId.current = requestAnimationFrame(tick)

        const onInteraction = () => wake()
        // Capture phase catches scrolls from the nested OverlayScrollbars viewports
        // without needing a handle to them.
        document.addEventListener('scroll', onInteraction, { capture: true, passive: true })
        window.addEventListener('resize', onInteraction, { passive: true })

        // A node/workload card expand-collapse (grid-template-rows over 250ms),
        // nested engine-row expand, or list add/remove/reorder moves a radial
        // chart without scrolling, resizing the window, resizing this 60px strip,
        // or changing the job set — so none of the triggers above fire and the
        // lines would stay pinned to stale positions. Watch the two growing list
        // content containers instead of this wrapper: the ResizeObserver fires per
        // frame while a card's height animates and on add/remove, and the
        // MutationObserver (childList/subtree only) catches reorders that don't
        // change the container's own height. Both just wake() the existing loop,
        // which then follows the motion to completion and sleeps. Attribute
        // mutations are intentionally not observed so the radial metric animation,
        // NodeActive opacity fades, and box-shadow transitions (constant inline-
        // style churn that never moves layout) can't wake it.
        const ro = new ResizeObserver(onInteraction)
        const wrapper = wrapperRef.current
        if (wrapper) ro.observe(wrapper)
        // This bar is outside the scroller but pushes the node cards down.
        const updateBar = document.querySelector('[data-node-update-bar]')
        if (updateBar) ro.observe(updateBar)

        const mutationObservers: MutationObserver[] = []
        for (const selector of ['[data-node-list-content]', '[data-workload-list-content]']) {
            const contentEl = document.querySelector(selector)
            if (!contentEl) continue
            ro.observe(contentEl)
            const mo = new MutationObserver(onInteraction)
            mo.observe(contentEl, { childList: true, subtree: true })
            mutationObservers.push(mo)
        }

        return () => {
            cancelAnimationFrame(rafId.current)
            rafId.current = 0
            loopRunning.current = false
            document.removeEventListener('scroll', onInteraction, { capture: true })
            window.removeEventListener('resize', onInteraction)
            ro.disconnect()
            for (const mo of mutationObservers) mo.disconnect()
        }
    }, [assignedWorkloads])

    const runningCount = connections.reduce((n, c) => (c.isRunning ? n + 1 : n), 0)
    const heavy = runningCount > HEAVY_LINE_LIMIT

    return (
        <div
            ref={wrapperRef}
            className={`min-w-0 shrink-0 relative ${className}`}
            style={{ width: `${CONNECTIONS_WIDTH}px`, ...style }}
        >
            <svg
                ref={svgRef}
                className="absolute top-0 left-0 w-full h-full pointer-events-none overflow-visible"
            >
                <defs>
                    <filter id="lineGlow" x="-50%" y="-50%" width="200%" height="200%">
                        <feGaussianBlur in="SourceGraphic" stdDeviation="2" result="blur" />
                        <feColorMatrix
                            in="blur"
                            type="matrix"
                            values="1 0 0 0 0  0 1 0 0 0  0 0 1 0 0  0 0 0 0.15 0"
                            result="glow"
                        />
                        <feMerge>
                            <feMergeNode in="glow" />
                            <feMergeNode in="SourceGraphic" />
                        </feMerge>
                    </filter>

                    {/* Vertical-only clip: CSS cannot express overflow-x visible +
                        overflow-y hidden, but this can. Lines may still bridge
                        left/right across the panels, but can never render above the
                        content row (over ContentBar/title) or below it. The rect
                        spans the SVG height (= content row height) via height="100%"
                        and a very wide horizontal range. */}
                    <clipPath id="connClip" clipPathUnits="userSpaceOnUse">
                        <rect x="-9999" y="0" width="19998" height="100%" />
                    </clipPath>
                </defs>

                <g clipPath="url(#connClip)">
                    {connections.map(connection => (
                        <path
                            key={`${connection.workloadId}-${connection.nodeId}`}
                            d={connection.path}
                            stroke={connection.color}
                            strokeWidth="2"
                            fill="none"
                            opacity={connection.isRunning ? '0.8' : '0.6'}
                            strokeLinecap="round"
                            filter={!heavy && connection.isRunning ? 'url(#lineGlow)' : undefined}
                        />
                    ))}
                </g>
            </svg>

            {/* Beads ride above the lines as their own layers. `clip` on the
                vertical axis only matches the SVG's connClip: a bead may cross
                sideways into the panels but never above or below the content row. */}
            <div
                className="absolute inset-0 pointer-events-none"
                style={{ overflowX: 'visible', overflowY: 'clip' }}
            >
                {connections.map(
                    connection =>
                        connection.isRunning && (
                            <ConnectionBead
                                key={`${connection.workloadId}-${connection.nodeId}`}
                                connection={connection}
                                plain={heavy}
                                paused={!windowFocused}
                            />
                        )
                )}
            </div>
        </div>
    )
}

export default memo(WorkloadNodeConnections)
