// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { Button, Flex, Stack, Text } from '@nvidia/foundations-react-core'
import type { NodeItem } from '@/shared/types/nodes'
import type { UpdateRun } from '@/shared/types/update-run'
import { compareAppVersions } from '@/shared/utils/app-version-state'
import { isPairPeer } from '@/shared/utils/node-record-key'
import { updatePlan, type UpdateSkipReason } from '@/shared/utils/update-plan'
import { ConfirmModal } from '@/ui/components/ConfirmModal'
import { InlineErrorBanner } from '@/ui/components/InlineErrorBanner'
import { useOverviewNodes } from '@/ui/hooks/useOverviewNodes'
import { useUpdateBusy, useUpdateTarget } from '@/ui/hooks/useUpdateControls'
import { useUpdateRunStore } from '@/ui/stores/update-run.store'
import { shortNodeName } from '@/ui/utils/short-node-name'

type SkipReason = UpdateSkipReason | 'unpaired' | 'dropped'

const SKIP_WORDS: Record<SkipReason, string> = {
    offline: 'it is offline',
    unverified: "it isn't verified",
    'unknown-version': 'its version is unknown',
    updating: 'it is already updating',
    'not-allowed': "it doesn't allow updates from paired computers",
    'outside-applications': 'move PAIR to the Applications folder to update it here',
    unpaired: 'it is no longer paired',
    dropped: 'its status changed. Close this and try again to include it.'
}

type Plan = ReturnType<typeof updatePlan>

interface Selection {
    version: string
    selfId: string
    plan: Plan
    dropped: ReadonlySet<string>
}

function selectionPlan(selection: Selection, live: Plan, nodes: NodeItem[]) {
    const original = new Map(selection.plan.update.map(node => [node.id, node]))
    const eligible = new Set(live.update.map(node => node.id))
    const originallySkipped = new Set(selection.plan.skip.map(({ node }) => node.id))
    const skip: { node: NodeItem; reason: SkipReason }[] = live.skip.filter(
        ({ node }) => original.has(node.id) || originallySkipped.has(node.id)
    )
    for (const { node } of selection.plan.skip) {
        if (eligible.has(node.id)) skip.push({ node, reason: 'dropped' })
    }
    // A node absent from both live lists is current if still listed, unpaired if gone.
    const visible = new Set(nodes.map(node => node.id))
    const droppedNow: string[] = []
    for (const node of original.values()) {
        if (eligible.has(node.id)) {
            if (selection.dropped.has(node.id)) skip.push({ node, reason: 'dropped' })
        } else {
            if (!selection.dropped.has(node.id)) droppedNow.push(node.id)
            if (!visible.has(node.id)) skip.push({ node, reason: 'unpaired' })
        }
    }
    const update = live.update.filter(
        node => original.has(node.id) && !selection.dropped.has(node.id)
    )
    return { update, skip, droppedNow }
}

// A Map, so a reason like "constructor" from another computer finds nothing.
const FAILURE_WORDS = new Map([
    ['disabled', "it doesn't allow updates from paired computers"],
    ['not-latest', 'it sees a different latest version'],
    ['undone-before', 'this version was undone there before'],
    ['updating', 'it is already updating'],
    ['unsupported', "it can't update itself"],
    ['check-failed', "it couldn't check GitHub"],
    ['unavailable', "it didn't answer"],
    ['busy', 'it was still busy after 30 minutes'],
    ['stopped', 'the update was stopped there'],
    ['offline', 'it is offline'],
    ['timed-out', 'it took too long'],
    ['unpaired', 'it is no longer paired'],
    ['undone', "the new version didn't start properly and was undone"]
])

function contradictsUpdate(node: NodeItem, version: string): boolean {
    const app = node.app
    return (
        node.status !== 'offline' &&
        app !== undefined &&
        (app.updateStep === 'installing' ||
            app.updateStep === 'failed' ||
            compareAppVersions(app.version, version) < 0)
    )
}

function isOnVersion(node: NodeItem, run: UpdateRun): boolean {
    if (contradictsUpdate(node, run.version)) return false
    if (run.nodes.some(n => n.nodeId === node.id && n.state === 'updated')) return true
    return node.status !== 'offline' && node.app !== undefined
}

function runSentence(run: UpdateRun, nodes: NodeItem[]): string {
    if (!run.finished) {
        let index = run.nodes.findIndex(n => n.state === 'asking' || n.state === 'updating')
        if (index < 0) index = run.nodes.findIndex(n => n.state === 'pending')
        if (index < 0) index = run.nodes.length - 1
        const name = shortNodeName(run.nodes[index].name)
        return `Updating ${index + 1} of ${run.nodes.length}: ${name}`
    }

    const failed = run.nodes.find(n => n.state === 'failed')
    if (failed || run.nodes.some(n => n.state !== 'updated')) {
        const stopped = failed
            ? `Stopped at ${shortNodeName(failed.name)}: ${FAILURE_WORDS.get(failed.reason) ?? 'the update failed'}.`
            : 'The update stopped.'
        const left = run.nodes.filter(n => n.state === 'not-started')
        if (left.length === 0) return stopped
        return `${stopped} Not updated: ${left.map(n => shortNodeName(n.name)).join(', ')}.`
    }

    if (run.nodes.length === 1) {
        const updated = run.nodes[0]
        const name = shortNodeName(updated.name)
        if (nodes.some(n => n.id === updated.nodeId && contradictsUpdate(n, run.version)))
            return `Updated ${name} to PAIR ${run.version}.`
        return `${name} is on PAIR ${run.version}.`
    }
    if (nodes.filter(isPairPeer).every(n => isOnVersion(n, run))) {
        return `All computers are on PAIR ${run.version}.`
    }
    return `Updated ${run.nodes.length} computers to PAIR ${run.version}.`
}

export default function UpdateAllBar() {
    const supported = useUpdateRunStore(state => state.supported)
    const run = useUpdateRunStore(state => state.run)
    const startFailed = useUpdateRunStore(state => state.startFailed)
    const dismissed = useUpdateRunStore(
        state => state.run !== null && state.run.id === state.dismissedRunId
    )
    const nodes = useOverviewNodes()
    const target = useUpdateTarget()
    const busy = useUpdateBusy()
    const [selection, setSelection] = useState<Selection | null>(null)
    const barRef = useRef<HTMLDivElement>(null)
    const focusAfterConfirm = useRef(false)
    const plan = target
        ? updatePlan(nodes, target.selfId, target.version, target.canInstallHere)
        : null
    const others = plan?.update.some(n => n.id !== target?.selfId) ?? false
    const proposed =
        selection &&
        plan &&
        selection.version === target?.version &&
        selection.selfId === target.selfId
            ? selectionPlan(selection, plan, nodes)
            : null
    const open = !busy && (proposed?.update.some(n => n.id !== selection?.selfId) ?? false)

    useEffect(() => {
        if (!selection) return
        if (!open) setSelection(null)
        else if (proposed?.droppedNow.length) {
            setSelection({
                ...selection,
                dropped: new Set([...selection.dropped, ...proposed.droppedNow])
            })
        }
    }, [open, proposed, selection])

    // The dialog closes before this effect, but its trigger is now disabled.
    useLayoutEffect(() => {
        if (open || !focusAfterConfirm.current) return
        focusAfterConfirm.current = false
        barRef.current?.focus()
    }, [open])

    if (!supported) return null
    const sentence = run && !dismissed ? runSentence(run, nodes) : ''
    const includesSelf = proposed?.update.some(n => n.id === selection?.selfId) ?? false
    const hasContent = others || startFailed || Boolean(sentence)
    // The scroll column ends at 100% + 45px - 30px margin - 30px padding.

    return (
        <Stack
            ref={barRef}
            tabIndex={-1}
            gap="2"
            className={hasContent ? 'min-w-0 pt-2 pb-2 pr-[15px]' : 'min-w-0'}
        >
            {others && (
                <Flex justify="end">
                    <Button
                        size="small"
                        kind="secondary"
                        disabled={busy}
                        onClick={() => {
                            if (target && plan)
                                setSelection({ ...target, plan, dropped: new Set() })
                        }}
                    >
                        Update all
                    </Button>
                </Flex>
            )}
            {startFailed && (
                <InlineErrorBanner
                    message="PAIR couldn't start the update."
                    onClose={() => useUpdateRunStore.getState().clearStartError()}
                />
            )}
            <Flex gap="2" align="center" className="min-w-0">
                <div aria-live="polite" className="min-w-0 grow">
                    {sentence && (
                        <Text kind="body/regular/sm" className="wrap-break-word">
                            {sentence}
                        </Text>
                    )}
                </div>
                {sentence && run?.finished && (
                    <Button
                        size="tiny"
                        kind="tertiary"
                        onClick={() => {
                            barRef.current?.focus()
                            useUpdateRunStore.getState().dismiss()
                        }}
                    >
                        Dismiss
                    </Button>
                )}
            </Flex>
            <ConfirmModal
                open={open}
                onOpenChange={next => {
                    if (!next) setSelection(null)
                }}
                title={selection ? `Update all computers to PAIR ${selection.version}?` : ''}
                confirmLabel="Update"
                onConfirm={() => {
                    if (open && proposed && selection) {
                        focusAfterConfirm.current = true
                        void useUpdateRunStore.getState().start(
                            proposed.update.map(n => n.id),
                            selection.version
                        )
                    }
                }}
                message={
                    proposed && (
                        <Stack gap="2" className="min-w-0 wrap-break-word">
                            <div>These computers are updated one at a time:</div>
                            <ul>
                                {proposed.update.map(n => (
                                    <li key={n.id}>
                                        {shortNodeName(n.name)}
                                        {n.id === selection?.selfId ? ' (this Mac)' : ''}
                                    </li>
                                ))}
                            </ul>
                            {proposed.skip.length > 0 && (
                                <>
                                    <div>Skipped:</div>
                                    <ul>
                                        {proposed.skip.map(({ node, reason }) => (
                                            <li key={node.id}>
                                                {shortNodeName(node.name)}
                                                {node.id === selection?.selfId ? ' (this Mac)' : ''}
                                                {`: ${SKIP_WORDS[reason]}`}
                                            </li>
                                        ))}
                                    </ul>
                                </>
                            )}
                            <div>
                                PAIR and its engines stop on each computer during its restart. Each
                                one waits for its running jobs first.
                            </div>
                            {includesSelf && (
                                <div>This Mac goes last, and PAIR will restart here.</div>
                            )}
                        </Stack>
                    )
                }
            />
        </Stack>
    )
}
