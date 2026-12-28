// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Button, Divider, Stack, Text } from '@nvidia/foundations-react-core'
import type { BackendInfo } from '@/ui/types/engine-info'
import type { EngineProcessStatus } from '@/shared/types/engines'
import getErrorString from '@/shared/utils/get-error-string'
import { noEngineCapabilities } from '@/shared/utils/engines'
import { engineProgressKey } from '@/shared/utils/engine-progress'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { useEngineModelsStore } from '@/ui/stores/engine-models.store'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'
import { useNodesStore } from '@/ui/stores/nodes.store'
import { useEngineProgressStore } from '@/ui/stores/engine-progress.store'
import { usePendingActionsStore } from '@/ui/stores/pending-actions.store'
import type { EngineCommandType } from '@/shared/types/engine-api'

import { ConfirmModal } from '@/ui/components/ConfirmModal'
import { ModelSection } from '@/ui/components/ModelManager/ModelSection'
import { BackendHeader } from './BackendHeader'
import { BackendFooter } from './BackendFooter'
import { EngineSettingsSection } from './EngineSettingsSection'

/**
 * The transitional status to display while an optimistic lifecycle command is
 * in flight but the backend has not yet acknowledged it. Feeding this synthetic
 * status through `displayBackend` makes every existing gate (`isTransitioning`,
 * `controlsDisabled`, the header spinner + label, `canShowAccordions`) reflect
 * the pending action with no other changes. It is only ever shown in the gap
 * between the click and the first real push (the entry clears the moment the
 * backend reports a status that differs from the captured baseline).
 */
function syntheticPendingStatus(
    action: EngineCommandType,
    current: EngineProcessStatus
): EngineProcessStatus | null {
    switch (action) {
        case 'install':
            return 'installing'
        case 'uninstall':
            return 'uninstalling'
        case 'toggle':
            return current === 'running' ? 'stopping' : 'starting'
        default:
            return null
    }
}

export function BackendRow({
    backend,
    nodeId,
    statusKnown
}: {
    backend: BackendInfo
    nodeId: string
    /** False when the service never reported this node/engine pair (placeholder status). */
    statusKnown: boolean
}) {
    const [expanded, setExpanded] = useState(false)
    const [confirmUninstall, setConfirmUninstall] = useState(false)
    const [confirmRepair, setConfirmRepair] = useState(false)
    const [repairing, setRepairing] = useState(false)
    const [repairReceipt, setRepairReceipt] = useState<{ message: string }>()
    const previousReceipt = useRef(repairReceipt)
    const receiptRevision = useRef(0)
    useEffect(() => {
        // Keep a newly settled receipt even if Repair itself changed the status.
        // A status change with the same receipt means the receipt has gone stale.
        if (repairReceipt && repairReceipt === previousReceipt.current) {
            setRepairReceipt(undefined)
        }
        previousReceipt.current = repairReceipt
    }, [backend.processStatus, backend.recoveryAction, repairReceipt])
    const reported =
        useEngineStatusStore(
            state => state.statusByNode.get(nodeId)?.get(backend.type)?.capabilities
        ) ?? noEngineCapabilities()
    const installProgress = useEngineProgressStore(s => {
        const installKey = engineProgressKey({
            nodeId,
            engineType: backend.type,
            operation: 'install'
        })
        const uninstallKey = engineProgressKey({
            nodeId,
            engineType: backend.type,
            operation: 'uninstall'
        })
        const ip = s.progress.get(installKey)
        const up = s.progress.get(uninstallKey)
        if (ip !== undefined && ip.status !== 'idle') return ip
        if (up !== undefined && up.status !== 'idle') return up
        return undefined
    })
    const lifecyclePending = usePendingActionsStore(s =>
        s.getLifecyclePending(nodeId, backend.type)
    )

    const displayBackend = useMemo((): BackendInfo => {
        // While an optimistic lifecycle command is in flight, show its
        // transitional status so the header spins immediately. Real transition
        // pushes clear the pending entry, at which point backend truth wins.
        const synthetic = lifecyclePending
            ? syntheticPendingStatus(lifecyclePending, backend.processStatus)
            : null
        const base: BackendInfo =
            synthetic && synthetic !== backend.processStatus
                ? { ...backend, processStatus: synthetic }
                : backend
        if (installProgress) {
            return {
                ...base,
                installProgress: {
                    status: installProgress.status,
                    percent: installProgress.percent
                }
            }
        }
        return base
    }, [installProgress, backend, lifecyclePending])

    const selfId = useConnectionStore(state => state.selfId)
    const isLocalNode = nodeId === selfId

    // Remote peers may not have polled engine facts yet; refresh status when the
    // accordion opens so LM Studio and other engines are not stuck as Unavailable.
    useEffect(() => {
        if (!isLocalNode && nodeId) {
            void useEngineStatusStore.getState().initialize()
            void useEngineModelsStore.getState().initialize()
        }
    }, [isLocalNode, nodeId])

    // The modular backend reports engine status via remote-get-installed and
    // proxy discovery; refresh engine stores when viewing a remote node so
    // LM Studio and other engines are not stuck as Unavailable before facts arrive.
    const isUnavailable = !statusKnown && !isLocalNode

    const isTransitioning = useMemo(() => {
        if (isUnavailable) return false
        return (
            displayBackend.processStatus === 'installing' ||
            displayBackend.processStatus === 'uninstalling' ||
            displayBackend.processStatus === 'starting' ||
            displayBackend.processStatus === 'stopping' ||
            displayBackend.processStatus === 'initializing'
        )
    }, [displayBackend.processStatus, isUnavailable])

    const canShowAccordions = useMemo(() => {
        if (isUnavailable) return false
        return (
            displayBackend.processStatus !== 'installing' &&
            displayBackend.processStatus !== 'uninstalling' &&
            displayBackend.processStatus !== 'not-installed' &&
            displayBackend.processStatus !== 'initializing'
        )
    }, [displayBackend.processStatus, isUnavailable])

    const nodeOs = useNodesStore(state => state.nodes.get(nodeId)?.os)
    const targetOs = nodeOs ?? window.windowApi.platform

    const clearRepairReceipt = useCallback(() => {
        receiptRevision.current++
        setRepairReceipt(undefined)
    }, [])

    const handleToggle = useCallback(() => {
        clearRepairReceipt()
        window.pairApi.engines.toggle(backend.type, nodeId)
    }, [backend.type, nodeId, clearRepairReceipt])

    const handleInstall = useCallback(() => {
        clearRepairReceipt()
        window.pairApi.engines.install(backend.type, nodeId)
    }, [backend.type, nodeId, clearRepairReceipt])

    const canRepair = isLocalNode && displayBackend.recoveryAction === 'repair'
    useEffect(() => {
        if (!canRepair) setConfirmRepair(false)
    }, [canRepair])

    const handleRepair = async () => {
        if (!canRepair || repairing) return
        setRepairing(true)
        clearRepairReceipt()
        const revision = receiptRevision.current
        try {
            const reply = await window.pairApi.engines.repair(backend.type)
            if (revision === receiptRevision.current) setRepairReceipt({ message: reply.message })
        } catch (err) {
            if (revision === receiptRevision.current)
                setRepairReceipt({ message: getErrorString(err) })
        } finally {
            setRepairing(false)
        }
    }

    const handleUninstall = useCallback(() => {
        clearRepairReceipt()
        window.pairApi.engines.uninstall(backend.type, nodeId)
    }, [backend.type, nodeId, clearRepairReceipt])

    const requestUninstall = useCallback(() => {
        setConfirmUninstall(true)
    }, [])

    const handleExpand = useCallback(() => {
        if (isUnavailable) return
        setExpanded(prev => !prev)
    }, [isUnavailable])

    // Lifecycle and model actions use the owning peer's reported flags;
    // uninstall remains local-only.
    const controlsDisabled = isTransitioning

    const content = expanded ? (
        <Stack gap="4" className="max-w-full overflow-hidden pt-4">
            {canShowAccordions && (
                <ModelSection backend={displayBackend} nodeId={nodeId} disabled={isTransitioning} />
            )}

            {canShowAccordions && (
                <EngineSettingsSection
                    nodeId={nodeId}
                    engineType={backend.type}
                    disabled={isTransitioning}
                />
            )}

            <BackendFooter
                backend={displayBackend}
                targetOs={targetOs}
                showUninstall={isLocalNode && reported.uninstall}
                disabled={controlsDisabled}
                onUninstall={requestUninstall}
            />
        </Stack>
    ) : null

    return (
        <>
            <div className="pair-paper w-full p-4">
                <Stack gap="0" className="max-w-full min-w-0">
                    <BackendHeader
                        backend={displayBackend}
                        isTransitioning={isTransitioning}
                        isUnavailable={isUnavailable}
                        disabled={controlsDisabled}
                        onToggle={handleToggle}
                        onExpand={handleExpand}
                        expanded={expanded}
                        isLocalNode={isLocalNode}
                        targetOs={targetOs}
                        canInstall={reported.install}
                        onInstall={handleInstall}
                    />
                    {!isUnavailable && displayBackend.blocked && displayBackend.blockReason && (
                        <Text kind="body/regular/sm" className="mt-2">
                            {displayBackend.blockReason}
                        </Text>
                    )}
                    {canRepair && (
                        <Button
                            className="mt-2 self-start"
                            kind="secondary"
                            size="small"
                            disabled={repairing || isTransitioning}
                            onClick={() => setConfirmRepair(true)}
                        >
                            Repair
                        </Button>
                    )}
                    {repairReceipt?.message && (
                        <Text kind="body/regular/sm" role="status" className="mt-2">
                            {repairReceipt.message}
                        </Text>
                    )}
                    {backend.type === 'llamacpp' && (
                        <Text kind="body/regular/sm">
                            macOS arm64 only. Not notarized, like PAIR itself. Catalog models are
                            single-file Q4_K_M GGUF.
                        </Text>
                    )}
                    {expanded && <Divider />}
                    {content}
                </Stack>
            </div>

            <ConfirmModal
                open={confirmRepair && canRepair}
                onOpenChange={setConfirmRepair}
                title={`Repair ${backend.displayName}?`}
                message="Repair clears the interrupted-change block and saves this engine as off, so it will not auto-start. It does not start or stop any engine. You may need to restart the computer."
                confirmLabel="Repair"
                onConfirm={handleRepair}
            />

            <ConfirmModal
                open={confirmUninstall}
                onOpenChange={setConfirmUninstall}
                title="Uninstall"
                message={`Are you sure you want to uninstall ${backend.displayName}?`}
                confirmLabel="Uninstall"
                confirmColor="danger"
                onConfirm={handleUninstall}
            />
        </>
    )
}
