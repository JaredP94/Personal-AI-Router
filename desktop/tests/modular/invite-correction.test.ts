// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Invite } from '@/shared/types/cluster'
import { MODULAR_INVITE_STATUS_POLL_INTERVAL_MS } from '@/shared/constants/modular-runtime'
import { InvitePairingPanel } from '@/ui/components/InvitePairingPanel'
import { useInvitePairing } from '@/ui/hooks/useInvitePairing'
import PendingInviteCard from '@/ui/components/ClusterSettings/PendingInviteCard'
import { InviteApprovalModal } from '@/ui/components/InviteApprovalModal'
import { useClusterInvitationsStore } from '@/ui/stores/cluster-invitations.store'

function invite(overrides: Partial<Invite> = {}): Invite {
    return {
        inviteId: 'synthetic',
        fromNodeId: 'peer',
        fromNodeUuid: 'peer-uuid',
        fromNodeName: 'Peer',
        toNodeId: null,
        clusterId: 'test-cluster',
        clusterFriendlyName: 'Test',
        pin: null,
        state: 'pending',
        reason: '',
        createdAt: 1,
        respondedAt: null,
        ...overrides
    }
}

function deferred() {
    let resolveReply: (value: Invite) => void = () => {
        throw new Error('Promise not initialized')
    }
    const promise = new Promise<Invite>(resolve => {
        resolveReply = resolve
    })
    return { promise, resolve: resolveReply }
}

const store = useClusterInvitationsStore
const respondToInvite = vi.fn<() => Promise<Invite>>()
const inviteStatus = vi.fn<() => Promise<Invite>>()
const inviteNode = vi.fn<() => Promise<Invite>>()
const abandonIfSolo = vi.fn(async () => {})
const cancelInvite = vi.fn<() => Promise<Invite>>()
let pendingPush = (_: Invite[]) => {}
let failedPush = (_: Invite) => {}
let container: HTMLDivElement
let root: Root

function button(label: string) {
    return Array.from(document.querySelectorAll('button')).find(
        entry => entry.textContent === label
    )
}

function pinInput() {
    const input = document.querySelector('input')
    if (!input) throw new Error('Expected PIN input')
    return input
}

function typeSyntheticPin() {
    act(() => {
        const input = pinInput()
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set?.call(
            input,
            '123456'
        )
        input.dispatchEvent(new Event('input', { bubbles: true }))
    })
}

function showModal() {
    root.render(createElement(InviteApprovalModal))
}

function selectPending(entry = invite()) {
    pendingPush([entry])
    store.getState().setActiveInvite(entry.inviteId)
}

beforeEach(() => {
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    Object.defineProperty(HTMLDialogElement.prototype, 'showModal', {
        configurable: true,
        value(this: HTMLDialogElement) {
            this.open = true
        }
    })
    Object.defineProperty(HTMLDialogElement.prototype, 'close', {
        configurable: true,
        value(this: HTMLDialogElement) {
            this.open = false
        }
    })
    vi.resetAllMocks()
    inviteStatus.mockResolvedValue(invite())
    vi.stubGlobal('pairApi', {
        cluster: {
            respondToInvite,
            inviteStatus,
            inviteNode,
            abandonIfSolo,
            cancelInvite,
            onInviteReceived: () => () => {},
            onInviteFailed: (cb: (result: Invite) => void) => {
                failedPush = cb
                return () => {}
            },
            onPendingInvitesChanged: (cb: (invites: Invite[]) => void) => {
                pendingPush = cb
                return () => {}
            }
        },
        nodes: { onMembersChanged: () => () => {} }
    })
    store.getState().subscribe()
    container = document.createElement('div')
    document.body.appendChild(container)
    root = createRoot(container)
})

afterEach(() => {
    act(() => root.unmount())
    store.getState().cleanup()
    container.remove()
    Reflect.deleteProperty(HTMLDialogElement.prototype, 'showModal')
    Reflect.deleteProperty(HTMLDialogElement.prototype, 'close')
    vi.unstubAllGlobals()
    vi.useRealTimers()
})

describe('inbound PIN correction', () => {
    it.each(['Close', 'Decline'])(
        'allows %s during an outage without losing the invite',
        async label => {
            const entry = invite({ attemptsRemaining: 1 })
            respondToInvite.mockRejectedValueOnce(new Error('Worker unavailable'))
            await act(async () => {
                selectPending(entry)
                showModal()
            })
            typeSyntheticPin()
            const control =
                label === 'Close'
                    ? document.querySelector<HTMLButtonElement>('button[aria-label="Close"]')
                    : button(label)
            expect(control).toBeTruthy()
            await act(async () => control?.click())
            expect(store.getState().activeInviteId).toBeNull()
            expect(document.querySelector('input')).toBeNull()
            expect(store.getState().pendingInvites).toEqual([entry])
            await act(async () => store.getState().setActiveInvite(entry.inviteId))
            expect(pinInput().value).toBe('')
            expect(document.body.textContent).toContain('1 attempt remaining')
            expect(respondToInvite).toHaveBeenCalledTimes(1)
            expect(respondToInvite).toHaveBeenCalledWith(entry.inviteId, false, undefined)
        }
    )

    it('declines a pending Settings card without selecting it or disturbing another prompt', async () => {
        const entry = invite()
        const other = invite({ inviteId: 'other' })
        const reply = deferred()
        respondToInvite.mockReturnValueOnce(reply.promise)
        await act(async () => {
            pendingPush([entry, other])
            store.getState().setActiveInvite(other.inviteId)
            root.render(createElement(PendingInviteCard, { invite: entry }))
        })
        const decline = button('Decline')
        expect(decline).toBeDefined()
        act(() => {
            decline?.click()
            decline?.click()
        })
        expect(respondToInvite).toHaveBeenCalledTimes(1)
        expect(respondToInvite).toHaveBeenCalledWith(entry.inviteId, false, undefined)
        await act(async () => {
            pendingPush([other])
            reply.resolve(invite({ state: 'declined' }))
        })
        expect(store.getState().activeInviteId).toBe(other.inviteId)
        await store.getState().respondToInvite(entry.inviteId, false)
        expect(respondToInvite).toHaveBeenCalledTimes(1)
    })

    it('accepts only one click, clears after a verified mistake, and keeps the same invite', async () => {
        const reply = deferred()
        respondToInvite.mockReturnValueOnce(reply.promise)
        await act(async () => {
            selectPending()
            showModal()
        })
        expect(document.body.textContent).not.toContain('remaining')
        typeSyntheticPin()
        act(() => pendingPush([{ ...invite() }]))
        expect(pinInput().value).toHaveLength(6)
        const join = button('Join cluster')
        expect(join?.disabled).toBe(false)
        act(() => {
            join?.click()
            join?.click()
        })
        expect(respondToInvite).toHaveBeenCalledTimes(1)
        await act(async () => {
            const corrected = invite({ attemptsRemaining: 2 })
            pendingPush([corrected])
            reply.resolve(corrected)
        })
        expect(pinInput().value).toBe('')
        expect(document.body.textContent).toContain('2 attempts remaining')
        expect(store.getState().activeInviteId).toBe('synthetic')
        expect(respondToInvite).toHaveBeenCalledTimes(1)

        const second = invite({ attemptsRemaining: 1 })
        respondToInvite.mockResolvedValueOnce(second)
        typeSyntheticPin()
        await act(async () => {
            button('Join cluster')?.click()
            pendingPush([second])
        })
        expect(pinInput().value).toBe('')
        expect(document.body.textContent).toContain('1 attempt remaining')
        expect(respondToInvite).toHaveBeenCalledTimes(2)
    })

    it('re-reads status on remount and does not replay or apply the previous dialog submission', async () => {
        const reply = deferred()
        respondToInvite.mockReturnValueOnce(reply.promise)
        await act(async () => {
            selectPending()
            showModal()
        })
        typeSyntheticPin()
        act(() => button('Join cluster')?.click())
        act(() => root.render(null))
        await act(async () => showModal())
        expect(inviteStatus).toHaveBeenCalledTimes(2)
        typeSyntheticPin()
        await act(async () => reply.resolve(invite({ attemptsRemaining: 2 })))
        expect(pinInput().value).toHaveLength(6)
        expect(respondToInvite).toHaveBeenCalledTimes(1)
    })

    it.each([
        ['pin-attempts-exhausted', 'No PIN attempts remain'],
        ['incorrect-pin', 'Incorrect PIN'],
        ['', 'Pairing failed']
    ])('shows a Close-only terminal message for failure reason %s', async (reason, message) => {
        const reply = deferred()
        respondToInvite.mockReturnValueOnce(reply.promise)
        await act(async () => {
            selectPending()
            showModal()
        })
        typeSyntheticPin()
        act(() => button('Join cluster')?.click())
        await act(async () => {
            const failed = invite({ state: 'failed', reason })
            failedPush(failed)
            pendingPush([])
            reply.resolve(failed)
        })
        expect(document.body.textContent).toContain(message)
        expect(document.querySelector('input')).toBeNull()
        expect(button('Close')).toBeDefined()
        if (!reason) expect(document.body.textContent).not.toContain('Incorrect PIN')
    })

    it('ignores a late correction after a terminal push and a different selection', async () => {
        const reply = deferred()
        respondToInvite.mockReturnValueOnce(reply.promise)
        await act(async () => {
            selectPending()
            showModal()
        })
        typeSyntheticPin()
        act(() => button('Join cluster')?.click())
        await act(async () => {
            pendingPush([])
            selectPending(invite({ inviteId: 'next', fromNodeName: 'Next peer' }))
        })
        typeSyntheticPin()
        await act(async () => reply.resolve(invite({ attemptsRemaining: 2 })))
        expect(document.body.textContent).toContain('Next peer')
        expect(document.body.textContent).not.toContain('attempts remaining')
        expect(pinInput().value).toHaveLength(6)
    })

    it('does not restore a stale count or a dropped entry from a late hydration', async () => {
        await act(async () => {
            selectPending()
            showModal()
        })
        const stale = {
            pendingInvites: [invite({ attemptsRemaining: 2 })],
            members: [],
            info: { clusterId: null, isClustered: false, clusterFriendlyName: '' },
            identity: {
                clusterId: '',
                nodeUuid: 'self',
                nodeId: 'self',
                name: 'Self',
                certFingerprint: ''
            }
        }
        const applyCount = store.getState().prepareHydration()
        act(() => {
            pendingPush([invite({ attemptsRemaining: 1 })])
            applyCount(stale)
        })
        expect(document.body.textContent).toContain('1 attempt remaining')
        const applyDropped = store.getState().prepareHydration()
        act(() => {
            pendingPush([])
            applyDropped(stale)
        })
        expect(store.getState().pendingInvites).toHaveLength(0)
    })
})

function Inviter() {
    const pairing = useInvitePairing()
    return createElement(
        'div',
        {},
        createElement('button', { onClick: () => void pairing.start('test-peer') }, 'Send invite'),
        createElement(InvitePairingPanel, {
            invite: pairing.invite,
            error: pairing.error,
            onReset: pairing.reset
        })
    )
}

it('keeps the inviter waiting after a confirmed mistake and ignores a previous exchange reply', async () => {
    vi.useFakeTimers()
    const stale = deferred()
    inviteNode.mockResolvedValueOnce(invite()).mockResolvedValueOnce(invite({ inviteId: 'next' }))
    inviteStatus
        .mockResolvedValueOnce(invite({ attemptsRemaining: 2 }))
        .mockReturnValueOnce(stale.promise)
    act(() => root.render(createElement(Inviter)))
    await act(async () => button('Send invite')?.click())
    await act(async () => vi.advanceTimersByTimeAsync(MODULAR_INVITE_STATUS_POLL_INTERVAL_MS))
    expect(document.body.textContent).toContain('2 attempts remaining')
    expect(button('Try again')).toBeUndefined()
    expect(abandonIfSolo).not.toHaveBeenCalled()

    await act(async () => vi.advanceTimersByTimeAsync(MODULAR_INVITE_STATUS_POLL_INTERVAL_MS))
    await act(async () => button('Send invite')?.click())
    await act(async () =>
        stale.resolve(invite({ state: 'failed', reason: 'pin-attempts-exhausted' }))
    )
    expect(document.body.textContent).not.toContain('attempts remaining')
    expect(button('Cancel')).toBeDefined()
    expect(abandonIfSolo).not.toHaveBeenCalled()

    inviteStatus.mockResolvedValueOnce(
        invite({ inviteId: 'next', state: 'failed', reason: 'pin-attempts-exhausted' })
    )
    await act(async () => vi.advanceTimersByTimeAsync(MODULAR_INVITE_STATUS_POLL_INTERVAL_MS))
    expect(document.body.textContent).toContain('No PIN attempts remain')
    expect(button('Try again')).toBeDefined()
    expect(abandonIfSolo).toHaveBeenCalledTimes(1)
})

function Canceller() {
    const pairing = useInvitePairing()
    return createElement(
        'div',
        {},
        createElement('button', { onClick: () => void pairing.start('test-peer') }, 'Send invite'),
        createElement('button', { onClick: pairing.reset }, 'Dismiss'),
        createElement(InvitePairingPanel, {
            invite: pairing.invite,
            error: pairing.error,
            onReset: pairing.reset,
            onCancel: () => void pairing.cancel()
        })
    )
}

describe('outbound cancel ownership', () => {
    const click = (label: string) => act(async () => button(label)?.click())

    async function startAndCancel() {
        const reply = deferred()
        inviteNode.mockResolvedValueOnce(invite({ pin: 'first' }))
        cancelInvite.mockReturnValueOnce(reply.promise)
        act(() => root.render(createElement(Canceller)))
        await click('Send invite')
        await click('Cancel')
        return reply
    }

    const settle = (reply: ReturnType<typeof deferred>) =>
        act(async () => reply.resolve(invite({ state: 'canceled' })))

    it('sends one request and one cleanup for repeated clicks, without further polls', async () => {
        vi.useFakeTimers()
        const reply = await startAndCancel()
        await click('Cancel')
        await click('Cancel')
        await act(async () => vi.advanceTimersByTimeAsync(MODULAR_INVITE_STATUS_POLL_INTERVAL_MS))
        expect(cancelInvite).toHaveBeenCalledTimes(1)
        expect(inviteStatus).not.toHaveBeenCalled()
        expect(abandonIfSolo).not.toHaveBeenCalled()
        await settle(reply)
        expect(abandonIfSolo).toHaveBeenCalledTimes(1)
        expect(button('Cancel')).toBeUndefined()
    })

    it('still cleans up once when the cancel request fails', async () => {
        inviteNode.mockResolvedValueOnce(invite())
        cancelInvite.mockRejectedValueOnce(new Error('synthetic'))
        act(() => root.render(createElement(Canceller)))
        await click('Send invite')
        await click('Cancel')
        expect(abandonIfSolo).toHaveBeenCalledTimes(1)
        expect(button('Cancel')).toBeUndefined()
    })

    it('keeps cleanup ownership across dismissal', async () => {
        const reply = await startAndCancel()
        await click('Dismiss')
        await click('Dismiss')
        await settle(reply)
        expect(cancelInvite).toHaveBeenCalledTimes(1)
        expect(abandonIfSolo).toHaveBeenCalledTimes(1)
    })

    it('keeps cleanup ownership across unmount', async () => {
        const reply = await startAndCancel()
        act(() => root.render(null))
        await settle(reply)
        expect(cancelInvite).toHaveBeenCalledTimes(1)
        expect(abandonIfSolo).toHaveBeenCalledTimes(1)
    })

    it('yields cleanup and UI to a newer exchange started after dismissal', async () => {
        const reply = await startAndCancel()
        await click('Dismiss')
        inviteNode.mockResolvedValueOnce(invite({ inviteId: 'next', pin: 'second' }))
        await click('Send invite')
        await settle(reply)
        expect(abandonIfSolo).not.toHaveBeenCalled()
        expect(document.body.textContent).toContain('second')

        cancelInvite.mockResolvedValueOnce(invite({ inviteId: 'next', state: 'canceled' }))
        await click('Cancel')
        expect(cancelInvite).toHaveBeenLastCalledWith('next')
        expect(cancelInvite).toHaveBeenCalledTimes(2)
        expect(abandonIfSolo).toHaveBeenCalledTimes(1)
    })

    it('yields cleanup to a newer exchange owned by another consumer', async () => {
        const reply = await startAndCancel()
        act(() => root.render(null))
        inviteNode.mockResolvedValueOnce(invite({ inviteId: 'next', pin: 'second' }))
        act(() => root.render(createElement(Canceller, { key: 'other' })))
        await click('Send invite')
        await settle(reply)
        expect(abandonIfSolo).not.toHaveBeenCalled()
        expect(document.body.textContent).toContain('second')
    })
})
