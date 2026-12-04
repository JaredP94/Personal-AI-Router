// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import { connectionPath, sampleConnectionCurve } from '@/ui/utils/connection-curve'

/**
 * The connector's moving bead used to be an SVG `<animateMotion>` along the
 * connection path. It is now a transform animation whose keyframes come from
 * `sampleConnectionCurve`, so the samples must trace the same curve at the same
 * constant speed or the bead would drift off the line it is drawn on.
 */

const START = { x: 0, y: 100 }
const END = { x: 60, y: 20 }

// Where Chromium placed an `<animateMotion path="M 0,100 C 30,100 30,20 60,20">`
// bead at each fraction of its duration (read back with `setCurrentTime`).
const SMIL_REFERENCE: { fraction: number; x: number; y: number }[] = [
    { fraction: 0.1, x: 9.9, y: 96.6 },
    { fraction: 0.25, x: 19.6, y: 84.4 },
    { fraction: 0.5, x: 30, y: 60 },
    { fraction: 0.75, x: 40.4, y: 35.6 },
    { fraction: 0.9, x: 50.1, y: 23.4 }
]

describe('connectionPath', () => {
    it('draws a cubic Bézier with horizontal tangents at both ends', () => {
        expect(connectionPath(START, END)).toBe('M 0,100 C 30,100 30,20 60,20')
    })

    it('keeps the control offset positive when the curve runs right to left', () => {
        expect(connectionPath({ x: 60, y: 20 }, { x: 0, y: 100 })).toBe(
            'M 60,20 C 90,20 -30,100 0,100'
        )
    })
})

describe('sampleConnectionCurve', () => {
    it('returns one more point than segments, from start to end', () => {
        const points = sampleConnectionCurve(START, END, 20)
        expect(points).toHaveLength(21)
        expect(points[0]).toEqual(START)
        expect(points[20].x).toBeCloseTo(END.x, 6)
        expect(points[20].y).toBeCloseTo(END.y, 6)
    })

    it('matches where animateMotion placed the bead', () => {
        const points = sampleConnectionCurve(START, END, 20)
        for (const reference of SMIL_REFERENCE) {
            const point = points[Math.round(reference.fraction * 20)]
            expect(Math.abs(point.x - reference.x)).toBeLessThan(0.15)
            expect(Math.abs(point.y - reference.y)).toBeLessThan(0.15)
        }
    })

    // Equal distance along the curve; the straight-line gaps differ by the few
    // percent that a chord cuts off a bend.
    it('spaces the points evenly along the curve', () => {
        const points = sampleConnectionCurve({ x: 0, y: 500 }, { x: 60, y: 0 }, 32)
        const steps = points
            .slice(1)
            .map((point, i) => Math.hypot(point.x - points[i].x, point.y - points[i].y))
        const longest = Math.max(...steps)
        const shortest = Math.min(...steps)
        expect(longest - shortest).toBeLessThan(longest * 0.06)
    })

    it('holds still on a zero-length curve', () => {
        const point = { x: 12, y: 34 }
        const points = sampleConnectionCurve(point, point, 4)
        expect(points).toHaveLength(5)
        for (const sample of points) {
            expect(sample.x).toBeCloseTo(12, 9)
            expect(sample.y).toBeCloseTo(34, 9)
        }
    })
})
