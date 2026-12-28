// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { EngineCapabilityFlags } from '@/shared/types/engines'
import type { BackendInfo } from '@/ui/types/engine-info'
import NodeEnginesInline from '@/ui/components/NodeList/NodeEnginesInline'
import { BackendRow } from '@/ui/components/BackendRow/BackendRow'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { useEngineSettingsStore } from '@/ui/stores/engine-settings.store'
import type { EngineSettingsSnapshot } from '@/shared/types/engine-settings'

const settings: EngineSettingsSnapshot = {
    nodeId: 'local',
    engine: 'ollama',
    revision: 1,
    appliedRevision: 1,
    sequence: 1,
    epoch: 'one',
    settings: { serverPort: 11434, proxyPort: 54301, launchText: '' },
    effectiveServerPort: 11434,
    effectiveProxyPort: 54301,
    running: false,
    adopted: false,
    editable: true,
    reason: '',
    format: 'pair-arguments-v1',
    phase: 'idle',
    error: '',
    requestId: ''
}

const supported: EngineCapabilityFlags = {
    listModels: true,
    pullModel: true,
    deleteModel: true,
    deleteRestartsEngine: false,
    setPort: true,
    install: true,
    uninstall: true
}
const backend: BackendInfo = {
    type: 'ollama',
    displayName: 'Ollama',
    source: 'installed',
    processStatus: 'stopped',
    port: 11434,
    proxyPort: 54301,
    models: []
}
let container: HTMLDivElement
let root: Root
const install = vi.fn()
const repair = vi.fn()

function button(label: string, within: ParentNode = container): HTMLButtonElement | undefined {
    return Array.from(within.querySelectorAll('button')).find(b => b.textContent === label)
}

function render(
    flags: EngineCapabilityFlags | null,
    installed = true,
    overrides: Partial<BackendInfo> = {},
    nodeId = 'local'
): void {
    act(() => {
        useEngineStatusStore.setState({
            statusByNode: flags
                ? new Map([
                      [
                          nodeId,
                          new Map([
                              [
                                  'ollama',
                                  {
                                      engineType: 'ollama',
                                      nodeId,
                                      blocked: overrides.blocked,
                                      recoveryAction: overrides.recoveryAction,
                                      processStatus: installed ? 'stopped' : 'not-installed',
                                      capabilities: flags,
                                      enginePort: 11434,
                                      proxyPort: 54301
                                  }
                              ]
                          ])
                      ]
                  ])
                : new Map()
        })
        root.render(
            createElement(BackendRow, {
                backend: {
                    ...backend,
                    processStatus: installed ? 'stopped' : 'not-installed',
                    ...overrides
                },
                nodeId,
                statusKnown: true
            })
        )
    })
}

function buttons(): HTMLButtonElement[] {
    return Array.from(container.querySelectorAll('button'))
}

function portValues(): string[] {
    return Array.from(
        container.querySelectorAll<HTMLInputElement>('input:not([type="checkbox"])')
    ).map(input => input.value)
}

function expand(): void {
    const title = Array.from(container.querySelectorAll<HTMLElement>('*')).find(
        element => element.childElementCount === 0 && element.textContent === 'Ollama'
    )
    expect(title).toBeDefined()
    act(() => title?.click())
}

describe('BackendRow reported capability gates', () => {
    it('discloses llama.cpp trust before installation', () => {
        act(() =>
            root.render(
                createElement(BackendRow, {
                    backend: {
                        ...backend,
                        type: 'llamacpp',
                        displayName: 'llama.cpp',
                        processStatus: 'not-installed'
                    },
                    nodeId: 'local',
                    statusKnown: true
                })
            )
        )
        expect(container.textContent).toContain('Not notarized, like PAIR itself.')
        expect(container.querySelector('img[alt="llama.cpp"]')).not.toBeNull()
    })

    beforeEach(() => {
        vi.clearAllMocks()
        vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
        HTMLDialogElement.prototype.showModal = function showModal() {
            this.open = true
        }
        HTMLDialogElement.prototype.close = function close() {
            this.open = false
        }
        vi.stubGlobal('pairApi', {
            engines: {
                install,
                repair,
                getInitialState: async () => ({ statuses: [], models: [], activeProgress: [] }),
                onStateChanged: () => () => {},
                getSettings: () => new Promise<EngineSettingsSnapshot>(() => {}),
                onSettingsChanged: () => () => {},
                onSettingsDisconnected: () => () => {}
            },
            nodes: { onRemove: () => () => {} }
        })
        useEngineSettingsStore.setState({ entries: {} })
        useEngineSettingsStore.getState().receive(settings)
        vi.stubGlobal('windowApi', { platform: 'macOS' })
        useConnectionStore.setState({ selfId: 'local', connected: true })
        container = document.createElement('div')
        document.body.appendChild(container)
        root = createRoot(container)
    })
    afterEach(() => {
        act(() => root.unmount())
        container.remove()
        useEngineStatusStore.setState({ statusByNode: new Map() })
        useConnectionStore.setState({ selfId: null, connected: false })
        useEngineSettingsStore.setState({ entries: {} })
        vi.unstubAllGlobals()
    })

    it('shows the block, gates Install, and keeps Stop enabled', () => {
        const block: Partial<BackendInfo> = { blocked: true, blockReason: 'Restart the computer.' }
        render(supported, false, { ...block, recoveryAction: 'restart_computer' })
        expect(container.textContent).toContain('Restart the computer.')
        expect(button('Install')).toBeUndefined()
        render(supported, false, { ...block, recoveryAction: 'reinstall' })
        expect(button('Install')?.disabled).toBe(false)
        render(supported, true, { ...block, processStatus: 'running' })
        const stop = container.querySelector<HTMLButtonElement>('[aria-label="Stop Ollama"]')
        expect(stop?.disabled).toBe(false)
    })

    it('sends Repair only after confirmation and shows the reply', async () => {
        repair.mockResolvedValueOnce({ message: 'Engine repaired.' })
        render(supported, false, { blocked: true, recoveryAction: 'repair' })
        act(() => button('Repair')?.click())
        expect(repair).not.toHaveBeenCalled()
        const dialog = document.querySelector('dialog[open]')
        expect(dialog?.textContent).toContain('will not auto-start')
        await act(async () => {
            if (dialog) button('Repair', dialog)?.click()
        })
        expect(repair).toHaveBeenCalledWith('ollama')
        expect(container.textContent).toContain('Engine repaired.')
    })

    it('shows the name but not Install in the overview for a blocked engine', () => {
        const inline = () =>
            act(() => root.render(createElement(NodeEnginesInline, { nodeId: 'local' })))
        render(supported, false, { blocked: true, recoveryAction: 'repair' })
        inline()
        expect(container.textContent).toContain('Ollama')
        expect(container.querySelector('[aria-label="Install Ollama"]')).toBeNull()
        render(supported, false, { blocked: true, recoveryAction: 'reinstall' })
        inline()
        expect(container.querySelector('[aria-label="Install Ollama"]')).not.toBeNull()
    })

    it('does not offer Repair on a remote node even with repair recovery facts', () => {
        render(
            supported,
            false,
            {
                blocked: true,
                blockReason: 'Use Repair on the owning node.',
                recoveryAction: 'repair'
            },
            'peer'
        )
        expect(container.textContent).toContain('Use Repair on the owning node.')
        expect(button('Repair')).toBeUndefined()
    })

    it('does not reopen Repair after the action becomes unavailable', () => {
        render(supported, false, { blocked: true, recoveryAction: 'repair' })
        act(() => button('Repair')?.click())
        expect(document.querySelector('dialog[open]')).not.toBeNull()
        render(supported, false, { blocked: true, recoveryAction: 'restart_computer' })
        expect(document.querySelector('dialog[open]')).toBeNull()
        render(supported, false, { blocked: true, recoveryAction: 'repair' })
        expect(button('Repair')).toBeDefined()
        expect(document.querySelector('dialog[open]')).toBeNull()
    })

    it.each(['process status', 'recovery action', 'install click'])(
        'clears a settled Repair receipt after a change to %s',
        async change => {
            repair.mockResolvedValueOnce({ message: 'Engine stays off.' })
            render(supported, false, { blocked: true, recoveryAction: 'repair' })
            act(() => button('Repair')?.click())
            const dialog = document.querySelector('dialog[open]')
            await act(async () => {
                if (dialog) button('Repair', dialog)?.click()
                if (change === 'install click') {
                    // A status delivered with the reply makes reinstall available
                    // without invalidating the new receipt itself.
                    render(supported, false, { blocked: true, recoveryAction: 'reinstall' })
                }
            })
            expect(container.textContent).toContain('Engine stays off.')
            if (change === 'process status') {
                render(supported, true, { processStatus: 'running', recoveryAction: 'repair' })
            } else if (change === 'recovery action') {
                render(supported, false, { blocked: true, recoveryAction: 'restart_computer' })
            } else {
                act(() => button('Install')?.click())
                expect(install).toHaveBeenCalledExactlyOnceWith('ollama', 'local')
            }
            expect(container.textContent).not.toContain('Engine stays off.')
        }
    )

    it('offers install only when the owning node reports install', () => {
        render({ ...supported, install: false }, false)
        expect(buttons().find(button => button.textContent === 'Install')).toBeUndefined()
        render(supported, false)
        const button = buttons().find(button => button.textContent === 'Install')
        expect(button).toBeDefined()
        act(() => button?.click())
        expect(install).toHaveBeenCalledExactlyOnceWith('ollama', 'local')
    })

    it('offers manual uninstall only when reported and does not offer reinstall', () => {
        render({ ...supported, uninstall: false })
        expand()
        expect(buttons().find(button => button.textContent === 'Uninstall')).toBeUndefined()
        render(supported)
        expect(buttons().find(button => button.textContent === 'Uninstall')).toBeDefined()
        expect(buttons().find(button => button.textContent === 'Update')).toBeUndefined()
    })

    it('uses the revisioned settings authority rather than the old port capability', () => {
        render({ ...supported, setPort: false })
        expand()
        expect(portValues()).toEqual(['11434', '54301'])
        render(supported)
        expect(portValues()).toContain('11434')
    })

    it('renders missing reports without an unstable capability selector', () => {
        render(null)
        expand()
        expect(buttons().find(button => button.textContent === 'Uninstall')).toBeUndefined()
        expect(portValues()).toEqual(['11434', '54301'])
    })
})
