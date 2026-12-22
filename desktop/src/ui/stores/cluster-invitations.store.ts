// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { create } from 'zustand'
import type { ClusterInitialSnapshot } from '@/shared/types/bootstrap'
import type { ClusterNode, Invite } from '@/shared/types/cluster'

interface ClusterInvitationsStore {
    /**
     * Every live inbound invite awaiting the local user's PIN entry. Electron
     * main is authoritative: this list is hydrated from `cluster:get-initial` and
     * replaced on every `cluster:pending-invites-changed` snapshot.
     */
    pendingInvites: Invite[]
    /** The invite currently surfaced in the approval modal, if any. */
    activeInviteId: string | null
    failedInvite: Invite | null
    respondingInvites: ReadonlySet<string>
    /** Full cluster membership (members + pending), driven by `nodes:changed`. */
    members: ClusterNode[]
    subscribe: () => void
    initialize: (initial?: ClusterInitialSnapshot) => Promise<void>
    prepareHydration: () => (snapshot: ClusterInitialSnapshot) => void
    refresh: () => Promise<void>
    cleanup: () => void
    /** Surface a specific pending invite in the approval modal (e.g. from the card). */
    setActiveInvite: (inviteId: string) => void
    /** Close the approval modal without responding. */
    clearActiveInvite: () => void
    /** Accept (with PIN) or decline a specific inbound invite. */
    respondToInvite: (inviteId: string, accept: boolean, pin?: string) => Promise<Invite | null>
}

let unsubs: Array<() => void> = []
let pendingPushSeq = 0
let membersPushSeq = 0
let subscribedPendingSeq = 0
let subscribedMembersSeq = 0

/** Drop `activeInviteId` if the invite it points at is no longer pending. */
function stillActive(activeInviteId: string | null, invites: Invite[]): string | null {
    if (!activeInviteId) return null
    return invites.some(invite => invite.inviteId === activeInviteId) ? activeInviteId : null
}

export const useClusterInvitationsStore = create<ClusterInvitationsStore>((set, get) => ({
    pendingInvites: [],
    activeInviteId: null,
    failedInvite: null,
    respondingInvites: new Set(),
    members: [],

    prepareHydration: () => {
        const pendingBefore = pendingPushSeq
        const membersBefore = membersPushSeq
        return snapshot => {
            set(state => {
                const pendingInvites =
                    pendingPushSeq === pendingBefore
                        ? snapshot.pendingInvites
                        : state.pendingInvites
                return {
                    pendingInvites,
                    members: membersPushSeq === membersBefore ? snapshot.members : state.members,
                    activeInviteId: stillActive(state.activeInviteId, pendingInvites)
                }
            })
        }
    },

    subscribe: () => {
        if (!window.pairApi || unsubs.length > 0) return
        subscribedPendingSeq = pendingPushSeq
        subscribedMembersSeq = membersPushSeq
        unsubs.push(
            // A fresh arrival: surface it in the modal. Main also emits the full
            // list via `cluster:pending-invites-changed`, so this only picks which
            // invite the modal shows.
            window.pairApi.cluster.onInviteReceived(invite => {
                if (invite.state === 'pending') get().setActiveInvite(invite.inviteId)
            }),
            window.pairApi.cluster.onInviteFailed(invite => {
                if (get().activeInviteId === invite.inviteId && invite.state === 'failed') {
                    set({ activeInviteId: null, failedInvite: invite })
                }
            }),
            window.pairApi.cluster.onPendingInvitesChanged(invites => {
                pendingPushSeq += 1
                set(state => ({
                    pendingInvites: invites,
                    activeInviteId: stillActive(state.activeInviteId, invites)
                }))
            }),
            window.pairApi.nodes.onMembersChanged(members => {
                membersPushSeq += 1
                set({ members })
            })
        )
    },

    initialize: async initial => {
        get().subscribe()
        if (initial) {
            set(state => {
                const pendingInvites =
                    pendingPushSeq === subscribedPendingSeq
                        ? initial.pendingInvites
                        : state.pendingInvites
                const members =
                    membersPushSeq === subscribedMembersSeq ? initial.members : state.members
                return {
                    pendingInvites,
                    members,
                    activeInviteId: stillActive(state.activeInviteId, pendingInvites)
                }
            })
        } else {
            await get().refresh()
        }
    },

    refresh: async () => {
        const apply = get().prepareHydration()
        try {
            apply(await window.pairApi.cluster.getInitial())
        } catch {
            // A failed read does not invalidate previously reported invites.
        }
    },

    cleanup: () => {
        unsubs.forEach(u => u())
        unsubs = []
        // Invalidate snapshot getters still in flight across cleanup. Keep the
        // per-invite submission lock until the request actually completes.
        pendingPushSeq += 1
        membersPushSeq += 1
        set({ pendingInvites: [], members: [], activeInviteId: null, failedInvite: null })
    },

    setActiveInvite: inviteId => {
        set({ activeInviteId: inviteId, failedInvite: null })
    },

    clearActiveInvite: () => {
        set({ activeInviteId: null, failedInvite: null })
    },

    respondToInvite: async (inviteId, accept, pin) => {
        const { activeInviteId, pendingInvites, respondingInvites } = get()
        // This lock is synchronous and outlives a modal mount. Disabling the
        // buttons alone would allow two same-turn clicks or a remount to race.
        if (respondingInvites.has(inviteId)) return null
        // Settings can decline any live card without opening its PIN dialog.
        if (accept && inviteId !== activeInviteId) return null
        if (!pendingInvites.some(invite => invite.inviteId === inviteId)) return null
        set({ respondingInvites: new Set(respondingInvites).add(inviteId) })
        try {
            return await window.pairApi.cluster.respondToInvite(inviteId, accept, pin)
        } finally {
            const next = new Set(get().respondingInvites)
            next.delete(inviteId)
            set({ respondingInvites: next })
        }
    }
}))
