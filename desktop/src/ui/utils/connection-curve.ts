// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

export interface CurvePoint {
    x: number
    y: number
}

// Straight chords used to measure the curve. The connector is a gentle S-bend,
// so this many chords put the measured length within a small fraction of a
// pixel of the true arc length.
const MEASURE_STEPS = 96

/**
 * The four control points of a job-to-node connector: a cubic Bézier that
 * leaves `start` and arrives at `end` horizontally.
 */
function controlPoints(start: CurvePoint, end: CurvePoint): CurvePoint[] {
    const offset = Math.abs(end.x - start.x) * 0.5
    return [start, { x: start.x + offset, y: start.y }, { x: end.x - offset, y: end.y }, end]
}

/** SVG path data for the connector between `start` and `end`. */
export function connectionPath(start: CurvePoint, end: CurvePoint): string {
    const [p0, p1, p2, p3] = controlPoints(start, end)
    return `M ${p0.x},${p0.y} C ${p1.x},${p1.y} ${p2.x},${p2.y} ${p3.x},${p3.y}`
}

/**
 * `segments + 1` points along the connector, evenly spaced by distance
 * travelled rather than by the curve parameter. Stepping through them at a
 * steady rate moves at constant speed along the line, which is how the bead
 * travels.
 */
export function sampleConnectionCurve(
    start: CurvePoint,
    end: CurvePoint,
    segments: number
): CurvePoint[] {
    const [p0, p1, p2, p3] = controlPoints(start, end)
    const dense: CurvePoint[] = []
    const travelled: number[] = []
    for (let i = 0; i <= MEASURE_STEPS; i++) {
        const t = i / MEASURE_STEPS
        const u = 1 - t
        const a = u * u * u
        const b = 3 * u * u * t
        const c = 3 * u * t * t
        const d = t * t * t
        const point = {
            x: a * p0.x + b * p1.x + c * p2.x + d * p3.x,
            y: a * p0.y + b * p1.y + c * p2.y + d * p3.y
        }
        const previous = dense[i - 1]
        travelled.push(
            i === 0 ? 0 : travelled[i - 1] + Math.hypot(point.x - previous.x, point.y - previous.y)
        )
        dense.push(point)
    }

    const total = travelled[MEASURE_STEPS]
    const points: CurvePoint[] = [start]
    let cursor = 1
    for (let k = 1; k <= segments; k++) {
        const target = (total * k) / segments
        while (cursor < MEASURE_STEPS && travelled[cursor] < target) cursor++
        const span = travelled[cursor] - travelled[cursor - 1]
        const along = span > 0 ? (target - travelled[cursor - 1]) / span : 0
        const from = dense[cursor - 1]
        const to = dense[cursor]
        points.push({
            x: from.x + (to.x - from.x) * along,
            y: from.y + (to.y - from.y) * along
        })
    }
    return points
}
