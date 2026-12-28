// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from 'vitest'
import type { AvailableNode } from '@/shared/types/cluster'
import type { EngineStatePatch } from '@/shared/types/engine-api'
import type { EngineModels, EngineStatusData } from '@/shared/types/engines'
import { useDiscoveredNodesStore } from '@/ui/stores/discovered-nodes.store'
import { useEngineModelsStore } from '@/ui/stores/engine-models.store'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'

function statusFixture(overrides: Partial<EngineStatusData> = {}): EngineStatusData {
    return {
        nodeId: 'node-1',
        engineType: 'ollama',
        processStatus: 'running',
        enginePort: 11434,
        proxyPort: 11434,
        capabilities: {
            listModels: true,
            pullModel: true,
            deleteModel: true,
            deleteRestartsEngine: false,
            setPort: true,
            install: true,
            uninstall: true
        },
        ...overrides
    }
}

function modelsFixture(overrides: Partial<EngineModels> = {}): EngineModels {
    return {
        nodeId: 'node-1',
        engineType: 'ollama',
        models: [
            {
                name: 'llama3.2:latest',
                size: 1024,
                downloaded: true,
                status: 'loaded',
                parameterSize: '3B',
                quantization: 'Q4_K_M',
                family: 'llama',
                digest: 'abc123',
                sizeVram: 1024,
                expiresAt: null,
                expiry: '1m',
                capabilities: ['completion', 'tools']
            }
        ],
        ...overrides
    }
}

function availableNodeFixture(overrides: Partial<AvailableNode> = {}): AvailableNode {
    return {
        id: 'node-1',
        hostUuid: 'node-1',
        peerRecordId: 'proof:node-1',
        identityVerification: 'local',
        name: 'host-1',
        ipAddress: '127.0.0.1',
        ipAddresses: ['127.0.0.1'],
        port: 14318,
        lastSeen: 1000,
        trusted: true,
        clustered: false,
        ...overrides
    }
}

describe('renderer store equality guards', () => {
    afterEach(() => {
        useEngineStatusStore.getState().cleanup()
        useEngineModelsStore.getState().cleanup()
        useDiscoveredNodesStore.getState().cleanup()
        vi.unstubAllGlobals()
    })

    it('keeps identical engine status patches from creating new store references', async () => {
        let onStateChanged: (patch: EngineStatePatch) => void = () => {}
        vi.stubGlobal('window', {
            pairApi: {
                engines: {
                    onStateChanged: (cb: (patch: EngineStatePatch) => void) => {
                        onStateChanged = cb
                        return () => {}
                    }
                },
                nodes: {
                    onRemove: () => () => {}
                }
            }
        })

        const initialStatus = statusFixture()
        await useEngineStatusStore.getState().initialize({
            statuses: [initialStatus],
            models: [],
            activeProgress: []
        })
        const before = useEngineStatusStore.getState().statusByNode

        onStateChanged({
            nodeId: 'node-1',
            engineType: 'ollama',
            status: statusFixture()
        })
        expect(Object.is(before, useEngineStatusStore.getState().statusByNode)).toBe(true)

        onStateChanged({
            nodeId: 'node-1',
            engineType: 'ollama',
            status: statusFixture({ processStatus: 'stopped' })
        })
        expect(Object.is(before, useEngineStatusStore.getState().statusByNode)).toBe(false)
        expect(useEngineStatusStore.getState().getStatus('node-1', 'ollama').processStatus).toBe(
            'stopped'
        )
        const stopped = useEngineStatusStore.getState().statusByNode
        onStateChanged({
            nodeId: 'node-1',
            engineType: 'ollama',
            status: statusFixture({
                processStatus: 'stopped',
                blocked: true,
                blockReason: 'Use Repair.',
                recoveryAction: 'repair'
            })
        })
        expect(useEngineStatusStore.getState().statusByNode).not.toBe(stopped)
        expect(useEngineStatusStore.getState().getStatus('node-1', 'ollama')).toMatchObject({
            blocked: true,
            blockReason: 'Use Repair.',
            recoveryAction: 'repair'
        })
    })

    it('keeps identical engine model patches from creating new store references', async () => {
        let onStateChanged: (patch: EngineStatePatch) => void = () => {}
        vi.stubGlobal('window', {
            pairApi: {
                engines: {
                    onStateChanged: (cb: (patch: EngineStatePatch) => void) => {
                        onStateChanged = cb
                        return () => {}
                    }
                },
                nodes: {
                    onRemove: () => () => {}
                }
            }
        })

        const initialModels = modelsFixture()
        await useEngineModelsStore.getState().initialize({
            statuses: [],
            models: [initialModels],
            activeProgress: []
        })
        const before = useEngineModelsStore.getState().models

        onStateChanged({
            nodeId: 'node-1',
            engineType: 'ollama',
            models: modelsFixture()
        })
        expect(Object.is(before, useEngineModelsStore.getState().models)).toBe(true)

        onStateChanged({
            nodeId: 'node-1',
            engineType: 'ollama',
            models: modelsFixture({
                models: [{ ...initialModels.models[0], status: 'idle' }]
            })
        })
        expect(Object.is(before, useEngineModelsStore.getState().models)).toBe(false)
        expect(useEngineModelsStore.getState().getModels('node-1', 'ollama').models[0].status).toBe(
            'idle'
        )
    })

    it('keeps identical discovery node lists from creating new store references', async () => {
        let onNodesChanged: (nodes: AvailableNode[]) => void = () => {}
        vi.stubGlobal('window', {
            pairApi: {
                discovery: {
                    getNodes: async () => [availableNodeFixture()],
                    onNodesChanged: (cb: (nodes: AvailableNode[]) => void) => {
                        onNodesChanged = cb
                        return () => {}
                    }
                }
            }
        })

        await useDiscoveredNodesStore.getState().initialize()
        const before = useDiscoveredNodesStore.getState().nodes

        onNodesChanged([availableNodeFixture()])
        expect(Object.is(before, useDiscoveredNodesStore.getState().nodes)).toBe(true)

        onNodesChanged([availableNodeFixture({ name: 'host-renamed' })])
        expect(Object.is(before, useDiscoveredNodesStore.getState().nodes)).toBe(false)
        expect(useDiscoveredNodesStore.getState().nodes[0].name).toBe('host-renamed')
    })
})
