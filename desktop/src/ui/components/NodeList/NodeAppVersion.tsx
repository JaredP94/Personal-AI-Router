// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { Text } from '@nvidia/foundations-react-core'
import { memo } from 'react'
import type { NodeAppInfo } from '@/shared/types/app-info'
import { appVersionState, type AppVersionState } from '@/shared/utils/app-version-state'
import { useNodesStore } from '@/ui/stores/nodes.store'

const VERSION_STATE_TEXT: Record<AppVersionState, string> = {
    unknown: 'Unknown version, update manually',
    updating: 'Updating',
    failed: 'Update failed',
    available: 'Update available',
    unchecked: '',
    current: 'Up to date'
}

function NodeAppVersion({ app }: { app: NodeAppInfo | undefined }) {
    const knownLatest = useNodesStore(state => {
        // Broker provenance is available even before the connection store knows selfId.
        for (const node of state.nodes.values()) {
            if (node.identityVerification === 'local') return node.app?.latestVersion ?? null
        }
        return null
    })
    const text = VERSION_STATE_TEXT[appVersionState(app, knownLatest)]

    return (
        <Text kind="body/regular/sm" className="text-subtle-color flex min-w-0 overflow-hidden">
            {app ? (
                <>
                    <span className="min-w-0 truncate">{app.version}</span>
                    {text && <span className="shrink-0 whitespace-pre">{` · ${text}`}</span>}
                </>
            ) : (
                <span className="min-w-0 truncate">{text}</span>
            )}
        </Text>
    )
}

export default memo(NodeAppVersion)
