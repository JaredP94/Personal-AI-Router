// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Workload } from '@/shared/types/workloads'
import { workloadKey } from '@/shared/utils/workloads'
import { useWorkloadsStore } from '@/ui/stores/workloads.store'
import NodeActive from '@/ui/components/NodeActive/NodeActive'
import WorkloadNodeConnections from '@/ui/components/Workloads/WorkloadNodeConnections'

/**
 * The "a job is running" animations (the rings round a node's chart and the
 * bead on its connector) loop for as long as the job runs. Chromium keeps
 * drawing a background window that is still visible, so both must stop while
 * the window is unfocused, and the bead must be one long-lived animation whose
 * keyframes are swapped when the connector moves rather than a restart.
 */

class FakeKeyframeEffect {
    setKeyframes = vi.fn<(keyframes: Keyframe[]) => void>()
}

class FakeAnimation {
    effect = new FakeKeyframeEffect()
    pause = vi.fn()
    play = vi.fn()
    cancel = vi.fn()
}

const JOB: Workload = {
    id: '1',
    model: 'fixture',
    engine: 'omlx',
    state: 'running',
    originatedFrom: 'origin',
    scheduledOn: 'node-1',
    createdAt: 1,
    startedAt: 1,
    completedAt: null,
    error: null,
    requesterId: null
}

const CONNECTOR = new DOMRect(500, 0, 60, 800)
const LEFT_CARD = new DOMRect(100, 190, 400, 60)
const RIGHT_CARD = new DOMRect(560, 300, 400, 200)

let container: HTMLDivElement
let root: ReturnType<typeof createRoot>
let focused: boolean
let frames: FrameRequestCallback[]
let animations: FakeAnimation[]
let rects: { job: DOMRect; node: DOMRect }
let resizeUpdateBar: (() => void) | undefined

async function setFocused(next: boolean) {
    focused = next
    await act(async () => {
        window.dispatchEvent(new Event(next ? 'focus' : 'blur'))
    })
}

/** Run the connector's measuring loop until it goes back to sleep. */
async function settle() {
    for (let i = 0; i < 5 && frames.length > 0; i++) {
        const pending = frames
        frames = []
        await act(async () => {
            for (const frame of pending) frame(performance.now())
        })
    }
}

async function renderConnector() {
    await act(async () =>
        root.render(
            createElement(
                'div',
                null,
                createElement('div', { 'data-workload-key': workloadKey(JOB) }),
                createElement(WorkloadNodeConnections),
                createElement('div', { 'data-node-update-bar': '' }),
                createElement('div', { 'data-node-id': 'node-1' })
            )
        )
    )
    await settle()
}

function lastKeyframes(animation: FakeAnimation): Keyframe[] {
    const calls = animation.effect.setKeyframes.mock.calls
    return calls[calls.length - 1][0]
}

beforeEach(() => {
    focused = true
    frames = []
    animations = []
    resizeUpdateBar = undefined
    rects = { job: LEFT_CARD, node: RIGHT_CARD }
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    vi.stubGlobal('KeyframeEffect', FakeKeyframeEffect)
    vi.stubGlobal(
        'ResizeObserver',
        class implements ResizeObserver {
            constructor(private readonly callback: ResizeObserverCallback) {}
            observe(element: Element) {
                if (element.hasAttribute('data-node-update-bar')) {
                    resizeUpdateBar = () => this.callback([], this)
                }
            }
            unobserve = vi.fn()
            disconnect = vi.fn()
        }
    )
    vi.stubGlobal('requestAnimationFrame', (frame: FrameRequestCallback) => frames.push(frame))
    vi.stubGlobal('cancelAnimationFrame', () => {})
    vi.spyOn(document, 'hasFocus').mockImplementation(() => focused)
    vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (
        this: Element
    ) {
        if (this.hasAttribute('data-workload-key')) return rects.job
        if (this.hasAttribute('data-node-id')) return rects.node
        return CONNECTOR
    })
    Object.defineProperty(Element.prototype, 'animate', {
        configurable: true,
        value: vi.fn(() => {
            const animation = new FakeAnimation()
            animations.push(animation)
            return animation
        })
    })
    container = document.createElement('div')
    document.body.append(container)
    root = createRoot(container)
    useWorkloadsStore.setState({ workloads: new Map([[workloadKey(JOB), JOB]]) })
})

afterEach(async () => {
    await act(async () => root.unmount())
    container.remove()
    Reflect.deleteProperty(Element.prototype, 'animate')
    useWorkloadsStore.setState({ workloads: new Map() })
})

describe('NodeActive rings', () => {
    it('pause while the window is unfocused and resume when it is focused again', async () => {
        await act(async () =>
            root.render(createElement(NodeActive, { show: true, color: '#76B900' }))
        )
        const rings = container.querySelector('.ring-outer-container')
        expect(rings?.getAttribute('data-paused')).toBe('false')

        await setFocused(false)
        expect(rings?.getAttribute('data-paused')).toBe('true')

        await setFocused(true)
        expect(rings?.getAttribute('data-paused')).toBe('false')
    })
})

describe('connector bead', () => {
    it('travels the connector from the job card to the node at constant speed', async () => {
        await renderConnector()

        expect(animations).toHaveLength(1)
        expect(Element.prototype.animate).toHaveBeenCalledWith([], {
            duration: 1000,
            iterations: Infinity
        })
        const keyframes = lastKeyframes(animations[0])
        expect(keyframes).toHaveLength(33)
        expect(keyframes[0]).toEqual({ transform: 'translate(0.00px, 200.00px)' })
        expect(keyframes[16]).toEqual({ transform: 'translate(30.00px, 300.00px)' })
        expect(keyframes[32]).toEqual({ transform: 'translate(60.00px, 400.00px)' })
    })

    it('still runs job to node when the node is on the left', async () => {
        rects = { job: new DOMRect(560, 190, 400, 60), node: new DOMRect(40, 300, 460, 200) }
        await renderConnector()

        const keyframes = lastKeyframes(animations[0])
        expect(keyframes[0]).toEqual({ transform: 'translate(60.00px, 200.00px)' })
        expect(keyframes[32]).toEqual({ transform: 'translate(0.00px, 400.00px)' })
    })

    it('keeps one animation and swaps its keyframes when the connector moves', async () => {
        await renderConnector()
        const before = animations[0].effect.setKeyframes.mock.calls.length

        rects = { job: new DOMRect(100, 390, 400, 60), node: RIGHT_CARD }
        await act(async () => {
            window.dispatchEvent(new Event('resize'))
        })
        await settle()

        expect(animations).toHaveLength(1)
        expect(animations[0].cancel).not.toHaveBeenCalled()
        expect(animations[0].effect.setKeyframes.mock.calls.length).toBe(before + 1)
        expect(lastKeyframes(animations[0])[0]).toEqual({
            transform: 'translate(0.00px, 400.00px)'
        })
    })

    it('remeasures a settled connector when the update bar appears, grows or disappears', async () => {
        let now = 0
        const clock = vi.spyOn(performance, 'now').mockImplementation(() => (now += 500))
        try {
            await renderConnector()
            for (const offset of [30, 100, 0]) {
                expect(frames).toHaveLength(0)
                rects.node = new DOMRect(560, 300 + offset, 400, 200)
                resizeUpdateBar?.()
                await settle()
                expect(lastKeyframes(animations[0])[32]).toEqual({
                    transform: `translate(60.00px, ${(400 + offset).toFixed(2)}px)`
                })
            }
        } finally {
            clock.mockRestore()
        }
    })

    it('pauses while the window is unfocused and resumes when it is focused again', async () => {
        await renderConnector()
        const [animation] = animations
        animation.play.mockClear()

        await setFocused(false)
        expect(animation.pause).toHaveBeenCalledTimes(1)
        expect(animation.play).not.toHaveBeenCalled()

        await setFocused(true)
        expect(animation.play).toHaveBeenCalledTimes(1)
    })

    it('starts paused when the job begins in an unfocused window', async () => {
        focused = false
        await renderConnector()

        expect(animations[0].pause).toHaveBeenCalledTimes(1)
        expect(animations[0].play).not.toHaveBeenCalled()
    })

    it('cancels the animation when the job is no longer running', async () => {
        await renderConnector()
        const [animation] = animations

        await act(async () => useWorkloadsStore.setState({ workloads: new Map() }))
        await settle()

        expect(animation.cancel).toHaveBeenCalledTimes(1)
    })
})
