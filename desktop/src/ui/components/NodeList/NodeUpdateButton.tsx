// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from 'react'
import { Button } from '@nvidia/foundations-react-core'
import type { NodeItem } from '@/shared/types/nodes'
import { updatePlan } from '@/shared/utils/update-plan'
import { ConfirmModal } from '@/ui/components/ConfirmModal'
import { useUpdateRunStore } from '@/ui/stores/update-run.store'
import { useUpdateBusy, useUpdateTarget } from '@/ui/hooks/useUpdateControls'
import { shortNodeName } from '@/ui/utils/short-node-name'

export default function NodeUpdateButton({ node }: { node: NodeItem }) {
    const target = useUpdateTarget()
    const busy = useUpdateBusy()
    const [confirming, setConfirming] = useState(false)
    const eligible =
        target !== null &&
        node.id !== target.selfId &&
        updatePlan([node], target.selfId, target.version).update.length === 1

    useEffect(() => {
        if (!eligible || busy) setConfirming(false)
    }, [eligible, busy])

    if (!target || !eligible) return null
    const name = shortNodeName(node.name)

    return (
        <div className="mt-1">
            <Button
                size="tiny"
                kind="secondary"
                aria-label={`Update ${node.name}`}
                disabled={busy}
                onClick={() => setConfirming(true)}
            >
                Update
            </Button>
            {confirming && !busy && (
                <ConfirmModal
                    open
                    onOpenChange={setConfirming}
                    title={`Update ${name} to PAIR ${target.version}?`}
                    message="PAIR and its engines stop on that computer during its restart. It waits for its running jobs first."
                    confirmLabel="Update"
                    onConfirm={() =>
                        void useUpdateRunStore.getState().start([node.id], target.version)
                    }
                />
            )}
        </div>
    )
}
