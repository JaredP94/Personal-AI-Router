// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { updateTarget } from '@/shared/utils/update-plan'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { useNodesStore } from '@/ui/stores/nodes.store'
import { useUpdateRunStore } from '@/ui/stores/update-run.store'

/** What an update started here would install, or null when none can be started. */
export function useUpdateTarget(): {
    selfId: string
    version: string
    canInstallHere: boolean
} | null {
    const supported = useUpdateRunStore(state => state.supported)
    const canInstallHere = useUpdateRunStore(state => state.canInstallHere)
    const selfId = useConnectionStore(state => state.selfId)
    const app = useNodesStore(state => (selfId ? state.nodes.get(selfId)?.app : undefined))
    const version = updateTarget(app)
    return supported && selfId && version ? { selfId, version, canInstallHere } : null
}

export function useUpdateBusy(): boolean {
    return useUpdateRunStore(state => state.sending || (state.run !== null && !state.run.finished))
}
