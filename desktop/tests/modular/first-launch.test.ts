// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { describe, expect, it, vi } from 'vitest'
import type { NodeItem } from '@/shared/types/nodes'
import type { EngineProcessStatus, EngineStatusData, EngineType } from '@/shared/types/engines'
import { noEngineCapabilities } from '@/shared/utils/engines'
import { WelcomeModal } from '@/ui/components/Welcome/WelcomeModal'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'
import { buildOverviewNodes } from '@/ui/utils/overview-nodes'
import {
    areWelcomeEnginesInstalled,
    getWelcomeInstallOutcome,
    hasWelcomeEngineStatuses,
    isWelcomeEngineInstallable
} from '@/ui/utils/welcome-install'
import { completeFirstRun, isFirstRun, loadUiConfig } from '@/electron/config/ui-config'
import { initPlatform } from '@/electron/globals'
import { assertIsolated } from '../fixtures/isolation'

function engineStatus(
    engineType: EngineType,
    processStatus: EngineProcessStatus
): EngineStatusData {
    return {
        engineType,
        nodeId: 'self',
        processStatus,
        capabilities: noEngineCapabilities(),
        enginePort: null,
        proxyPort: null
    }
}

describe('first launch', () => {
    it('never treats an unknown or existing engine as an install target', () => {
        expect(isWelcomeEngineInstallable(undefined)).toBe(false)
        expect(isWelcomeEngineInstallable(engineStatus('ollama', 'running'))).toBe(false)
        expect(isWelcomeEngineInstallable(engineStatus('ollama', 'stopped'))).toBe(false)
        expect(isWelcomeEngineInstallable(engineStatus('ollama', 'not-installed'))).toBe(true)
    })

    it('offers Welcome installation on a blocked engine only for reinstall recovery', () => {
        const status = { ...engineStatus('ollama', 'not-installed'), blocked: true }
        expect(isWelcomeEngineInstallable({ ...status, recoveryAction: 'repair' })).toBe(false)
        expect(isWelcomeEngineInstallable({ ...status, recoveryAction: 'reinstall' })).toBe(true)
    })

    it('shows why a blocked Welcome engine is off without showing install progress for it', async () => {
        const blockReason = 'Use Repair before installing again.'
        const local = new Map<EngineType, EngineStatusData>([
            [
                'ollama',
                {
                    ...engineStatus('ollama', 'not-installed'),
                    blocked: true,
                    recoveryAction: 'repair',
                    blockReason
                }
            ],
            [
                'lm-studio',
                {
                    ...engineStatus('lm-studio', 'not-installed'),
                    blocked: true,
                    recoveryAction: 'reinstall'
                }
            ]
        ])
        const priorStatuses = useEngineStatusStore.getState().statusByNode
        useEngineStatusStore.setState({ statusByNode: new Map([['self', local]]) })
        const install = vi.fn()
        vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
        vi.stubGlobal('windowApi', { platform: 'Linux' })
        vi.stubGlobal('pairApi', { engines: { install } })
        HTMLDialogElement.prototype.showModal = function showModal() {
            this.open = true
        }
        HTMLDialogElement.prototype.close = function close() {
            this.open = false
        }
        const container = document.createElement('div')
        document.body.appendChild(container)
        const root = createRoot(container)
        const click = async (label: string) => {
            const button = Array.from(document.querySelectorAll('button')).find(
                b => b.textContent === label
            )
            expect(button).toBeDefined()
            await act(async () => button?.click())
        }
        try {
            await act(async () =>
                root.render(
                    createElement(WelcomeModal, {
                        open: true,
                        selfId: 'self',
                        onOpenChange: vi.fn()
                    })
                )
            )
            await click('Next')
            const blocked = document.querySelector<HTMLInputElement>(
                'input[role="switch"][aria-label="Install Ollama"]'
            )
            const reinstall = document.querySelector<HTMLInputElement>(
                'input[role="switch"][aria-label="Install LM Studio"]'
            )
            expect(blocked?.checked).toBe(false)
            expect(blocked?.disabled).toBe(true)
            expect(document.body.textContent).toContain(blockReason)
            expect(reinstall?.checked).toBe(true)
            expect(reinstall?.disabled).toBe(false)

            await click('Install')
            expect(install.mock.calls).toEqual([['lm-studio', 'self']])
            expect(document.querySelectorAll('.spinner-element')).toHaveLength(1)
        } finally {
            await act(async () => root.unmount())
            container.remove()
            vi.unstubAllGlobals()
            useEngineStatusStore.setState({ statusByNode: priorStatuses })
        }
    })

    it('waits for every local welcome-engine status before onboarding', () => {
        const local = new Map<EngineType, unknown>()
        const statuses = new Map<string, ReadonlyMap<EngineType, unknown>>([['self', local]])
        const candidates: EngineType[] = ['ollama', 'lm-studio']

        expect(hasWelcomeEngineStatuses(statuses, 'self', candidates)).toBe(false)
        local.set('ollama', {})
        expect(hasWelcomeEngineStatuses(statuses, 'self', candidates)).toBe(false)
        local.set('lm-studio', {})
        expect(hasWelcomeEngineStatuses(statuses, 'self', candidates)).toBe(true)
    })

    it('only treats a complete authoritative snapshot as all engines installed', () => {
        const local = new Map<EngineType, EngineStatusData>()
        const statuses = new Map<string, ReadonlyMap<EngineType, EngineStatusData>>([
            ['self', local]
        ])
        const candidates: EngineType[] = ['ollama', 'lm-studio']

        expect(areWelcomeEnginesInstalled(statuses, 'self', candidates)).toBe(false)
        local.set('ollama', engineStatus('ollama', 'running'))
        expect(areWelcomeEnginesInstalled(statuses, 'self', candidates)).toBe(false)
        local.set('lm-studio', engineStatus('lm-studio', 'stopped'))
        expect(areWelcomeEnginesInstalled(statuses, 'self', candidates)).toBe(true)
        local.set('lm-studio', engineStatus('lm-studio', 'not-installed'))
        expect(areWelcomeEnginesInstalled(statuses, 'self', candidates)).toBe(false)
    })

    it('persists first-run completion only after onboarding finishes', () => {
        // Guard against a developer-set PAIR_USER_DATA: this test writes real
        // UI config + first-run state, so it must resolve to a tmpdir.
        assertIsolated()
        const userData = process.env.PAIR_USER_DATA ?? ''
        initPlatform({
            getUserData: () => userData,
            getTemp: () => userData,
            getResourcesPath: () => process.cwd(),
            getAppName: () => 'Personal AI Router'
        })
        loadUiConfig()
        expect(isFirstRun()).toBe(true)
        expect(isFirstRun()).toBe(true)

        completeFirstRun()
        loadUiConfig()
        expect(isFirstRun()).toBe(false)
    })

    it('keeps onboarding open until every selected engine is installed', () => {
        const started = new Set<EngineType>(['ollama', 'lm-studio'])

        expect(
            getWelcomeInstallOutcome(
                [
                    { engineType: 'ollama', status: 'stopped' },
                    { engineType: 'lm-studio', status: 'installing' }
                ],
                started
            )
        ).toBe('pending')
        expect(
            getWelcomeInstallOutcome(
                [
                    { engineType: 'ollama', status: 'running' },
                    { engineType: 'lm-studio', status: 'stopped' }
                ],
                started
            )
        ).toBe('complete')
    })

    it('allows retry when an installation returns to not-installed', () => {
        expect(
            getWelcomeInstallOutcome(
                [{ engineType: 'lm-studio', status: 'not-installed' }],
                new Set<EngineType>(['lm-studio'])
            )
        ).toBe('failed')
        expect(
            getWelcomeInstallOutcome(
                [{ engineType: 'lm-studio', status: 'not-installed' }],
                new Set<EngineType>()
            )
        ).toBe('pending')
    })

    it('keeps a partial failure locked until the other engine finishes', () => {
        const started = new Set<EngineType>(['ollama', 'lm-studio'])
        const failed = new Set<EngineType>(['lm-studio'])
        expect(
            getWelcomeInstallOutcome(
                [
                    { engineType: 'ollama', status: 'installing' },
                    { engineType: 'lm-studio', status: 'not-installed' }
                ],
                started,
                failed
            )
        ).toBe('pending')
        expect(
            getWelcomeInstallOutcome(
                [
                    { engineType: 'ollama', status: 'stopped' },
                    { engineType: 'lm-studio', status: 'not-installed' }
                ],
                started,
                failed
            )
        ).toBe('failed')
    })

    it('shows a local card while fresh discovery is still empty', () => {
        const nodes = buildOverviewNodes(new Map(), [], 'local-node', 'Windows')
        expect(nodes).toHaveLength(1)
        expect(nodes[0]).toMatchObject({ id: 'local-node', status: 'active', os: 'Windows' })
    })

    it('replaces the temporary local card with discovered data', () => {
        const discovered: NodeItem = {
            id: 'local-node',
            hostUuid: 'local-node',
            identityVerification: 'local',
            name: 'My PC',
            status: 'active',
            ipAddress: '192.168.1.2',
            port: 8080,
            allIpAddresses: ['192.168.1.2'],
            topology: {
                cpu: { model: 'CPU', cores: 8, threads: 16 },
                gpus: [],
                ram: 32,
                storage: []
            },
            os: 'Windows'
        }
        expect(
            buildOverviewNodes(new Map([[discovered.id, discovered]]), [], discovered.id, 'Windows')
        ).toEqual([discovered])
    })

    it('keeps clustered self active while discovery is empty', () => {
        const members = [
            {
                id: 'local-node',
                nodeUuid: 'uuid',
                name: 'My PC',
                ipAddress: '192.168.1.2',
                port: 8080,
                clusterId: 'cluster',
                state: 'member' as const,
                joinedAt: 1,
                lastSeen: 1
            }
        ]
        // Self is keyed by the node UUID (`nodeUuid`), not the hostname; the
        // placeholder still surfaces the hostname as the display `name`.
        expect(buildOverviewNodes(new Map(), members, 'uuid', 'Windows')[0]).toMatchObject({
            id: 'uuid',
            name: 'My PC',
            status: 'active'
        })
    })
})
