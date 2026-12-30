// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { NodeAppInfo } from '@/shared/types/app-info'
import type { NodeItem } from '@/shared/types/nodes'
import NodeCardDetails from '@/ui/components/NodeList/NodeCardDetails'
import NodeList from '@/ui/components/NodeList/NodeList'
import { useClusterInvitationsStore } from '@/ui/stores/cluster-invitations.store'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { useNodesStore } from '@/ui/stores/nodes.store'

const peer: NodeItem = {
    id: 'peer',
    hostUuid: 'peer',
    identityVerification: 'verified',
    name: 'Paired computer',
    ipAddress: '192.0.2.1',
    port: 14318,
    allIpAddresses: [],
    status: 'active',
    os: 'Linux',
    topology: { gpus: [], cpu: { model: '', cores: 0, threads: 0 }, ram: 0, storage: [] }
}
const local: NodeItem = {
    ...peer,
    id: 'local',
    hostUuid: 'local',
    identityVerification: 'local',
    name: 'This computer'
}

let container: HTMLDivElement
let root: ReturnType<typeof createRoot>

function setNodes(...nodes: NodeItem[]) {
    useNodesStore.setState({ nodes: new Map(nodes.map(node => [node.id, node])) })
}

async function renderCards(...nodes: NodeItem[]) {
    await act(async () =>
        root.render(nodes.map(node => createElement(NodeCardDetails, { key: node.id, node })))
    )
}

function card(id: string) {
    const element = container.querySelector(`[data-node-id="${id}"]`)
    if (!element) throw new Error(`Missing card for ${id}`)
    return element
}

function expectLine(id: string, text: string) {
    expect(Array.from(card(id).querySelectorAll('*'), element => element.textContent)).toContain(
        text
    )
}

beforeEach(() => {
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    vi.stubGlobal('windowApi', { platform: 'Linux' })
    vi.stubGlobal(
        'ResizeObserver',
        class {
            observe = vi.fn()
            disconnect = vi.fn()
        }
    )
    vi.stubGlobal('requestAnimationFrame', () => 1)
    vi.stubGlobal('cancelAnimationFrame', () => {})
    useConnectionStore.setState({ selfId: local.id })
    container = document.createElement('div')
    document.body.append(container)
    root = createRoot(container)
})

afterEach(async () => {
    await act(async () => root.unmount())
    container.remove()
    setNodes()
    useConnectionStore.setState({ selfId: null })
    useClusterInvitationsStore.setState({ members: [] })
    vi.unstubAllGlobals()
})

interface DisplayCase {
    app?: NodeAppInfo
    text: string
}

const cases: DisplayCase[] = [
    { text: 'Unknown version, update manually' },
    {
        app: { version: '1.4.0', latestVersion: '1.5.0', updateStep: 'downloading' },
        text: '1.4.0 · Updating'
    },
    {
        app: { version: '1.4.0', updateStep: 'installing' },
        text: '1.4.0 · Updating'
    },
    {
        app: { version: '1.4.0', latestVersion: '1.5.0', updateStep: 'failed' },
        text: '1.4.0 · Update failed'
    },
    {
        app: { version: '1.4.0', latestVersion: '1.5.0' },
        text: '1.4.0 · Update available'
    },
    { app: { version: '1.4.0' }, text: '1.4.0' },
    { app: { version: '1.4.0', latestVersion: '1.4.0' }, text: '1.4.0 · Up to date' }
]

describe.each([local, peer])('$name', node => {
    it.each(cases)('shows "$text" as text', async ({ app, text }) => {
        const row = { ...node, app }
        setNodes(row)
        await renderCards(row)
        expectLine(row.id, text)
        if (text === '1.4.0') expect(card(row.id).textContent).not.toContain('1.4.0 ·')
    })
})

it('does not expose app info on an unverified row even when supplied', async () => {
    const preview: NodeItem = {
        ...peer,
        id: 'preview:peer',
        peerRecordId: 'preview:peer',
        identityVerification: 'unverified',
        app: { version: '1.4.0', latestVersion: '1.5.0' }
    }
    await renderCards(preview)
    expect(card(preview.id).textContent).toContain('Not in your cluster')
    expect(card(preview.id).textContent).not.toMatch(/1\.4\.0|Unknown version/)
})

it('shows no app info in the offline list even if discovery still has it', async () => {
    setNodes({ ...peer, status: 'offline', app: { version: '1.4.0', latestVersion: '1.5.0' } })
    useConnectionStore.setState({ selfId: null })
    useClusterInvitationsStore.setState({
        members: [
            {
                id: peer.name,
                nodeUuid: peer.id,
                name: peer.name,
                ipAddress: peer.ipAddress,
                port: peer.port,
                clusterId: 'cluster',
                state: 'member',
                joinedAt: null,
                lastSeen: null
            }
        ]
    })
    await act(async () => root.render(createElement(NodeList)))
    expect(container.textContent).toContain('(Offline)')
    expect(container.textContent).not.toMatch(/1\.4\.0|Unknown version/)
})

it('uses a peer’s false high latest version only on its own row', async () => {
    const loudPeer = { ...peer, app: { version: '1.4.0', latestVersion: '999.0.0' } }
    const other = { ...peer, id: 'other', hostUuid: 'other', app: { version: '1.4.0' } }
    // Keep the peer first to catch any selector that takes the first known latest.
    setNodes(loudPeer, other, { ...local, app: { version: '1.4.0', latestVersion: '1.4.0' } })
    await renderCards(loudPeer, other)
    expectLine(loudPeer.id, '1.4.0 · Update available')
    expectLine(other.id, '1.4.0 · Up to date')
})

it('updates mounted peers when the local row’s latest version changes in the store', async () => {
    const row = { ...peer, app: { version: '1.4.0' } }
    const other = { ...row, id: 'other', hostUuid: 'other' }
    const self = { ...local, app: { version: '1.4.0', latestVersion: '1.4.0' } }
    setNodes(self, row, other)
    await renderCards(row, other)
    expectLine(row.id, '1.4.0 · Up to date')
    expectLine(other.id, '1.4.0 · Up to date')

    await act(async () =>
        setNodes({ ...self, app: { ...self.app, latestVersion: '1.5.0' } }, row, other)
    )
    expectLine(row.id, '1.4.0 · Update available')
    expectLine(other.id, '1.4.0 · Update available')
})

it('shows only the version on an unchecked peer when the local row is missing', async () => {
    const row = { ...peer, app: { version: '1.4.0' } }
    setNodes(row)
    await renderCards(row)
    expectLine(row.id, '1.4.0')
    expect(card(row.id).textContent).not.toMatch(/Up to date|Update available/)
})

it('uses the broker-local row even before the connection store knows its ID', async () => {
    useConnectionStore.setState({ selfId: null })
    const row = { ...peer, app: { version: '1.4.0' } }
    setNodes(row, { ...local, app: { version: '1.4.0', latestVersion: '1.5.0' } })
    await renderCards(row)
    expectLine(row.id, '1.4.0 · Update available')
})
