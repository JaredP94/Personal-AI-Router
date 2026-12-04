// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { describe, expect, it, vi } from 'vitest'
import { setLoopRunning, steppedEasing } from '@/ui/utils/looping-animation'

/**
 * Looping job animations are held to 60 frames a second. That only reduces the
 * frames drawn if every animation steps at the same instants, so each one is
 * moved onto a shared grid whenever it starts playing.
 */

const FRAME_MS = 1000 / 60

function loop(startTime: number | null, ready: Promise<void> = Promise.resolve()) {
    const element = document.createElement('div')
    Object.defineProperty(element, 'animate', {
        value: () => ({ startTime, ready, play: vi.fn(), pause: vi.fn() })
    })
    return element.animate([], 1000)
}

describe('steppedEasing', () => {
    it('gives the loops in use a whole number of 60 fps frames', () => {
        expect(steppedEasing(1000)).toBe('steps(60)')
        expect(steppedEasing(1400)).toBe('steps(84)')
        expect(steppedEasing(10000)).toBe('steps(600)')
    })

    it('never asks for zero steps', () => {
        expect(steppedEasing(1)).toBe('steps(1)')
    })
})

describe('setLoopRunning', () => {
    it('pauses without touching the start time', async () => {
        const animation = loop(1234.5)
        setLoopRunning(animation, false)
        await animation.ready

        expect(animation.pause).toHaveBeenCalledTimes(1)
        expect(animation.play).not.toHaveBeenCalled()
        expect(animation.startTime).toBe(1234.5)
    })

    it('plays and moves the start time onto the shared frame grid', async () => {
        const animation = loop(1234.5)
        setLoopRunning(animation, true)
        await animation.ready

        expect(animation.play).toHaveBeenCalledTimes(1)
        expect(animation.startTime).toBeCloseTo(74 * FRAME_MS, 6)
    })

    it('puts animations that started at different moments on the same grid', async () => {
        const starts = [0.4, 7.9, 8.4, 1000.2, 98765.4321]
        for (const start of starts) {
            const animation = loop(start)
            setLoopRunning(animation, true)
            await animation.ready

            const frames = Number(animation.startTime) / FRAME_MS
            expect(Math.abs(frames - Math.round(frames))).toBeLessThan(1e-6)
            expect(Math.abs(Number(animation.startTime) - start)).toBeLessThanOrEqual(FRAME_MS / 2)
        }
    })

    it('leaves an animation with no start time alone', async () => {
        const animation = loop(null)
        setLoopRunning(animation, true)
        await animation.ready

        expect(animation.startTime).toBeNull()
    })

    it('ignores an animation cancelled before it started', async () => {
        const cancelled = Promise.reject(new DOMException('cancelled', 'AbortError'))
        const animation = loop(1234.5, cancelled)
        setLoopRunning(animation, true)
        await cancelled.catch(() => {})
        await Promise.resolve()

        expect(animation.startTime).toBe(1234.5)
    })
})
