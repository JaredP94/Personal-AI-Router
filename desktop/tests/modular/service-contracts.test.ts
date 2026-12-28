// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { execFileSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { afterEach, describe, expect, it } from 'vitest'

const desktop = process.cwd()
const directories: string[] = []

function generate(source: string, component = 'nvpair-tui', constants?: string): string {
    const root = mkdtempSync(path.join(tmpdir(), 'pair-contract-test-'))
    directories.push(root)
    const binary = path.join(root, 'services', component)
    const cwd = path.join(root, 'desktop')
    mkdirSync(binary, { recursive: true })
    mkdirSync(path.join(cwd, 'docs'), { recursive: true })
    mkdirSync(path.join(cwd, 'native/PrivilegedHelper'), { recursive: true })
    writeFileSync(path.join(binary, 'contract.go'), source)
    if (constants) writeFileSync(path.join(binary, 'names.go'), constants)
    // Test-only methods must not become part of the published surface.
    writeFileSync(
        path.join(binary, 'contract_test.go'),
        'func test() { call(client, "test:only", nil) }'
    )
    writeFileSync(
        path.join(root, 'services/versions.json'),
        JSON.stringify({ components: { [component]: '1.0.0' } })
    )
    writeFileSync(path.join(cwd, 'docs/service-contract-exceptions.json'), '{}')
    writeFileSync(
        path.join(cwd, 'native/PrivilegedHelper/main.swift'),
        'static let networkedBinaries = []'
    )
    execFileSync(
        process.execPath,
        [
            path.join(desktop, 'node_modules/tsx/dist/cli.mjs'),
            '--tsconfig',
            path.join(desktop, 'tsconfig.node.json'),
            path.join(desktop, 'scripts/verify-service-contracts.ts'),
            '--write'
        ],
        { cwd, encoding: 'utf8', timeout: 10_000 }
    )
    return readFileSync(path.join(cwd, 'docs/services-api.md'), 'utf8')
}

afterEach(() => {
    for (const directory of directories.splice(0))
        rmSync(directory, { recursive: true, force: true })
})

describe('TUI service contract generation', () => {
    it('classifies literal and variable requests through both helpers and direct calls as outgoing', () => {
        const doc = generate(`package ui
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
        for (const method of [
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
        ]) {
            expect(doc).toContain(`| \`${method}\` | request (TUI sends) |`)
        }
        expect(doc).not.toContain('| notification (TUI consumes) |')
        expect(doc).not.toContain('test:only')
    })

    it('distinguishes consumed pushes from nested stage cases and ordinary request arguments', () => {
        const doc = generate(`package ui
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
        for (const method of ['engine:models-changed', 'engine:state-changed', 'workers:update']) {
            expect(doc).toContain(`| \`${method}\` | notification (TUI consumes) |`)
            expect(doc).not.toContain(`| \`${method}\` | request`)
        }
        expect(doc).toContain('| `workers:restart` | request (TUI sends) |')
        expect(doc).not.toContain('| `error` |')
    })

    it('reports computed request methods as unresolved outgoing sites rather than notifications', () => {
        const doc = generate(`package ui
func remote() {
    method, what = "engine:start", "start"
    if peer { method = "engine:remote-" + what }
    callWithTimeout(client, method, params, deadline, decode)
}
func proxy() { call(client, e.prefix+":get-status", nil, decode) }
func logs() { call(client, applog.SetLevelMethod, params, decode) }
`)
        expect(doc).toContain('| `engine:start` | request (TUI sends) |')
        expect(doc).not.toContain('| notification (TUI consumes) |')
        expect(doc).toContain('Dynamic / unresolved request sites')
        expect(doc).toContain('engine:remote-*')
        expect(doc).toContain('e.prefix+":get-status"')
        expect(doc).toContain('applog.SetLevelMethod')
        expect(doc).not.toContain('| `engine:remote-` |')
    })

    it('resolves the TUI inspection constants at the request and notification sites', () => {
        const doc = generate(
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
        expect(doc).toContain('| `broker:inspect-engine-updates` | request (TUI sends) |')
        for (const method of ['broker:engine-updates-changed', 'broker:engine-updates-source']) {
            expect(doc).toContain(`| \`${method}\` | notification (TUI consumes) |`)
            expect(doc).not.toContain(`| \`${method}\` | request`)
        }
        expect(doc).not.toContain('engine:wrong')
        expect(doc).not.toContain('Dynamic / unresolved request sites')
    })
})

describe('broker service contract generation', () => {
    it('inventories supported inspection only, not reserved raw worker methods or notification cases as requests', () => {
        const doc = generate(
            `package main
func reservedInspectionNotification(method string) bool {
    switch method {
    case inspectionWorkerRequest, inspectionWorkerChanged, inspectionChanged, inspectionSourceChanged:
        return true
    default:
        return false
    }
}
func (b *Broker) forwardEngineNotification(method string, params json.RawMessage) {
    if reservedInspectionNotification(method) {
        return
    }
}
func (b *Broker) forwardDownloadInstance(owner *downloadInstance, method string, params json.RawMessage) {
    switch method {
    case inspectionWorkerChanged:
        b.forwardInspectionSnapshot(owner, params)
        return
    case inspectionWorkerRequest:
        return
    }
}
func (b *Broker) handleMessage(msg *Message) {
    switch msg.Method {
    case inspectionRequest:
        b.inspectEngineUpdates(msg)
    case inspectionWorkerRequest, inspectionWorkerChanged:
        if err := b.codec.RespondError(msg.ID, -32601, "method not found: "+msg.Method); err != nil {}
    case "engine:subscribe":
        b.setEngineSubscription(msg)
    }
}
func (b *Broker) publishInspection() {
    _ = b.codec.Notify(inspectionChanged, snapshot)
    _ = b.codec.Notify(inspectionSourceChanged, source)
}
`,
            'nvpair-ui-broker',
            `package main
const (
    inspectionWorkerRequest = "engine:inspect-updates"
    inspectionWorkerChanged = "engine:updates-changed"
    inspectionRequest = "broker:inspect-engine-updates"
    inspectionChanged = "broker:engine-updates-changed"
    inspectionSourceChanged = "broker:engine-updates-source"
)
`
        )
        expect(doc).toContain('| `broker:inspect-engine-updates` | request (we call) |')
        expect(doc).toContain('| `engine:subscribe` | request (we call) |')
        for (const method of ['broker:engine-updates-changed', 'broker:engine-updates-source']) {
            expect(doc).toContain(`| \`${method}\` | notification (we consume) |`)
            expect(doc).not.toContain(`| \`${method}\` | request`)
        }
        expect(doc).not.toContain('`engine:inspect-updates`')
        expect(doc).not.toContain('`engine:updates-changed`')
    })
})
