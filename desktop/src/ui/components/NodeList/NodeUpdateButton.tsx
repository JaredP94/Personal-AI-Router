// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useLayoutEffect, useRef, useState } from 'react'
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
    const controlRef = useRef<HTMLDivElement>(null)
    const focusAfterConfirm = useRef(false)
    const eligible =
        target !== null &&
        node.id !== target.selfId &&
        updatePlan([node], target.selfId, target.version, target.canInstallHere).update.length === 1

    const open =
        selection !== null &&
        selection.id === node.id &&
        selection.version === target?.version &&
        eligible &&
        !busy

    useEffect(() => {
        if (!open) setSelection(null)
    }, [open])
    // The dialog closes before this effect, but its trigger is now disabled.
    useLayoutEffect(() => {
        if (open || !focusAfterConfirm.current) return
        focusAfterConfirm.current = false
        controlRef.current?.focus()
    }, [open])
    const name = shortNodeName(node.name)

    return (
        <>
            <div ref={controlRef} tabIndex={-1} className={eligible ? 'mt-1' : undefined}>
                {eligible && target && (
                    <Button
                        size="tiny"
                        kind="secondary"
                        aria-label={`Update ${name}`}
                        disabled={busy}
                        onClick={() => setSelection({ id: node.id, version: target.version })}
                    >
                        Update
                    </Button>
                )}
            </div>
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
                        focusAfterConfirm.current = true
                        void useUpdateRunStore.getState().start([selection.id], selection.version)
                    }
                }}
            />
        </>
    )
}
