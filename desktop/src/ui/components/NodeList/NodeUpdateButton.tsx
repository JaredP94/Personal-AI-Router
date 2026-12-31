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
    const [selection, setSelection] = useState<{ id: string; version: string } | null>(null)
    const eligible =
        target !== null &&
        node.id !== target.selfId &&
        updatePlan([node], target.selfId, target.version).update.length === 1

    const open =
        selection !== null &&
        selection.id === node.id &&
        selection.version === target?.version &&
        eligible &&
        !busy

    useEffect(() => {
        if (!open) setSelection(null)
    }, [open])
    const name = shortNodeName(node.name)

    return (
        <>
            {eligible && target && (
                <div className="mt-1">
                    <Button
                        size="tiny"
                        kind="secondary"
                        aria-label={`Update ${name}`}
                        disabled={busy}
                        onClick={() => setSelection({ id: node.id, version: target.version })}
                    >
                        Update
                    </Button>
                </div>
            )}
            <ConfirmModal
                open={open}
                onOpenChange={next => {
                    if (!next) setSelection(null)
                }}
                title={selection ? `Update ${name} to PAIR ${selection.version}?` : ''}
                message="PAIR and its engines stop on that computer during its restart. It waits for its running jobs first."
                confirmLabel="Update"
                onConfirm={() => {
                    if (open && selection) {
                        void useUpdateRunStore.getState().start([selection.id], selection.version)
                    }
                }}
            />
        </>
    )
}
