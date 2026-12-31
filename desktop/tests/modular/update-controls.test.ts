// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { NodeAppInfo } from '@/shared/types/app-info'
import type { NodeItem } from '@/shared/types/nodes'
import type { UpdateRun, UpdateRunState, UpdateRunView } from '@/shared/types/update-run'
import NodeList from '@/ui/components/NodeList/NodeList'
import { useClusterInvitationsStore } from '@/ui/stores/cluster-invitations.store'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { useNodesStore } from '@/ui/stores/nodes.store'
import { useUpdateRunStore } from '@/ui/stores/update-run.store'

function node(id: string, name: string, app?: NodeAppInfo): NodeItem {
    return {
        id,
        hostUuid: id,
        identityVerification: id === 'self' ? 'local' : 'verified',
        name,
        status: 'active',
        ipAddress: '192.0.2.1',
        port: 14318,
        allIpAddresses: [],
        os: 'MacOS',
        topology: { gpus: [], cpu: { model: '', cores: 0, threads: 0 }, ram: 0, storage: [] },
        app
    }
}

const old: NodeAppInfo = { version: '1.4.0', remoteUpdates: true }
const self = node('self', 'This Mac', { version: '1.4.0', latestVersion: '1.5.0' })
const studio = node('studio', 'Studio Mac', old)
const mini = node('mini', 'Mac mini', old)
const STOPS = 'PAIR and its engines stop'

function run(states: [NodeItem, UpdateRunState, string?][], finished = false): UpdateRun {
    return {
        id: '0123456789abcdef0123456789abcdef',
        version: '1.5.0',
        finished,
        nodes: states.map(([n, state, reason]) => ({
            nodeId: n.id,
            name: n.name,
            state,
            reason: reason ?? ''
        }))
    }
}

let container: HTMLDivElement
let root: ReturnType<typeof createRoot>
let push: (view: UpdateRunView) => void
let answer: (view: UpdateRunView) => void
const start = vi.fn(async (_nodes: string[], _version: string) => true)

function setNodes(...nodes: NodeItem[]) {
    useNodesStore.setState({ nodes: new Map(nodes.map(n => [n.id, n])) })
    useClusterInvitationsStore.setState({
        members: nodes
            .filter(n => n.id !== 'self')
            .map(n => ({
                id: n.name,
                nodeUuid: n.id,
                name: n.name,
                ipAddress: n.ipAddress,
                port: n.port,
                clusterId: 'cluster',
                state: 'member',
                joinedAt: null,
                lastSeen: null
            }))
    })
}

/** Open the window: subscribe, ask once, and leave the answer to the test. */
async function open(view?: UpdateRunView) {
    await act(async () => {
        void useUpdateRunStore.getState().initialize()
    })
    if (view) await act(async () => answer(view))
}

async function mount(view: UpdateRunView = { supported: true, run: null }) {
    await open(view)
    await act(async () => root.render(createElement(NodeList)))
}

const send = (value: UpdateRun | null) => act(async () => push({ supported: true, run: value }))

function buttons(label: string) {
    return Array.from(document.querySelectorAll('button')).filter(
        b => (b.getAttribute('aria-label') ?? b.textContent) === label
    )
}

function button(label: string) {
    const [found] = buttons(label)
    if (!found) throw new Error(`No button ${label}`)
    return found
}

const click = (label: string) => act(async () => button(label).click())
const dialog = () => document.querySelector('[role="dialog"], dialog[open]')
const status = () => container.querySelector('[aria-live="polite"]')?.textContent ?? ''

beforeEach(() => {
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    vi.stubGlobal('windowApi', { platform: 'MacOS' })
    vi.stubGlobal(
        'ResizeObserver',
        class {
            observe = vi.fn()
            unobserve = vi.fn()
            disconnect = vi.fn()
        }
    )
    vi.stubGlobal('requestAnimationFrame', () => 1)
    vi.stubGlobal('cancelAnimationFrame', () => {})
    start.mockReset().mockResolvedValue(true)
    HTMLDialogElement.prototype.showModal = function showModal() {
        this.open = true
    }
    HTMLDialogElement.prototype.close = function close() {
        this.open = false
    }
    window.pairApi = Object.assign(Object.create(null), {
        updates: {
            getRun: () => new Promise<UpdateRunView>(resolve => (answer = resolve)),
            start,
            onRun: (callback: (view: UpdateRunView) => void) => {
                push = callback
                return () => {}
            }
        }
    })
    useConnectionStore.setState({ selfId: 'self' })
    setNodes(self, studio, mini)
    container = document.createElement('div')
    document.body.append(container)
    root = createRoot(container)
})

afterEach(async () => {
    await act(async () => root.unmount())
    container.remove()
    document.body.innerHTML = ''
    useUpdateRunStore.getState().reset()
    setNodes()
    useConnectionStore.setState({ selfId: null })
    vi.unstubAllGlobals()
})

describe('row button', () => {
    it('is on each older peer that allows updates, never on this Mac', async () => {
        await mount()
        expect(buttons('Update Studio Mac')).toHaveLength(1)
        expect(buttons('Update Mac mini')).toHaveLength(1)
        expect(buttons('Update This Mac')).toHaveLength(0)
    })

    it.each([
        ['does not allow it', node('studio', 'Studio Mac', { version: '1.4.0' })],
        ['is on the target', node('studio', 'Studio Mac', { ...old, version: '1.5.0' })],
        ['is updating', node('studio', 'Studio Mac', { ...old, updateStep: 'waiting' })],
        ['has no version', node('studio', 'Studio Mac')]
    ])('is missing when the peer %s', async (_why, row) => {
        setNodes(self, row)
        await mount()
        expect(buttons('Update Studio Mac')).toHaveLength(0)
    })

    it('is missing where the main process says updates are unsupported', async () => {
        await mount({ supported: false, run: run([[studio, 'updating']]) })
        expect(buttons('Update Studio Mac')).toHaveLength(0)
        expect(buttons('Update all')).toHaveLength(0)
        expect(container.querySelector('[aria-live]')).toBeNull()
    })

    it('is missing when this Mac does not report its own version', async () => {
        setNodes(node('self', 'This Mac'), studio)
        await mount()
        expect(buttons('Update Studio Mac')).toHaveLength(0)
        expect(buttons('Update all')).toHaveLength(0)
    })

    it('never takes the target from a peer', async () => {
        const loud = node('studio', 'Studio Mac', { ...old, latestVersion: '999.0.0' })
        setNodes(self, loud)
        await mount()
        await click('Update Studio Mac')
        expect(dialog()?.textContent).toContain('1.5.0')
        expect(dialog()?.textContent).not.toContain('999')
    })

    it('is disabled during an unfinished run and enabled after it', async () => {
        await mount()
        await send(run([[mini, 'updating']]))
        expect(button('Update Studio Mac').disabled).toBe(true)
        await send(run([[mini, 'updated']], true))
        expect(button('Update Studio Mac').disabled).toBe(false)
    })

    it('asks first, then sends one request for that computer', async () => {
        await mount()
        await click('Update Studio Mac')
        expect(dialog()?.textContent).toContain(STOPS)
        expect(dialog()?.textContent).toContain('running jobs')
        expect(start).not.toHaveBeenCalled()
        await click('Update')
        expect(start).toHaveBeenCalledExactlyOnceWith(['studio'], '1.5.0')
    })

    it('sends one request for a double click, and is disabled until it is answered', async () => {
        let finish: (ok: boolean) => void = () => {}
        start.mockImplementation(() => new Promise<boolean>(resolve => (finish = resolve)))
        await mount()
        await click('Update Studio Mac')
        const confirm = button('Update')
        await act(async () => {
            confirm.click()
            confirm.click()
        })
        expect(start).toHaveBeenCalledOnce()
        expect(button('Update Studio Mac').disabled).toBe(true)
        expect(button('Update Mac mini').disabled).toBe(true)
        await act(async () => finish(true))
        expect(button('Update Studio Mac').disabled).toBe(false)
    })

    it.each([
        ['refused', async () => false],
        [
            'failed',
            async (): Promise<boolean> => {
                throw new Error('secret broker text')
            }
        ]
    ])('shows one plain sentence when the start is %s', async (_how, result) => {
        start.mockImplementation(result)
        await mount()
        await click('Update Studio Mac')
        await click('Update')
        expect(container.textContent).toContain("PAIR couldn't start the update.")
        expect(container.textContent).not.toContain('secret')
        expect(button('Update Studio Mac').disabled).toBe(false)
        expect(button('Update all').disabled).toBe(false)
    })
})

describe('Update all', () => {
    it('lists who is updated and who is skipped, and Cancel sends nothing', async () => {
        const nas = node('nas', 'Den Mac', { version: '1.4.0' })
        setNodes(self, studio, mini, nas)
        await mount()
        await click('Update all')
        const text = dialog()?.textContent ?? ''
        expect(text).toContain('Mac mini')
        expect(text).toContain('Studio Mac')
        expect(text).toContain("Den Mac: it doesn't allow updates from paired computers")
        expect(text).toContain(STOPS)
        expect(text).toContain('This Mac goes last, and PAIR will restart here.')
        await click('Cancel')
        expect(start).not.toHaveBeenCalled()
    })

    it('sends every listed computer with this Mac last', async () => {
        await mount()
        await click('Update all')
        await click('Update')
        expect(start).toHaveBeenCalledExactlyOnceWith(['mini', 'studio', 'self'], '1.5.0')
    })

    it('does not mention this Mac going last when it is not listed', async () => {
        setNodes(node('self', 'This Mac', { version: '1.5.0' }), studio)
        await mount()
        await click('Update all')
        expect(dialog()?.textContent).not.toContain('goes last')
    })

    it('is missing when only this Mac could be updated', async () => {
        setNodes(self, node('studio', 'Studio Mac', { version: '1.5.0' }))
        await mount()
        expect(buttons('Update all')).toHaveLength(0)
    })

    it('leaves out a computer that goes offline while the question is open', async () => {
        await mount()
        await click('Update all')
        await act(async () => setNodes(self, { ...studio, status: 'offline' }, mini))
        expect(dialog()?.textContent).toContain('Studio Mac: it is offline')
        await click('Update')
        expect(start).toHaveBeenCalledExactlyOnceWith(['mini', 'self'], '1.5.0')
    })

    it('closes the row question when its computer goes offline', async () => {
        await mount()
        await click('Update Studio Mac')
        await act(async () => setNodes(self, { ...studio, status: 'offline' }, mini))
        expect(buttons('Update')).toHaveLength(0)
        await act(async () => setNodes(self, studio, mini))
        expect(buttons('Update')).toHaveLength(0)
        expect(start).not.toHaveBeenCalled()
    })
})

describe('progress and end', () => {
    it('counts the computer being updated', async () => {
        await mount()
        await send(
            run([
                [mini, 'updated'],
                [studio, 'updating'],
                [self, 'pending']
            ])
        )
        expect(status()).toBe('Updating 2 of 3: Studio Mac')
        await send(
            run([
                [mini, 'asking'],
                [studio, 'pending']
            ])
        )
        expect(status()).toBe('Updating 1 of 2: Mac mini')
    })

    it.each([
        ['disabled', "it doesn't allow updates from paired computers"],
        ['not-latest', 'it sees a different latest version'],
        ['undone-before', 'this version was undone there before'],
        ['updating', 'it is already updating'],
        ['unsupported', "it can't update itself"],
        ['check-failed', "it couldn't check GitHub"],
        ['unavailable', "it didn't answer"],
        ['busy', 'it was still busy after 30 minutes'],
        ['stopped', 'the update was stopped there'],
        ['offline', 'it is offline'],
        ['timed-out', 'it took too long'],
        ['unpaired', 'it is no longer paired'],
        ['undone', "the new version didn't start properly and was undone"],
        ['', 'the update failed'],
        ['<b>new</b>', 'the update failed'],
        ['constructor', 'the update failed']
    ])('words the reason "%s"', async (reason, words) => {
        await mount()
        await send(
            run(
                [
                    [studio, 'failed', reason],
                    [mini, 'not-started']
                ],
                true
            )
        )
        expect(status()).toBe(`Stopped at Studio Mac: ${words}. Not updated: Mac mini.`)
    })

    it('leaves out "Not updated" when nothing was skipped', async () => {
        await mount()
        await send(run([[studio, 'failed', 'busy']], true))
        expect(status()).toBe('Stopped at Studio Mac: it was still busy after 30 minutes.')
    })

    it('names the one computer of a run of one', async () => {
        await mount()
        await send(run([[studio, 'updated']], true))
        expect(status()).toBe('Studio Mac is on PAIR 1.5.0.')
    })

    it('says all computers only when every listed one is on the version', async () => {
        await mount()
        const done = run(
            [
                [mini, 'updated'],
                [studio, 'updated']
            ],
            true
        )
        await send(done)
        expect(status()).toBe('Updated 2 computers to PAIR 1.5.0.')
        await act(async () =>
            setNodes(node('self', 'This Mac', { version: '1.5.0' }), studio, mini)
        )
        expect(status()).toBe('All computers are on PAIR 1.5.0.')
    })

    it('can be dismissed, and shows again for a new run', async () => {
        await mount()
        const done = run([[studio, 'updated']], true)
        await send(done)
        await click('Dismiss')
        expect(status()).toBe('')
        await send(done)
        expect(status()).toBe('')
        await send({ ...done, id: 'f'.repeat(32) })
        expect(status()).toBe('Studio Mac is on PAIR 1.5.0.')
    })

    it('cuts a long name and shows it as text', async () => {
        const long = { ...studio, name: `<img src=x>${'n'.repeat(60)}` }
        await mount()
        await send(run([[long, 'updating']]))
        expect(status()).toContain('<img src=x>')
        expect(status()).toContain('…')
        expect(status().length).toBeLessThan(60)
        expect(container.querySelector('img')).toBeNull()
    })

    it('shows the run again in a reopened window', async () => {
        await mount({ supported: true, run: run([[studio, 'updating']]) })
        expect(status()).toBe('Updating 1 of 1: Studio Mac')
    })

    it('keeps a newer notification over a late first answer', async () => {
        await open()
        await send(run([[studio, 'updated']], true))
        await act(async () => answer({ supported: true, run: run([[studio, 'updating']]) }))
        await act(async () => root.render(createElement(NodeList)))
        expect(status()).toBe('Studio Mac is on PAIR 1.5.0.')
    })

    it('clears when the main process clears the run', async () => {
        await mount()
        await send(run([[mini, 'updating']]))
        await send(null)
        expect(status()).toBe('')
        expect(button('Update Studio Mac').disabled).toBe(false)
    })
})
