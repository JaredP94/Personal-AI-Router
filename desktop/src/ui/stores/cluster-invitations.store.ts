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
    /** Full cluster membership (members + pending), driven by `nodes:changed`. */
    members: ClusterNode[]
    subscribe: () => void
    initialize: (initial?: ClusterInitialSnapshot) => Promise<void>
    hydrate: (snapshot: ClusterInitialSnapshot) => void
    refresh: () => Promise<void>
    cleanup: () => void
    /** Surface a specific pending invite in the approval modal (e.g. from the card). */
    setActiveInvite: (inviteId: string) => void
    /** Close the approval modal without responding. */
    clearActiveInvite: () => void
    /** Accept (with PIN) or decline a specific inbound invite. */
    respondToInvite: (inviteId: string, accept: boolean, pin?: string) => Promise<Invite>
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
    members: [],

    hydrate: snapshot => {
        set(state => ({
            pendingInvites: snapshot.pendingInvites,
            members: snapshot.members,
            activeInviteId: stillActive(state.activeInviteId, snapshot.pendingInvites)
        }))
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
                if (invite.state === 'pending') set({ activeInviteId: invite.inviteId })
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
        const pendingBefore = pendingPushSeq
        const membersBefore = membersPushSeq
        try {
            const snapshot = await window.pairApi.cluster.getInitial()
            set(state => {
                const pendingInvites =
                    pendingPushSeq === pendingBefore
                        ? snapshot.pendingInvites
                        : state.pendingInvites
                const members = membersPushSeq === membersBefore ? snapshot.members : state.members
                return {
                    pendingInvites,
                    members,
                    activeInviteId: stillActive(state.activeInviteId, pendingInvites)
                }
            })
        } catch {
            set(state => {
                const pendingInvites = pendingPushSeq === pendingBefore ? [] : state.pendingInvites
                const members = membersPushSeq === membersBefore ? [] : state.members
                return {
                    pendingInvites,
                    members,
                    activeInviteId: stillActive(state.activeInviteId, pendingInvites)
                }
            })
        }
    },

    cleanup: () => {
        unsubs.forEach(u => u())
        unsubs = []
        pendingPushSeq = 0
        membersPushSeq = 0
        subscribedPendingSeq = 0
        subscribedMembersSeq = 0
        set({ pendingInvites: [], members: [], activeInviteId: null })
    },

    setActiveInvite: inviteId => {
        set({ activeInviteId: inviteId })
    },

    clearActiveInvite: () => {
        set({ activeInviteId: null })
    },

    respondToInvite: async (inviteId, accept, pin) => {
        // Main prunes the invite from the authoritative set on any terminal
        // outcome and re-emits `cluster:pending-invites-changed`, so the local
        // list updates itself — no optimistic mutation needed here.
        return window.pairApi.cluster.respondToInvite(inviteId, accept, pin)
    }
}))
