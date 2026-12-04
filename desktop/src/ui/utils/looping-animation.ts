// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Frame rate for decorative animations that loop for as long as a job runs.
 *
 * A compositor animation otherwise produces a new frame on every display
 * refresh, so on a 120 Hz display the window server composites the whole
 * window twice as often as the motion needs.
 */
const LOOP_FPS = 60
const FRAME_MS = 1000 / LOOP_FPS

/**
 * Easing that advances one iteration of `durationMs` in whole frames at
 * `LOOP_FPS`. Applied to the effect as a whole, so the easing between
 * individual keyframes still shapes the motion. The duration must be a whole
 * number of frames, or the last step of each iteration is a different length.
 */
export function steppedEasing(durationMs: number): string {
    return `steps(${Math.max(1, Math.round(durationMs / FRAME_MS))})`
}

/**
 * Plays or pauses a looping animation.
 *
 * Each animation steps at its own start time plus a whole number of frames.
 * Animations that started at different moments would therefore step at
 * different moments and, between them, still change something on every
 * refresh. Moving every start time onto one shared grid makes them all step
 * together. A resumed animation gets a new start time, so this runs on every
 * play, not only the first.
 */
export function setLoopRunning(animation: Animation, running: boolean): void {
    if (!running) {
        animation.pause()
        return
    }
    animation.play()
    animation.ready.then(
        () => {
            if (typeof animation.startTime !== 'number') return
            animation.startTime = Math.round(animation.startTime / FRAME_MS) * FRAME_MS
        },
        // Rejected when the animation is cancelled before it starts, which is
        // what unmounting during the first frame does. Nothing is left to align.
        () => {}
    )
}
