// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { afterEach, describe, expect, it } from 'vitest'
import { inventoryGoSurface } from '../../scripts/verify-service-contracts'

const directories: string[] = []

function inventory(source: string, component = 'nvpair-tui', constants?: string) {
    const root = mkdtempSync(path.join(tmpdir(), 'pair-contract-test-'))
    directories.push(root)
    const binary = path.join(root, component)
    mkdirSync(binary)
    writeFileSync(path.join(binary, 'contract.go'), source)
    if (constants) writeFileSync(path.join(binary, 'names.go'), constants)
    // Test-only methods must not become part of the published surface.
    writeFileSync(
        path.join(binary, 'contract_test.go'),
        'func test() { call(client, "test:only", nil) }'
    )
    return inventoryGoSurface(binary)
}

afterEach(() => {
    for (const directory of directories.splice(0))
        rmSync(directory, { recursive: true, force: true })
})

describe('TUI service contract generation', () => {
    it('classifies literal and variable requests through both helpers and direct calls as outgoing', () => {
        const surface = inventory(`package ui
func install() {
    call(client, "engine:models", nil, decode)
    call(client, "ping", nil, decode)
    callWithTimeout(client, "engine:set-port", nil, deadline, decode)
    client.Call(ctx, "engine:uninstall", nil)
    client.Call(ctx, "shutdown", nil)
    snapshotQuery(client, "workers:get-status", convert, failed)
}
func deleteModel() {
    method := "engine:action"
    if peer { method = "engine:remote-delete-model" }
    callWithTimeout(client, method, params, deadline, decode)
}
func installed() {
    method := "engine:get-installed"
    if peer { method = "engine:remote-get-installed" }
    call(client, method, nil, decode)
}
// A wrapper's parameter must not resolve to a different function's assignment.
func (c *Client) Notify(method string, params any) { c.codec.Notify(method, params) }
`)
        expect([...surface.requests].sort()).toEqual([
            'engine:action',
            'engine:get-installed',
            'engine:models',
            'engine:remote-delete-model',
            'engine:remote-get-installed',
            'engine:set-port',
            'engine:uninstall',
            'ping',
            'shutdown',
            'workers:get-status'
        ])
        expect(surface.notifications.size).toBe(0)
    })

    it('distinguishes consumed pushes from nested stage cases and ordinary request arguments', () => {
        const surface = inventory(`package ui
func update() {
    switch msg.Msg.Method {
    case "engine:models-changed", "engine:state-changed":
        switch stage {
        case "error":
        }
    }
    if msg.Msg.Method == "workers:update" {}
    call(client, "workers:restart", nil, decode)
}
`)
        expect([...surface.notifications].sort()).toEqual([
            'engine:models-changed',
            'engine:state-changed',
            'workers:update'
        ])
        expect([...surface.requests]).toEqual(['workers:restart'])
    })

    it('reports computed request methods as unresolved outgoing sites rather than notifications', () => {
        const surface = inventory(`package ui
func remote() {
    method, what = "engine:start", "start"
    if peer { method = "engine:remote-" + what }
    callWithTimeout(client, method, params, deadline, decode)
}
func proxy() { call(client, e.prefix+":get-status", nil, decode) }
func logs() { call(client, applog.SetLevelMethod, params, decode) }
`)
        expect([...surface.requests]).toEqual(['engine:start'])
        expect(surface.notifications.size).toBe(0)
        expect(surface.dynamicRequests?.map(site => site.label)).toEqual([
            'engine:remote-*',
            'e.prefix+":get-status"',
            'applog.SetLevelMethod'
        ])
    })

    it('resolves the TUI inspection constants at the request and notification sites', () => {
        const surface = inventory(
            `package ui
func inspect() { client.Call(ctx, inspectEngineUpdates, struct{}{}) }
func update() {
    switch msg.Method {
    case engineUpdatesSource:
    }
    if msg.Msg.Method == engineUpdatesChanged || msg.Msg.Method == engineUpdatesSource {}
}
func unrelated() {
    inspectEngineUpdates := "engine:wrong"
}
`,
            'nvpair-tui',
            `package ui
const (
    inspectEngineUpdates = "broker:inspect-engine-updates"
    engineUpdatesChanged = "broker:engine-updates-changed"
)
const engineUpdatesSource = "broker:engine-updates-source"
`
        )
        expect([...surface.requests]).toEqual(['broker:inspect-engine-updates'])
        expect([...surface.notifications].sort()).toEqual([
            'broker:engine-updates-changed',
            'broker:engine-updates-source'
        ])
        expect(surface.dynamicRequests).toEqual([])
    })
})

describe('broker service contract generation', () => {
    it('inventories supported inspection only, not reserved raw worker methods or notification cases as requests', () => {
        const surface = inventory(
            `package main
func (b *Broker) forwardEngineNotification(method string, params json.RawMessage) {
    switch method {
    case workerInspect, workerChanged, brokerChanged, brokerSource:
        return
    }
}
func (b *Broker) forwardDownloadInstance(owner *downloadInstance, method string, params json.RawMessage) {
    switch method {
    case workerChanged:
        b.forwardInspectionSnapshot(owner, params)
        return
    case workerInspect:
        return
    }
}
func (b *Broker) handleMessage(msg *Message) {
    switch msg.Method {
    case inspect:
        b.inspectEngineUpdates(msg)
    case workerInspect, workerChanged:
        if err := b.codec.RespondError(msg.ID, -32601, "method not found: "+msg.Method); err != nil {}
    case "engine:subscribe":
        b.setEngineSubscription(msg)
    }
}
func (b *Broker) publishInspection() {
    _ = b.codec.Notify(brokerChanged, snapshot)
    _ = b.codec.Notify(brokerSource, source)
}
`,
            'nvpair-ui-broker',
            `package main
const (
    workerInspect = "engine:inspect-updates"
    workerChanged = "engine:updates-changed"
    inspect = "broker:inspect-engine-updates"
    brokerChanged = "broker:engine-updates-changed"
    brokerSource = "broker:engine-updates-source"
)
`
        )
        expect([...surface.requests].sort()).toEqual([
            'broker:inspect-engine-updates',
            'engine:subscribe'
        ])
        expect([...surface.notifications].sort()).toEqual([
            'broker:engine-updates-changed',
            'broker:engine-updates-source'
        ])
    })
})
