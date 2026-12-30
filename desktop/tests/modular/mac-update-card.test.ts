// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, expect, it, vi } from 'vitest'
import ApplicationUpdatesCard from '@/ui/components/ServiceSettings/UpdatesSettings'
import type { UpdateStatus } from '@/shared/types/update'

vi.mock('@/ui/api/bootstrap', () => ({ isElectron: true }))

const initial: UpdateStatus = {
    phase: 'downloaded',
    currentVersion: '1.4.0',
    latestVersion: '1.4.1',
    downloadPercent: 100,
    error: null
}
const refusal = "The installer couldn't start. PAIR wasn't changed."

async function render() {
    const getStatus = vi.fn(async () => initial)
    const check = vi.fn()
    const install = vi.fn(async () => {})
    let listener = (_status: UpdateStatus): void => {}
    const onStatusChanged = (callback: (status: UpdateStatus) => void) => {
        listener = callback
        return () => {}
    }
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    vi.stubGlobal('windowApi', {
        platform: 'MacOS',
        update: {
            getStatus,
            onStatusChanged,
            check,
            install,
            getRemoteAllowed: vi.fn(async () => null)
        }
    })
    const container = document.createElement('div')
    document.body.append(container)
    const root = createRoot(container)
    await act(async () => root.render(createElement(ApplicationUpdatesCard)))
    return {
        container,
        install,
        check,
        button: (label: string) =>
            Array.from(container.querySelectorAll('button')).find(
                button => button.textContent === label
            ),
        emit: (patch: Partial<UpdateStatus>) => act(() => listener({ ...initial, ...patch })),
        close: () => {
            act(() => root.unmount())
            container.remove()
        }
    }
}

afterEach(() => vi.unstubAllGlobals())

it('shows a refused install and re-enables Restart & install without checking again', async () => {
    const card = await render()
    try {
        act(() => card.button('Restart & install')?.click())
        expect(card.button('Restarting…')?.disabled).toBe(true)
        card.emit({ error: refusal })
        expect(card.container.textContent).toContain(refusal)
        expect(card.button('Restart & install')?.disabled).toBe(false)
        act(() => card.button('Restart & install')?.click())
        expect(card.install).toHaveBeenCalledTimes(2)
        expect(card.check).not.toHaveBeenCalled()
    } finally {
        card.close()
    }
})

it('shows the preparation label without offering concurrent actions', async () => {
    const card = await render()
    try {
        card.emit({ phase: 'installing' })
        expect(card.container.textContent).toContain('Preparing 1.4.1…')
        expect(card.button('Check for updates')).toBeUndefined()
        expect(card.button('Download update')).toBeUndefined()
        expect(card.button('Restart & install')).toBeUndefined()
    } finally {
        card.close()
    }
})
