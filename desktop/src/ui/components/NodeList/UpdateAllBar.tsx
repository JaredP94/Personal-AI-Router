// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from 'react'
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

const SKIP_WORDS: Record<UpdateSkipReason, string> = {
    offline: 'it is offline',
    unverified: "it isn't verified",
    'unknown-version': 'its version is unknown',
    updating: 'it is already updating',
    'not-allowed': "it doesn't allow updates from paired computers"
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

function isOnVersion(node: NodeItem, run: UpdateRun): boolean {
    if (run.nodes.some(n => n.nodeId === node.id && n.state === 'updated')) return true
    const app = node.app
    return (
        app !== undefined &&
        app.updateStep !== 'installing' &&
        compareAppVersions(app.version, run.version) >= 0
    )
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
        return `${shortNodeName(run.nodes[0].name)} is on PAIR ${run.version}.`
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
    const [confirming, setConfirming] = useState(false)
    const plan = target ? updatePlan(nodes, target.selfId, target.version) : null
    const others = plan?.update.some(n => n.id !== target?.selfId) ?? false

    useEffect(() => {
        if (!others || busy) setConfirming(false)
    }, [others, busy])

    if (!supported) return null
    const sentence = run && !dismissed ? runSentence(run, nodes) : ''
    const includesSelf = plan?.update.some(n => n.id === target?.selfId) ?? false

    return (
        <Stack gap="2" className={others || startFailed || sentence ? 'min-w-0 pb-2' : 'min-w-0'}>
            {others && (
                <Flex justify="end">
                    <Button
                        size="small"
                        kind="secondary"
                        disabled={busy}
                        onClick={() => setConfirming(true)}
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
                <div aria-live="polite" className="min-w-0">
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
                        onClick={() => useUpdateRunStore.getState().dismiss()}
                    >
                        Dismiss
                    </Button>
                )}
            </Flex>
            {confirming && !busy && others && plan && target && (
                <ConfirmModal
                    open
                    onOpenChange={setConfirming}
                    title={`Update all computers to PAIR ${target.version}?`}
                    confirmLabel="Update"
                    onConfirm={() =>
                        void useUpdateRunStore.getState().start(
                            plan.update.map(n => n.id),
                            target.version
                        )
                    }
                    message={
                        <Stack gap="2" className="min-w-0 wrap-break-word">
                            <div>These computers are updated one at a time:</div>
                            <ul>
                                {plan.update.map(n => (
                                    <li key={n.id}>
                                        {shortNodeName(n.name)}
                                        {n.id === target.selfId ? ' (this Mac)' : ''}
                                    </li>
                                ))}
                            </ul>
                            {plan.skip.length > 0 && (
                                <>
                                    <div>Skipped:</div>
                                    <ul>
                                        {plan.skip.map(({ node, reason }) => (
                                            <li key={node.id}>
                                                {`${shortNodeName(node.name)}: ${SKIP_WORDS[reason]}`}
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
                    }
                />
            )}
        </Stack>
    )
}
