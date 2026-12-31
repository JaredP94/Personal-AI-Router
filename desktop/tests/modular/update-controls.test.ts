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
const START_ERROR = "PAIR couldn't start the update."
const currentSelf = node('self', 'This Mac', { version: '1.5.0' })
const currentStudio = { ...studio, app: { version: '1.5.0' } }
const currentMini = { ...mini, app: { version: '1.5.0' } }
const newerSelf = node('self', 'This Mac', {
    ...self.app,
    version: '1.4.0',
    latestVersion: '1.6.0'
})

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

async function mount(view: UpdateRunView = { supported: true, canInstallHere: true, run: null }) {
    await open(view)
    await act(async () => root.render(createElement(NodeList)))
}

const send = (value: UpdateRun | null) =>
    act(async () => push({ supported: true, canInstallHere: true, run: value }))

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
    const values = new Map<string, string>()
    vi.stubGlobal('localStorage', {
        getItem: vi.fn((key: string) => values.get(key) ?? null),
        setItem: vi.fn((key: string, value: string) => values.set(key, value)),
        removeItem: vi.fn((key: string) => values.delete(key))
    })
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
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
})

describe('row button', () => {
    it('uses the cleaned, trimmed and shortened name in the button label and title', async () => {
        const name = ` \u202E\u0007${'n'.repeat(33)} `
        const short = `${'n'.repeat(31)}…`
        setNodes(self, { ...studio, name })
        await mount()
        await click(`Update ${short}`)
        expect(dialog()?.textContent).toContain(`Update ${short} to PAIR 1.5.0?`)
    })

    it('uses a fallback for a name containing only whitespace and stripped characters', async () => {
        setNodes(self, { ...studio, name: ' \u202E\u0007 ' })
        await mount()
        await click('Update Another computer')
        expect(dialog()?.textContent).toContain('Update Another computer to PAIR 1.5.0?')
    })

    it('only sends the original row when another peer and this Mac become eligible', async () => {
        setNodes(currentSelf, studio)
        await mount()
        await click('Update Studio Mac')
        await act(async () => setNodes(self, studio, mini))
        await click('Update')
        expect(start).toHaveBeenCalledExactlyOnceWith(['studio'], '1.5.0')
    })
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
        await mount({ supported: false, canInstallHere: false, run: run([[studio, 'updating']]) })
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

    it('closes the dialog when the computer withdraws permission but stays listed', async () => {
        await mount()
        await click('Update Studio Mac')
        expect(dialog()).not.toBeNull()
        await act(async () =>
            setNodes(self, { ...studio, app: { ...old, remoteUpdates: false } }, mini)
        )
        expect(container.textContent).toContain('STUDIO MAC')
        expect(dialog()).toBeNull()
        expect(start).not.toHaveBeenCalled()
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

describe('both update controls', () => {
    it.each(['Update all', 'Update Studio Mac'])('closes %s if the target changes', async label => {
        await mount()
        await click(label)
        expect(dialog()?.textContent).toContain('1.5.0')
        await act(async () => setNodes(newerSelf, studio, mini))
        expect(dialog()).toBeNull()
        await act(async () => setNodes(self, studio, mini))
        expect(dialog()).toBeNull()
        expect(start).not.toHaveBeenCalled()
    })

    it.each(['Update all', 'Update Studio Mac'])(
        'closes %s through the same dialog on Cancel',
        async label => {
            await mount()
            await click(label)
            const opened = dialog()
            expect(opened).toBeInstanceOf(HTMLDialogElement)
            await click('Cancel')
            expect(dialog()).toBeNull()
            expect(opened?.isConnected).toBe(true)
            await click(label)
            expect(dialog()).toBe(opened)
        }
    )

    it.each(['Update all', 'Update Studio Mac'])(
        'keeps focus near %s after confirming while the trigger is disabled',
        async label => {
            const response = Promise.withResolvers<boolean>()
            start.mockReturnValue(response.promise)
            await mount()
            const trigger = button(label)
            trigger.focus()
            await click(label)
            const confirm = button('Update')
            confirm.focus()
            expect(document.activeElement).toBe(confirm)
            await click('Update')
            expect(dialog()).toBeNull()
            expect(trigger.disabled).toBe(true)
            expect(document.activeElement).not.toBe(document.body)
            expect(document.activeElement?.contains(trigger)).toBe(true)
            await act(async () => response.resolve(true))
        }
    )

    it.each(['Update all', 'Update Studio Mac'])('closes %s when a run starts', async label => {
        await mount()
        await click(label)
        await send(run([[mini, 'updating']]))
        expect(dialog()).toBeNull()
        expect(button('Update all').disabled).toBe(true)
        await send(run([[mini, 'updated']], true))
        expect(dialog()).toBeNull()
        expect(button('Update all').disabled).toBe(false)
        expect(start).not.toHaveBeenCalled()
    })
})

describe('Update all', () => {
    it('skips this Mac outside Applications but keeps the other update buttons', async () => {
        const view = { supported: true, canInstallHere: false, run: null }
        await mount(view)
        expect(button('Update Studio Mac').disabled).toBe(false)
        await click('Update all')
        expect(dialog()?.textContent).toContain(
            'move PAIR to the Applications folder to update it here'
        )
        expect(dialog()?.textContent).not.toContain('PAIR will restart here')
        await click('Update')
        expect(start).toHaveBeenCalledExactlyOnceWith(['mini', 'studio'], '1.5.0')
    })
    it('does not add a newly eligible peer or this Mac, and still skips an original peer that drops out', async () => {
        const den = node('den', 'Den Mac', old)
        setNodes(currentSelf, studio, mini, { ...den, status: 'offline' })
        await mount()
        await click('Update all')
        const newcomer = node('new', 'New Mac', old)
        await act(async () => setNodes(self, studio, { ...mini, status: 'offline' }, den, newcomer))
        expect(dialog()?.querySelector('ul')?.textContent).toBe('Studio Mac')
        expect(dialog()?.textContent).toContain('Mac mini: it is offline')
        expect(dialog()?.querySelectorAll('ul')[1]?.textContent).toContain(
            'Den Mac: its status changed. Close this and try again to include it.'
        )
        expect(dialog()?.textContent).not.toContain('PAIR will restart here')
        await click('Update')
        expect(start).toHaveBeenCalledExactlyOnceWith(['studio'], '1.5.0')
    })

    it('does not re-add a dropped computer in the same confirmation', async () => {
        await mount()
        await click('Update all')
        await act(async () => setNodes(self, studio, { ...mini, status: 'offline' }))
        expect(dialog()?.textContent).toContain('Mac mini: it is offline')
        await act(async () => setNodes(self, studio, mini))
        expect(dialog()?.querySelector('ul')?.textContent).toBe('Studio MacThis Mac (this Mac)')
        expect(dialog()?.textContent).toContain(
            'Mac mini: its status changed. Close this and try again to include it.'
        )
        await click('Update')
        expect(start).toHaveBeenCalledExactlyOnceWith(['studio', 'self'], '1.5.0')
    })

    it('closes when only this Mac is left to update', async () => {
        setNodes(self, studio)
        await mount()
        await click('Update all')
        expect(dialog()?.textContent).toContain('This Mac (this Mac)')
        await act(async () => setNodes(self, { ...studio, status: 'offline' }))
        expect(dialog()).toBeNull()
        expect(start).not.toHaveBeenCalled()
    })

    it('closes when its only original remote target drops out, even if other targets are now eligible', async () => {
        setNodes(currentSelf, studio)
        await mount()
        await click('Update all')
        await act(async () => setNodes(self, { ...studio, status: 'offline' }, mini))
        expect(dialog()).toBeNull()
        expect(start).not.toHaveBeenCalled()
    })

    it('omits original targets already on the version and explains a peer removed from the list', async () => {
        const den = node('den', 'Den Mac', old)
        setNodes(self, studio, mini, den)
        await mount()
        await click('Update all')
        await act(async () => setNodes(self, studio, { ...mini, app: { version: '1.5.0' } }))
        expect(dialog()?.textContent).not.toContain('Mac mini')
        expect(dialog()?.textContent).toContain('Den Mac: it is no longer paired')
        await click('Update')
        expect(start).toHaveBeenCalledExactlyOnceWith(['studio', 'self'], '1.5.0')
    })

    it('marks this Mac even when its update is skipped', async () => {
        setNodes(
            { ...self, app: { version: '1.4.0', latestVersion: '1.5.0', updateStep: 'waiting' } },
            studio
        )
        await mount()
        await click('Update all')
        expect(dialog()?.textContent).toContain('This Mac (this Mac): it is already updating')
        expect(dialog()?.textContent).not.toContain('PAIR will restart here')
    })

    it('explains and shortens skipped computers and labels this Mac in the update list', async () => {
        const preview = {
            ...node('preview:1', ' Preview ', old),
            identityVerification: 'unverified',
            peerRecordId: 'preview:1'
        }
        setNodes(
            self,
            studio,
            preview,
            node('unknown', 'Unknown'),
            node('waiting', 'w'.repeat(33), { ...old, updateStep: 'waiting' })
        )
        await mount()
        await click('Update all')
        const text = dialog()?.textContent
        expect(text).toContain('This Mac (this Mac)')
        expect(text).toContain("Preview: it isn't verified")
        expect(text).toContain('Unknown: its version is unknown')
        expect(text).toContain(`${'w'.repeat(31)}…: it is already updating`)
        expect(text).toContain('waits for its running jobs')
    })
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
    it('has an empty live region before any run and never shows Dismiss during a run', async () => {
        await mount()
        const region = container.querySelector('[aria-live="polite"]')
        expect(region?.textContent).toBe('')
        await send(
            run([
                [mini, 'updated'],
                [studio, 'pending'],
                [self, 'pending']
            ])
        )
        expect(container.querySelector('[aria-live="polite"]')).toBe(region)
        expect(status()).toBe('Updating 2 of 3: Studio Mac')
        expect(buttons('Dismiss')).toHaveLength(0)
    })

    it.each([false, true])(
        'does not show a late start error beside an unfinished run (reject=%s)',
        async reject => {
            const response = Promise.withResolvers<boolean>()
            start.mockReturnValue(response.promise)
            await mount()
            await click('Update Studio Mac')
            await click('Update')
            await send(run([[mini, 'updating']]))
            await act(async () => {
                if (reject) response.reject(new Error('late answer'))
                else response.resolve(false)
            })
            expect(status()).toBe('Updating 1 of 1: Mac mini')
            expect(container.textContent).not.toContain(START_ERROR)
        }
    )

    it('can close a start error and clears it automatically when a new run arrives', async () => {
        start.mockResolvedValue(false)
        await mount()
        await click('Update Studio Mac')
        await click('Update')
        expect(container.textContent).toContain(START_ERROR)
        await click('Close')
        expect(container.textContent).not.toContain(START_ERROR)
        await click('Update Studio Mac')
        await click('Update')
        expect(container.textContent).toContain(START_ERROR)
        await send(run([[mini, 'updating']]))
        expect(container.textContent).not.toContain(START_ERROR)
    })

    it.each([
        [
            'offline without a record',
            { ...node('extra', 'Den Mac'), status: 'offline' } satisfies NodeItem
        ],
        [
            'offline with a retained current version',
            {
                ...node('extra', 'Den Mac', { version: '1.5.0' }),
                status: 'offline'
            } satisfies NodeItem
        ],
        ['installing', node('extra', 'Den Mac', { version: '1.5.0', updateStep: 'installing' })],
        ['failed', node('extra', 'Den Mac', { version: '1.5.0', updateStep: 'failed' })],
        ['unknown', node('extra', 'Den Mac')]
    ])(
        'does not count an extra paired computer that is %s, but ignores previews and engine-only rows',
        async (_reason, extra) => {
            const other = (key: string, manual: boolean): NodeItem => ({
                ...node(key, key),
                peerRecordId: key,
                identityVerification: manual ? 'manual' : 'unverified'
            })
            const preview = other('preview:1', false)
            const manual = other('manual:1', true)
            setNodes(currentSelf, currentStudio, currentMini, preview, manual, extra)
            await mount()
            await send(
                run(
                    [
                        [mini, 'updated'],
                        [studio, 'updated']
                    ],
                    true
                )
            )
            expect(status()).toBe('Updated 2 computers to PAIR 1.5.0.')
            await act(async () =>
                setNodes(currentSelf, currentStudio, currentMini, preview, manual)
            )
            expect(status()).toBe('All computers are on PAIR 1.5.0.')
        }
    )

    it('still counts a computer this run updated if it later goes offline', async () => {
        setNodes(currentSelf, currentStudio, currentMini)
        await mount()
        await send(
            run(
                [
                    [mini, 'updated'],
                    [studio, 'updated']
                ],
                true
            )
        )
        expect(status()).toBe('All computers are on PAIR 1.5.0.')
        await act(async () => setNodes(currentSelf, currentStudio, { ...mini, status: 'offline' }))
        expect(status()).toBe('All computers are on PAIR 1.5.0.')
    })

    it('restores a dismissal on reopen, but only for that run ID', async () => {
        setNodes(currentSelf, currentStudio)
        const done = run([[studio, 'updated']], true)
        await mount({ supported: true, canInstallHere: true, run: done })
        await click('Dismiss')
        await act(async () => root.unmount())
        useUpdateRunStore.getState().reset()
        root = createRoot(container)
        await mount({ supported: true, canInstallHere: true, run: done })
        expect(status()).toBe('')
        await send({ ...done, id: 'f'.repeat(32) })
        expect(status()).toBe('Studio Mac is on PAIR 1.5.0.')
    })

    it.each([false, true])('works without usable storage (throws=%s)', async throws => {
        if (throws) {
            for (const method of ['getItem', 'setItem'] satisfies (keyof Storage)[]) {
                vi.mocked(window.localStorage[method]).mockImplementation(() => {
                    throw new Error('storage disabled')
                })
            }
        } else {
            vi.stubGlobal('localStorage', undefined)
        }
        await mount({
            supported: true,
            canInstallHere: true,
            run: run([[studio, 'updated']], true)
        })
        await click('Dismiss')
        expect(status()).toBe('')
        if (throws) {
            expect(window.localStorage.getItem).toHaveBeenCalledOnce()
            expect(window.localStorage.setItem).toHaveBeenCalledOnce()
        }
    })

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
        setNodes(currentSelf, { ...studio, app: undefined })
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
        await act(async () => setNodes(currentSelf, currentStudio, currentMini))
        expect(status()).toBe('All computers are on PAIR 1.5.0.')
    })

    it.each<NodeAppInfo>([
        old,
        { version: '1.5.0', updateStep: 'installing' },
        { version: '1.5.0', updateStep: 'failed' }
    ])('uses past tense if an updated online computer reports %o', async app => {
        setNodes(currentSelf, currentStudio, currentMini)
        await mount()
        await send(
            run(
                [
                    [studio, 'updated'],
                    [mini, 'updated']
                ],
                true
            )
        )
        expect(status()).toBe('All computers are on PAIR 1.5.0.')
        await act(async () => setNodes(currentSelf, { ...studio, app }, currentMini))
        expect.soft(status()).toBe('Updated 2 computers to PAIR 1.5.0.')
        if (app === old) expect(button('Update Studio Mac').disabled).toBe(false)
        await send(run([[studio, 'updated']], true))
        expect(status()).toBe('Updated Studio Mac to PAIR 1.5.0.')
    })

    it('keeps focus in the bar after Dismiss even without an Update all button', async () => {
        setNodes(currentSelf, node('studio', 'Studio Mac', { version: '1.5.0' }))
        await mount({
            supported: true,
            canInstallHere: true,
            run: run([[studio, 'updated']], true)
        })
        expect(buttons('Update all')).toHaveLength(0)
        const dismiss = button('Dismiss')
        dismiss.focus()
        expect(document.activeElement).toBe(dismiss)
        await click('Dismiss')
        expect(buttons('Dismiss')).toHaveLength(0)
        expect(document.activeElement).not.toBe(document.body)
        expect(
            document.activeElement?.contains(container.querySelector('[aria-live="polite"]'))
        ).toBe(true)
    })

    it('can be dismissed, and shows again for a new run', async () => {
        setNodes(currentSelf, currentStudio)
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
        await mount({ supported: true, canInstallHere: true, run: run([[studio, 'updating']]) })
        expect(status()).toBe('Updating 1 of 1: Studio Mac')
    })

    it('keeps a newer notification over a late first answer', async () => {
        setNodes(currentSelf, currentStudio)
        await open()
        await send(run([[studio, 'updated']], true))
        await act(async () =>
            answer({ supported: true, canInstallHere: true, run: run([[studio, 'updating']]) })
        )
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
