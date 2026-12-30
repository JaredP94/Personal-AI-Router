// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { Text } from '@nvidia/foundations-react-core'
import { memo } from 'react'
import type { NodeAppInfo } from '@/shared/types/app-info'
import type { NodeItem } from '@/shared/types/nodes'
import { appVersionState, type AppVersionState } from '@/shared/utils/app-version-state'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { useNodesStore } from '@/ui/stores/nodes.store'

const VERSION_STATE_TEXT: Record<AppVersionState, string> = {
    unknown: 'Unknown version, update manually',
    updating: 'Updating',
    waiting: 'Waiting for jobs to finish',
    failed: 'Update failed',
    available: 'Update available',
    unchecked: '',
    current: 'Up to date'
}

function localApp(nodes: Map<string, NodeItem>, selfId: string | null): NodeAppInfo | undefined {
    if (selfId !== null) return nodes.get(selfId)?.app
    // Broker provenance is available even before the connection store knows selfId.
    for (const node of nodes.values()) {
        if (node.identityVerification === 'local') return node.app
    }
    return undefined
}

function NodeAppVersion({
    app,
    appUnreported
}: {
    app: NodeAppInfo | undefined
    appUnreported: boolean | undefined
}) {
    const selfId = useConnectionStore(state => state.selfId)
    const knownLatest = useNodesStore(state => localApp(state.nodes, selfId)?.latestVersion ?? null)
    const localVersion = useNodesStore(state => localApp(state.nodes, selfId)?.version ?? null)
    if (!app && !appUnreported) return null
    const text = VERSION_STATE_TEXT[appVersionState(app, knownLatest, localVersion)]

    return (
        <Text
            kind="body/regular/sm"
            className="text-subtle-color flex min-w-0 overflow-hidden"
            data-node-app-version=""
        >
            {app ? (
                <>
                    <span className="min-w-0 truncate">{app.version}</span>
                    {text && <span className="shrink-0 whitespace-pre">{` · ${text}`}</span>}
                </>
            ) : (
                <span className="min-w-0 whitespace-normal wrap-break-word">{text}</span>
            )}
        </Text>
    )
}

export default memo(NodeAppVersion)
