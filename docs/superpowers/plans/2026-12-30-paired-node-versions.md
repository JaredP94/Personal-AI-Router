<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Paired Node Versions Implementation Plan

> **Note, 30 December 2026:** the "Unknown version, update manually" text needs
> the broker's `appUnreported` signal, set only on a currently verified remote
> peer with no record. Without a record and without the signal, the line is
> blank. See [Paired Node Versions](../../architecture.mdx#paired-node-versions).

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every online paired node's row shows which PAIR version it runs and whether that version is current.

**Architecture:** The desktop app gives its broker a small `app` record. The broker adds it to the peer details it already hands to `nvpair-node-info`, which serves them to verified paired nodes only. The scanner and manual-nodes paths carry the record back to the other node's broker and desktop app, which works out the state to show.

**Tech Stack:** Go 1.25+; TypeScript, Electron 42, React, vitest.

**Spec:** `docs/superpowers/specs/2026-12-28-paired-node-app-updates-design.md`, Part 2 and the "Privacy" test. Part 3 (updating another node) gets its own plan.

## Global Constraints

- The `app` record is sent **only on verified paired connections**. It is absent from every unverified `/v1/node-info` response.
- Nothing in it affects routing, scheduling or trust.
- Values from a peer are untrusted. Check them before storing or showing them.
- Additive only: relay protocol stays v2, and nodes without the record keep working in both directions.
- This plan shows information. It adds no button, setting or request that changes another node.
- When a JSON-RPC method or payload changes, update the producer, relay, consumers, desktop bridge, tests and documents together, then run `npm run service-contracts:write` and `:check`.
- Repository rules: no type casts, no `unknown` in signatures, `@/` imports across directories, static imports, two-line SPDX headers, `git commit -s`, no legacy fallback.
- **Go tests and anything that starts PAIR run only in the test guests.** Desktop unit tests may run on the host with Node 25.5.0 from `~/.local/share/pair-node/v25.5.0/bin`.
- No push, release or real-Mac test is part of this plan.

## Decisions this plan adds to the spec

1. **"Remote updates allowed" waits for Part 3.** The spec lists it among the reported details, but the setting doesn't exist yet. Part 3 adds the field, and a node that doesn't report it counts as not allowed.
2. **"Newest version" is the highest of three:** the latest version this app knows of, the latest version that node knows of, and the version that node runs. A peer's claim therefore affects only its own row.
3. **If neither side has checked for updates, the row shows the version without a state.** "Up to date" would be a guess.
4. **"Failed" stays until the next attempt or until that version is running.** The updater clears its error at every six-hourly check, so the failure is remembered separately. A failed *check* for updates doesn't count.
5. **Offline and unverified rows show no version.** The last known one could be wrong.

## Review Focus

1. **An unpaired computer on the network asks for `/v1/node-info`.** Expect no `app` record, also over TLS without a valid pin. (Task 1)
2. **A paired node sends a false or damaged record,** such as a very long version, markup or an unknown step. Expect it to be ignored and the node to stay online and routable. (Tasks 1, 2)
3. **A node goes back to an old PAIR that reports nothing.** Expect "Unknown version", not the previous version. (Task 2)
4. **The broker or `nvpair-node-info` restarts.** Expect the version to come back without restarting PAIR. (Tasks 1, 3)
5. **A download reports progress many times a second.** Expect one message per change of step, not one per percent. (Task 3)

## File structure

| File | Responsibility |
| --- | --- |
| `services/shared/noderec/appinfo.go` | `AppInfo` type and check |
| `services/shared/noderec/noderec.go` | `App` field on `PeerMetadataParams` and `DirectoryNode` |
| `services/nvpair-node-info/metadata.go` | Leave `App` out of unverified responses |
| `services/nvpair-ui-broker/appinfo.go` | `app:set-info` request; keeps the record |
| `services/nvpair-ui-broker/{peer_inventory,discovery,manualnodes,broker}.go` | Send the record out; carry a peer's record to the desktop app |
| `services/nvpair-node-scanner/peer_inventory.go` | Copy a verified peer's record; clear it on withdrawal |
| `desktop/src/shared/types/app-info.ts` | `NodeAppInfo`, `AppUpdateStep` |
| `desktop/src/shared/utils/app-version-state.ts` | Version comparison and row state |
| `desktop/src/electron/updater/app-info.ts` | Builds this app's record from updater status and update history |
| `desktop/src/electron/service-bridge/modular-state.ts`, `modular-supervisor.ts` | Parse and send |
| `desktop/src/ui/components/NodeList/NodeAppVersion.tsx` | The version and state shown in a row |

The record on the wire, inside `PeerMetadataParams`, `DirectoryNode` and `AvailableNode`:

```go
// AppInfo is the desktop app's report about itself. Display only.
type AppInfo struct {
	Version       string `json:"version"`                 // 1.4.0
	LatestVersion string `json:"latestVersion,omitempty"` // newest this app has seen
	UpdateStep    string `json:"updateStep,omitempty"`    // "", downloading, installing, failed
}
```

What a row shows, first match wins:

| Condition | Text |
| --- | --- |
| No record | Unknown version, update manually |
| `downloading` or `installing` | 1.4.0 · Updating |
| `failed` and a newer version exists | 1.4.0 · Update failed |
| A newer version exists | 1.4.0 · Update available |
| Neither side knows a latest version | 1.4.0 |
| Otherwise | 1.4.0 · Up to date |

---

### Task 1: Send this node's app record to verified peers

**Files:**
- Create: `services/shared/noderec/appinfo.go`, `services/nvpair-ui-broker/appinfo.go`
- Modify: `services/shared/noderec/noderec.go`, `services/nvpair-node-info/metadata.go`, `services/nvpair-ui-broker/{broker.go,peer_inventory.go}`
- Test: `services/shared/noderec/appinfo_test.go`, `services/nvpair-node-info/metadata_test.go`, `services/nvpair-ui-broker/appinfo_test.go`

**Interfaces:**
- Produces:
  - `type AppInfo struct` as above; `func ValidAppInfo(a *AppInfo) *AppInfo` returns a copy, or nil when any field is invalid
  - `PeerMetadataParams.App *AppInfo` with `json:"app,omitempty"`
  - Broker request `app:set-info` with `AppInfo` as params, result `{"ok": true}`

- [ ] **Step 1: Write failing tests**
  - `TestValidAppInfo`: accepts `1.4.0` with each step. Returns nil for an empty version, `v1.4.0`, `1.4`, `1.4.0-beta`, `01.4.0`, a version over 32 characters, markup, an invalid `latestVersion` and an unknown step.
  - `TestAppInfoOnlyInVerifiedResponse`: through the real `/v1/node-info` handler: plain HTTP, TLS without a client certificate and TLS with an unpinned certificate contain no `"app"` key; a pinned peer gets the exact record. Ask verified, then unverified, then verified again, to prove that removing it doesn't change the stored value.
  - `TestSetAppInfoPublishesToNodeInfo`: `app:set-info` sends one `nodeinfo:set-peer-metadata` containing the record and the existing name and services. The same record again sends nothing. Invalid params return an invalid-params error and keep the previous record.
  - `TestAppInfoSurvivesNodeInfoRestart`: a replacement `nvpair-node-info` receives the record without a new `app:set-info`.
- [ ] **Step 2: Run in the Linux guest.** Expected: build failure, undefined `AppInfo`.
- [ ] **Step 3: Implement.** `decorateResponse` works on its own copy of the metadata and sets `App` to nil when `!verified`. The broker keeps the record under its own lock and reads it in `pushPeerMetadataToNodeInfo`, inside the existing `stdinMu` section, so an older snapshot can't be sent last. Don't log the record.
- [ ] **Step 4: Run again,** plain and with `-race`, plus `go vet` for Linux, macOS and Windows. Expected: PASS.
- [ ] **Step 5: Commit** `feat(services): report the PAIR version to paired nodes`

### Task 2: Receive a peer's app record

**Files:**
- Modify: `services/shared/noderec/noderec.go`, `services/nvpair-node-scanner/peer_inventory.go`, `services/nvpair-ui-broker/{broker.go,discovery.go,manualnodes.go,peer_inventory.go}`, `services/versions.json`
- Test: `services/nvpair-node-scanner/peer_inventory_test.go`, `services/nvpair-ui-broker/appinfo_test.go`, `services/nvpair-manual-nodes/manager_test.go`, `services/tests/app_info_test.go`

**Interfaces:**
- Consumes: `AppInfo`, `ValidAppInfo`, `app:set-info` from Task 1
- Produces: `App *noderec.AppInfo` with `json:"app,omitempty"` on `DirectoryNode`, `EnrichedNode` and `AvailableNode`. It is nil unless the node is currently verified.

- [ ] **Step 1: Write failing tests**
  - Scanner `TestVerifiedPeerCarriesAppInfo`: the record is copied; an invalid one becomes nil while the node stays trusted with its services; a changed record emits one update; an unchanged one emits none; a peer that stops reporting ends with nil, not the previous value; `withdrawPeer` clears it.
  - Broker `TestAppInfoReachesDesktopNode`: scanner and manual sources both give the same `app` in `discovery:get-nodes` and in the change event. Losing proof clears it. A change of only the record is announced.
  - Broker `TestAppInfoDoesNotAffectRouting`: a changed record causes no proxy or scheduler update.
  - Manual nodes `TestProbeCarriesAppInfo`: the record arrives with `PeerMetadata`, and a failed probe removes it.
  - Cross-process `TestAppInfoBetweenPairedNodes`: two real paired brokers. A record set on one appears on the other. A client without pairing sees none. An old-style peer without the record stays verified and routable.
- [ ] **Step 2: Run in the Linux guest,** `services/tests` with the `lan` option. Expected: FAIL, field missing.
- [ ] **Step 3: Implement,** following `EngineNative` through the same structs, comparison and withdrawal code. Unlike `EngineNative`, never fill a missing record from the previous one. Check with `ValidAppInfo` in `applyAuthenticatedInfo` and `manualToDirectoryNode`.
- [ ] **Step 4: Bump versions** by `services/VERSIONING.md`. `nvpair-node-info`, `nvpair-node-scanner` and `nvpair-manual-nodes` get a MINOR bump. The broker stays at the unreleased 2.9.0. Check every other module that compiles the changed `noderec` code and record why it does or doesn't change.
- [ ] **Step 5: Run again,** plain and with `-race`. Expected: PASS.
- [ ] **Step 6: Commit** `feat(services): carry paired node versions to the desktop app`

### Task 3: Report this app's version and update step

**Files:**
- Create: `desktop/src/shared/types/app-info.ts`, `desktop/src/electron/updater/app-info.ts`
- Modify: `desktop/src/electron/updater/index.ts`, `desktop/src/electron/service-bridge/{modular-supervisor.ts,modular-state.ts}`, `desktop/src/shared/types/nodes.ts`
- Test: `desktop/tests/modular/app-info-report.test.ts`, `desktop/tests/modular/node-app-info.test.ts`

**Interfaces:**
- Consumes: broker request `app:set-info`; `app` on each `AvailableNode`
- Produces:
  - `type AppUpdateStep = 'downloading' | 'installing' | 'failed'`
  - `interface NodeAppInfo { version: string; latestVersion?: string; updateStep?: AppUpdateStep }`
  - `function currentAppInfo(): NodeAppInfo`; `function onAppInfoChanged(listener: (info: NodeAppInfo) => void): () => void`
  - `NodeItem.app?: NodeAppInfo`

- [ ] **Step 1: Write failing tests**
  - Each updater phase gives the right record. `checking`, `available`, `downloaded` and `not-available` give no step.
  - A failed download or install gives `failed`. A failed check doesn't. `failed` survives a later successful check and clears when a new attempt starts.
  - After an update that ended `undone`, `aborted` or `needs-attention`, a restarted app reports `failed` while its version is below the record's `toVersion`, and nothing after it reaches that version. An unreadable update record reports no step.
  - 100 progress events in one download send one message. The record is sent again after a broker restart. A refused or failed send is logged without its contents and doesn't stop startup.
  - Parsing: a valid `app` reaches `NodeItem`; a malformed one is dropped and the node is kept; a change of only `app` updates the UI; a proxy event for the node keeps it. The local node uses `currentAppInfo()`.
- [ ] **Step 2: Run** `npx vitest run tests/modular/app-info-report.test.ts tests/modular/node-app-info.test.ts` from `desktop/`. Expected: FAIL, modules missing.
- [ ] **Step 3: Implement.** Send in `onBrokerReady` before the other start-up work, and on each change. Compare with the last record sent to the current broker process. Read past update results with the existing `readUpdateRecord` and `updateEnded`.
- [ ] **Step 4: Run again,** plus `npm run typecheck` and `npm run service-contracts:write`, then `:check`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(desktop): report the app version and update step`

### Task 4: Show the version in each node row

**Files:**
- Create: `desktop/src/shared/utils/app-version-state.ts`, `desktop/src/ui/components/NodeList/NodeAppVersion.tsx`
- Modify: `desktop/src/ui/components/NodeList/NodeCardDetails.tsx`
- Test: `desktop/tests/modular/app-version-state.test.ts`, `desktop/tests/modular/node-app-version.test.ts`

**Interfaces:**
- Consumes: `NodeAppInfo`, `NodeItem.app`, the local `UpdateStatus.latestVersion`
- Produces:
  - `type AppVersionState = 'unknown' | 'updating' | 'failed' | 'available' | 'unchecked' | 'current'`
  - `function appVersionState(app: NodeAppInfo | undefined, knownLatest: string | null): AppVersionState`

- [ ] **Step 1: Write failing tests**
  - `appVersionState`: every row of the table above, `1.10.0` newer than `1.9.0`, a node newer than this Mac is `current`, a `failed` node with nothing newer is `current`, and one node's false `latestVersion` leaves other nodes' states unchanged.
  - Component: exact texts from the table on local and paired nodes; nothing on unverified and offline rows; state is readable as text, not only by colour.
- [ ] **Step 2: Run** both files with `npx vitest run`. Expected: FAIL.
- [ ] **Step 3: Implement** as a small text line under the node name in `PeerNodeCardDetails`. The tray list doesn't change.
- [ ] **Step 4: Run again.** Expected: PASS. Check a wide and a narrow card in light and dark themes with a screenshot of the running app in the macOS VM.
- [ ] **Step 5: Commit** `feat(desktop): show the PAIR version of each paired node`

### Task 5: Documents and full check

**Files:**
- Modify: `docs/architecture.mdx`, `docs/release-readiness.mdx`, `services/nvpair-node-info/README.md`, `services/nvpair-ui-broker/README.md`, `CHANGELOG.md` (Unreleased), `desktop/docs/services-api.md` (generated)

- [ ] **Step 1: Document** the record, where it is and isn't sent, the row states, and that versions up to 1.3.1 show as unknown until updated by hand.
- [ ] **Step 2: Run everything:** all Go modules plain and with `-race` in the Linux guest, `services/tests` with `lan`, the changed modules in the macOS VM, and on the host `npm run lint -- --max-warnings=0`, `typecheck`, `test:unit`, `dead-code:check`, `service-contracts:check`, `licenses:check` and `node scripts/spdx-headers.mjs`.
- [ ] **Step 3: Try it with two real app copies** in the macOS VM and Linux guest network if they can pair there. If they can't, say so; the cross-process test in Task 2 is then the only proof between two nodes.
- [ ] **Step 4: Commit** `docs: describe paired node versions`

## Not covered

- Updating another node, the permission setting and "Update all" (Part 3).
- Versions in the tray list and the terminal interface.
- A node running only the services without the desktop app: it reports nothing and shows as unknown.
- Two real Macs. That needs the owner's approval.
