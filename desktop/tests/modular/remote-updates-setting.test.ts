// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, expect, it, vi } from 'vitest'
import ApplicationUpdatesCard from '@/ui/components/ServiceSettings/UpdatesSettings'

vi.mock('@/ui/api/bootstrap', () => ({ isElectron: true }))

const TITLE = 'Allow paired nodes to update PAIR'
const BODY =
    'Any paired node can restart PAIR on this Mac into the latest published release. Engines stop during the restart.'
const SAVE_FAILED = "PAIR couldn't save this setting."

type Stored = { allowed: boolean | null } | null

async function render(
    stored: Stored | (() => Promise<Stored>),
    save: (next: boolean) => Promise<boolean | null> = async next => next,
    platform = 'MacOS'
) {
    const setRemoteAllowed = vi.fn(save)
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    vi.stubGlobal('windowApi', {
        platform,
        update: {
            getStatus: async () => null,
            onStatusChanged: () => () => {},
            getRemoteAllowed: typeof stored === 'function' ? stored : async () => stored,
            setRemoteAllowed
        }
    })
    const container = document.createElement('div')
    document.body.append(container)
    const root = createRoot(container)
    await act(async () => root.render(createElement(ApplicationUpdatesCard)))
    const toggle = () => container.querySelector<HTMLInputElement>('[role="switch"]')
    return {
        container,
        setRemoteAllowed,
        checked: () => toggle()?.checked,
        disabled: () => toggle()?.disabled,
        offered: () => toggle() !== null,
        click: () => act(async () => toggle()?.click()),
        close: () => {
            act(() => root.unmount())
            container.remove()
        }
    }
}

afterEach(() => vi.unstubAllGlobals())

it('shows the switch with its text, off by default', async () => {
    const card = await render({ allowed: false })
    expect(card.checked()).toBe(false)
    expect(card.container.textContent).toContain(TITLE)
    expect(card.container.textContent?.replace(/\s+/g, ' ')).toContain(BODY)
    card.close()
})

it.each([
    { where: 'a Mac that cannot take requests', stored: null, platform: 'MacOS' },
    { where: 'another platform', stored: { allowed: false }, platform: 'Windows' }
])('shows no switch on $where', async ({ stored, platform }) => {
    const card = await render(stored, undefined, platform)
    expect(card.offered()).toBe(false)
    expect(card.container.textContent).not.toContain(TITLE)
    card.close()
})

it('is off and disabled while the saved value is unread', async () => {
    const card = await render({ allowed: null })
    expect(card.checked()).toBe(false)
    expect(card.disabled()).toBe(true)
    card.close()
})

it('saves the new position', async () => {
    const card = await render({ allowed: false })
    await card.click()
    expect(card.setRemoteAllowed).toHaveBeenCalledExactlyOnceWith(true)
    expect(card.checked()).toBe(true)
    expect(card.container.textContent).not.toContain(SAVE_FAILED)
    card.close()
})

it.each([
    { how: 'the old value is still saved', save: async () => false, disabled: false },
    { how: 'what is saved cannot be read', save: async () => null, disabled: true },
    {
        how: 'the call rejects',
        disabled: true,
        save: async (): Promise<boolean> => {
            throw new Error('no broker')
        }
    }
])('returns to its old position when saving fails and $how', async ({ save, disabled }) => {
    const card = await render({ allowed: false }, save)
    await card.click()
    expect(card.checked()).toBe(false)
    expect(card.disabled()).toBe(disabled)
    expect(card.container.textContent).toContain(SAVE_FAILED)
    card.close()
})

const UNREADABLE = "PAIR can't read this setting right now."

it.each([
    { how: 'what is saved cannot be read', save: async () => null },
    {
        how: 'the call rejects',
        save: async (): Promise<boolean> => {
            throw new Error('no broker')
        }
    }
])('keeps showing on when turning it off fails and $how', async ({ save }) => {
    const card = await render({ allowed: true }, save)
    await card.click()
    expect(card.checked()).toBe(true)
    expect(card.disabled()).toBe(true)
    expect(card.container.textContent).toContain(SAVE_FAILED)
    expect(card.container.textContent).toContain(UNREADABLE)
    card.close()
})

it('says it cannot read the setting, and reads it again until it can', async () => {
    vi.useFakeTimers()
    const read = vi.fn(async (): Promise<Stored> => ({ allowed: null }))
    const card = await render(read)
    expect(card.disabled()).toBe(true)
    expect(card.container.textContent).toContain(UNREADABLE)
    read.mockResolvedValue({ allowed: true })
    await act(() => vi.advanceTimersByTimeAsync(5_000))
    expect(card.checked()).toBe(true)
    expect(card.disabled()).toBe(false)
    expect(card.container.textContent).not.toContain(UNREADABLE)
    const reads = read.mock.calls.length
    await act(() => vi.advanceTimersByTimeAsync(20_000))
    expect(read).toHaveBeenCalledTimes(reads)
    card.close()
    vi.useRealTimers()
})

it('stops reading once closed', async () => {
    vi.useFakeTimers()
    const read = vi.fn(async (): Promise<Stored> => ({ allowed: null }))
    const card = await render(read)
    await act(() => vi.advanceTimersByTimeAsync(5_000))
    expect(read).toHaveBeenCalledTimes(2)
    card.close()
    await vi.advanceTimersByTimeAsync(20_000)
    expect(read).toHaveBeenCalledTimes(2)
    vi.useRealTimers()
})

it.each([
    { answer: { allowed: true }, offered: true },
    { answer: null, offered: false }
])(
    'reads again after a failed first read, until a call answers $answer',
    async ({ answer, offered }) => {
        vi.useFakeTimers()
        const read = vi.fn(async (): Promise<Stored> => {
            throw new Error('no broker')
        })
        const card = await render(read)
        expect(card.offered()).toBe(false)
        await act(() => vi.advanceTimersByTimeAsync(5_000))
        expect(read).toHaveBeenCalledTimes(2)
        read.mockResolvedValue(answer)
        await act(() => vi.advanceTimersByTimeAsync(5_000))
        expect(card.offered()).toBe(offered)
        await act(() => vi.advanceTimersByTimeAsync(20_000))
        expect(read).toHaveBeenCalledTimes(3)
        card.close()
        vi.useRealTimers()
    }
)
