// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { nodeRecordKey } from '@/shared/utils/node-record-key'
import { create } from 'zustand'
import type { AvailableNode } from '@/shared/types/cluster'

interface DiscoveredNodesStore {
    nodes: AvailableNode[]
    initialize: () => Promise<void>
    refresh: () => Promise<void>
    cleanup: () => void
}

let unsubs: Array<() => void> = []

function validNodes(nodes: AvailableNode[]): AvailableNode[] {
    const records = new Map<string, AvailableNode>()
    for (const node of nodes) {
        const id = nodeRecordKey(node)
        if (id) records.set(id, { ...node, id })
    }
    return [...records.values()]
}

function sameOptionalStringArray(
    left: string[] | undefined,
    right: string[] | undefined
): boolean {
    if (left === right) return true
    if (!left || !right || left.length !== right.length) return false
    for (let i = 0; i < left.length; i += 1) {
        if (left[i] !== right[i]) return false
    }
    return true
}

function sameAvailableNode(left: AvailableNode, right: AvailableNode): boolean {
    return (
        left.id === right.id &&
        left.hostUuid === right.hostUuid &&
        left.peerRecordId === right.peerRecordId &&
        left.identityVerification === right.identityVerification &&
        left.name === right.name &&
        left.ipAddress === right.ipAddress &&
        sameOptionalStringArray(left.ipAddresses, right.ipAddresses) &&
        left.port === right.port &&
        left.lastSeen === right.lastSeen &&
        left.trusted === right.trusted &&
        left.clustered === right.clustered
    )
}

function sameAvailableNodeList(left: AvailableNode[], right: AvailableNode[]): boolean {
    if (left.length !== right.length) return false
    for (let i = 0; i < left.length; i += 1) {
        if (!sameAvailableNode(left[i], right[i])) return false
    }
    return true
}

export const useDiscoveredNodesStore = create<DiscoveredNodesStore>((set, get) => ({
    nodes: [],

    initialize: async () => {
        await useDiscoveredNodesStore.getState().refresh()

        if (!window.pairApi) return
        unsubs.push(
            window.pairApi.discovery.onNodesChanged(nodes => {
                const next = validNodes(nodes)
                if (sameAvailableNodeList(get().nodes, next)) return
                set({ nodes: next })
            })
        )
    },

    refresh: async () => {
        try {
            const next = validNodes(await window.pairApi.discovery.getNodes())
            if (sameAvailableNodeList(get().nodes, next)) return
            set({ nodes: next })
        } catch {
            if (get().nodes.length > 0) set({ nodes: [] })
        }
    },

    cleanup: () => {
        unsubs.forEach(u => u())
        unsubs = []
        set({ nodes: [] })
    }
}))
