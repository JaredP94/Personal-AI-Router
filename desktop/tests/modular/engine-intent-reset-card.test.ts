// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { EngineIntentStatus } from '@/shared/types/engine-api'
import EngineIntentResetCard from '@/ui/components/ServiceSettings/EngineIntentResetCard'
import { useErrorsStore } from '@/ui/stores/errors.store'

const getIntentStatus = vi.fn<() => Promise<EngineIntentStatus>>()
const resetIntent = vi.fn()
let root: Root
let container: HTMLDivElement

function resetButton(parent: ParentNode): HTMLButtonElement | undefined {
    return Array.from(parent.querySelectorAll('button')).find(
        button => button.textContent === 'Reset on/off choices'
    )
}

async function render(): Promise<void> {
    await act(async () => root.render(createElement(EngineIntentResetCard)))
}

beforeEach(() => {
    vi.resetAllMocks()
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    HTMLDialogElement.prototype.showModal = function showModal() {
        this.open = true
    }
    HTMLDialogElement.prototype.close = function close() {
        this.open = false
    }
    vi.stubGlobal('pairApi', { engines: { getIntentStatus, resetIntent } })
    container = document.createElement('div')
    document.body.appendChild(container)
    root = createRoot(container)
})

afterEach(() => {
    act(() => root.unmount())
    container.remove()
    useErrorsStore.setState({ errors: [] })
    vi.unstubAllGlobals()
})

describe('engine intent reset card', () => {
    it('hides healthy state and refreshes when service errors change', async () => {
        getIntentStatus.mockResolvedValueOnce({ state: 'ok', canReset: false })
        await render()
        expect(container.textContent).toBe('')
        getIntentStatus.mockResolvedValueOnce({
            state: 'unsafe',
            canReset: false,
            message: 'Fix the PAIR folder.'
        })
        await act(async () => useErrorsStore.getState().addLocalError('Folder issue'))
        expect(container.textContent).toContain('Fix the PAIR folder.')
        expect(resetButton(container)).toBeUndefined()
    })

    it('does not reopen the confirmation when Reset becomes available again', async () => {
        getIntentStatus
            .mockResolvedValueOnce({ state: 'damaged', canReset: true })
            .mockRejectedValueOnce(new Error('Disconnected'))
            .mockResolvedValueOnce({ state: 'damaged', canReset: true })
        await render()
        act(() => resetButton(container)?.click())
        expect(document.querySelector('dialog[open]')).not.toBeNull()
        await act(async () => useErrorsStore.getState().addLocalError('Disconnected'))
        expect(document.querySelector('dialog[open]')).toBeNull()
        await act(async () => useErrorsStore.getState().addLocalError('Reconnected'))
        expect(resetButton(container)).toBeDefined()
        expect(document.querySelector('dialog[open]')).toBeNull()
    })

    it('requires confirmation and refreshes after resetting damaged choices', async () => {
        getIntentStatus
            .mockResolvedValueOnce({
                state: 'damaged',
                canReset: true,
                message: 'Damaged choices.'
            })
            .mockResolvedValueOnce({ state: 'ok', canReset: false })
        resetIntent.mockResolvedValueOnce({ reset: true, message: 'All choices reset.' })
        await render()
        expect(container.textContent).toContain('Damaged choices.')
        act(() => resetButton(container)?.click())
        const dialog = document.querySelector('dialog[open]')
        expect(dialog?.textContent).toContain('all four engines')
        expect(resetIntent).not.toHaveBeenCalled()
        await act(async () => {
            if (dialog) resetButton(dialog)?.click()
        })
        expect(resetIntent).toHaveBeenCalledOnce()
        expect(getIntentStatus).toHaveBeenCalledTimes(2)
        expect(container.textContent).toContain('All choices reset.')
        expect(container.textContent).not.toContain('Damaged choices.')
        expect(resetButton(container)).toBeUndefined()
    })
})
