<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Remote Node Updates Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** From one Mac, the owner can update PAIR on one paired Mac or on all of them, and each Mac decides for itself whether to accept.

**Architecture:** The starting Mac's broker runs the update, one node at a time; updating a single node is a run of one. It asks each node over engine-manager's pinned connection. The receiving broker checks the permission and the caller, and its desktop app then checks GitHub, downloads, waits for running jobs and installs with the existing safe install. The starting broker follows progress through the `app` record that paired nodes already exchange.

**Tech Stack:** Go 1.25+; TypeScript, Electron 42, React, vitest.

**Spec:** `docs/superpowers/specs/2026-12-28-paired-node-app-updates-design.md`, Part 3, "Limits to accept", and the "Requests" and "Update all" tests. Parts 1 and 2 are merged.

## Global Constraints

- A request contains a request ID and a target version. **It carries no file, link or command.**
- **Allow paired nodes to update PAIR** is off by default and can be changed only on the Mac it applies to. A setting that can't be read counts as off.
- The receiver accepts only if the setting is on, the target is the latest release **it** sees on GitHub, that release is newer than what it runs, and no update is under way.
- It waits up to **30 minutes** for running jobs. If it is still busy, it gives up without interrupting anything.
- "Update all" does one node at a time, does the starting Mac last, stops at the first failure and is not resumed if PAIR quits. Each node has **10 minutes** from the start of its install.
- Desktop app on Apple Silicon Macs only. Install only through `installMacUpdate`; add no second install path.
- Values from a peer are untrusted. The `app` record never affects routing, scheduling or trust.
- Additive only: relay protocol stays v2, and older nodes keep working in both directions.
- When a JSON-RPC method or payload changes, update the producer, relay, consumers, desktop bridge, tests and documents together, then run `npm run service-contracts:write` and `:check`. Never name a Go constant holding a method string `method`.
- Repository rules: no type casts, no `unknown` in signatures, `@/` imports across directories, static imports, two-line SPDX headers, `git commit -s`, no legacy fallback.
- **Go tests and anything that starts PAIR run only in the test guests.** Desktop unit tests may run on the host with Node 25.5.0 from `~/.local/share/pair-node/v25.5.0/bin`.
- No push, release or real-Mac test is part of this plan.

## Decisions this plan adds to the spec

1. **A node counts as updated only after its 2-minute check has passed.** The new app reports its version within seconds, but Part 1 can still undo it. Until the update record says `confirmed`, the new app keeps reporting `installing`. Otherwise "Update all" could carry a bad release to the next Mac.
2. **Model downloads, engine installs and engine setting changes also count as running jobs.** A restart would interrupt them too. The Mac must be idle for 10 seconds in a row, so a short gap between two chat messages doesn't trigger a restart.
3. **Turning the setting off works until PAIR hands over to the installer,** a few seconds before it closes. After that the update finishes or undoes itself.
4. **Unpairing the Mac that asked also stops the update,** up to the same point. So does a broker restart, because the broker then no longer knows the request.
5. **The Mac where the run was started needs no permission for its own update.** Someone at that Mac asked for it. It still waits for running jobs.
6. **The notice survives the restart.** The name of the Mac that asked is kept with the update, so the message after it says who asked.
7. **The update controls appear only in the Mac app.** Other systems keep showing versions.
8. **An undo also restores this setting** to what it was before the update, like every other PAIR setting. Remote requests for the undone version are still refused.

## Review Focus

1. **A release starts, reports its version, then fails its check and is undone.** Expect the run to stop there and no other Mac to be touched. (Task 4)
2. **The reply to an accepted request is lost.** Expect the same request ID to give the same answer, with one download and one install. (Tasks 2, 4)
3. **The setting is turned off, or the asking Mac is unpaired, while the update waits for a job.** Expect no restart when the job ends. (Tasks 2, 3)
4. **Someone at the Mac clicks "Restart & install" while a remote request waits.** Expect their click to win, one install, and no second restart. (Task 3)
5. **A node goes offline briefly while downloading.** Expect the run to continue, because the 10 minutes start only with the install. (Task 4)

## File structure

| File | Responsibility |
| --- | --- |
| `services/nvpair-node-settings/manager.go` | The saved permission |
| `services/shared/noderec/appinfo.go` | New record fields and version comparison |
| `services/nvpair-engine-manager/appupdate.go` | Send a request to a peer; receive one from a peer |
| `services/nvpair-ui-broker/appupdate.go` | Receiving side: permission, caller, the question to the desktop app, and whether it may continue |
| `services/nvpair-ui-broker/updaterun.go` | Starting side: the run |
| `desktop/src/electron/updater/remote-update.ts` | Receiving side: check, download, wait, install |
| `desktop/src/electron/updater/{index,app-info,mac-install,mac-recovery,mac-update-files}.ts` | Small hooks for the above |
| `desktop/src/shared/types/update-run.ts`, `desktop/src/shared/utils/update-plan.ts` | Run types; which nodes can be updated and why others can't |
| `desktop/src/ui/components/ServiceSettings/RemoteUpdatesSetting.tsx` | The switch |
| `desktop/src/ui/components/NodeList/{NodeUpdateButton,UpdateAllBar}.tsx` | The controls and the run's progress |

The record gains four optional fields. No release contains the Part 2 record yet, so its checks may change freely.

```go
type AppInfo struct {
	Version       string `json:"version"`
	LatestVersion string `json:"latestVersion,omitempty"`
	UpdateStep    string `json:"updateStep,omitempty"`    // "", downloading, waiting, installing, failed
	RemoteUpdates bool   `json:"remoteUpdates,omitempty"` // supported here and turned on
	RequestID     string `json:"requestId,omitempty"`     // the remote request this step belongs to
	StepReason    string `json:"stepReason,omitempty"`    // with failed: busy, stopped
}
```

Answers to a request, used on every hop:

| Reason | Meaning |
| --- | --- |
| (none, `accepted: true`) | Accepted |
| `disabled` | The setting is off, unreadable, or the caller is no longer paired |
| `already-current` | It runs this version or a newer one, confirmed |
| `not-latest` | GitHub shows it a different latest version |
| `undone-before` | This version was undone here |
| `updating` | An update is under way |
| `unsupported` | Not the packaged Mac app in `/Applications`, or no desktop app |
| `check-failed` | It couldn't check GitHub within 15 seconds |
| `unavailable` | Its desktop app didn't answer within 20 seconds |

---

### Task 1: The permission and the new record fields

**Files:**
- Modify: `services/nvpair-node-settings/{manager.go,README.md}`, `services/shared/noderec/appinfo.go`, `services/versions.json`
- Test: `services/nvpair-node-settings/manager_test.go`, `services/shared/noderec/appinfo_test.go`

**Interfaces:**
- Produces:
  - `settings/get-remote-app-updates` returns `{"value": bool}`; `settings/set-remote-app-updates` takes `{"value": bool}`. Saved as `remote_app_updates`.
  - `AppInfo` as above; `func CompareAppVersions(a, b string) int`; `func ValidRequestID(id string) bool` (32 lowercase hex characters)

- [ ] **Step 1: Write failing tests**
  - `TestRemoteAppUpdatesDefaultsOff`: a new file and an existing file without the field both read `false`. A set value survives a restart. A failed save keeps the old value and returns an error. Missing or non-boolean params are refused.
  - `TestValidAppInfo` additions: each step is accepted with a valid request ID. An invalid request ID, an unknown reason, and a reason without `failed` each return nil.
  - `TestCompareAppVersions`: `1.10.0` is newer than `1.9.0`; equal versions give 0; a 20-digit part compares correctly.
- [ ] **Step 2: Run in the Linux guest.** Expected: FAIL.
- [ ] **Step 3: Implement,** following `force_ports`. Compare version parts as digit strings, as the desktop's `compareAppVersions` does.
- [ ] **Step 4: Bump** `nvpair-node-settings` MINOR. Components already bumped since 1.3.1 stay. Record the check for every other module that compiles `noderec`.
- [ ] **Step 5: Run again,** plain and with `-race`. Expected: PASS.
- [ ] **Step 6: Commit** `feat(services): add the permission for remote PAIR updates`

### Task 2: Carry a request to the other node's desktop app

**Files:**
- Create: `services/nvpair-engine-manager/appupdate.go`, `services/nvpair-ui-broker/appupdate.go`
- Modify: `services/nvpair-engine-manager/{controlserver.go,remote.go,manager.go}`, `services/shared/enginesettings/settings.go`, `services/nvpair-ui-broker/{broker.go,engine_settings_read.go}`, `services/versions.json`
- Test: `services/nvpair-engine-manager/appupdate_test.go`, `services/nvpair-ui-broker/appupdate_test.go`, `services/tests/app_update_test.go`

**Interfaces:**
- Consumes: Task 1
- Produces:
  - `POST /v1/app-update` with `{"requestId","version"}`, answered `{"accepted": bool, "reason"?: string}`
  - Engine-manager request `engine:remote-update-app` with `{"node","requestId","version"}` and the same answer. A peer's 404 becomes `unsupported`.
  - Engine-manager request `engine:get-activity`, answered `{"busy": bool}`: true during any engine or tool install or model download on this node, whoever started it
  - Broker to desktop: notification `app:update-requested` with `{"requestId","version","requestedBy","local"}`
  - Desktop to broker: `app:update-reply` with `{"requestId","accepted","reason"?}`; `app:get-update-gate` with `{"requestId"}`, answered `{"allowed": bool, "busy": bool}`
  - `func (b *Broker) requestAppUpdate(ctx context.Context, requestID, version, caller string) (accepted bool, reason string)`; an empty caller means this Mac

- [ ] **Step 1: Write failing tests**
  - Engine-manager `TestAppUpdateNeedsPinnedPeer`: plain HTTP, no client certificate, an unpinned certificate and a removed peer are all refused, and the broker is not asked. A pinned peer's own ID is passed as the caller. Extra fields such as `url`, a body over 4 KiB, a bad version, a bad ID and any method but POST are refused.
  - Engine-manager `TestRemoteUpdateAppNeedsVerifiedPeer`: an unknown or unverified node is refused without a connection. A 404 gives `unsupported`.
  - Engine-manager `TestActivityCountsPeerWork`: an install, a tool install and a model download count from start to end, including failure and cancellation, both when started here and when asked for by a peer.
  - Broker `TestAppUpdatePermission`: setting off, setting unreadable, settings worker missing and caller not paired each give `disabled`, and the desktop gets nothing. No app record gives `unsupported`.
  - Broker `TestAppUpdateRepeatAndTimeout`: the same ID gives the same answer and one notification. A second ID while the first is active gives `updating`. No desktop reply in 20 s gives `unavailable`, and a late acceptance is then refused by the gate.
  - Broker `TestUpdateGate`: `allowed` turns false when the setting goes off, the caller is unpaired, or the ID is unknown, including after a broker restart. A request from this Mac ignores the setting. `busy` is true for a job this node runs, a job it sent elsewhere, a model download, an engine install and a setting change, and false for a finished job or one between two other nodes.
  - Cross-process `TestAppUpdateBetweenPairedNodes`: a request between two real paired brokers reaches a stand-in desktop client and the answer returns. An unpaired client gets nothing.
- [ ] **Step 2: Run in the Linux guest,** `services/tests` with `lan`. Expected: FAIL.
- [ ] **Step 3: Implement.** Use `requirePinCaller`, and the existing `engine:settings-request` path with a new relay method `update-app` and a `Version` field on `Relay`. Take the shown name from the broker's own cluster data, not from the request. For `busy`, use `ActiveForNode(self)`, `activeSettings` and `engine:get-activity`. The broker's own download list isn't enough: it holds only model downloads this Mac started, not engine installs or downloads a paired node asked for. No answer from engine-manager counts as busy. Log request IDs and reasons only.
- [ ] **Step 4: Bump** `nvpair-engine-manager` MINOR. The broker stays at the unreleased 2.9.0.
- [ ] **Step 5: Run again,** plain and with `-race`, plus `go vet` for Linux, macOS and Windows and `npm run service-contracts:write`, then `:check`. Expected: PASS.
- [ ] **Step 6: Commit** `feat(services): carry update requests between paired nodes`

### Task 3: Decide, download, wait and install

**Files:**
- Create: `desktop/src/electron/updater/remote-update.ts`, `desktop/src/ui/components/ServiceSettings/RemoteUpdatesSetting.tsx`
- Modify: `desktop/src/electron/updater/{index,app-info,mac-install,mac-recovery,mac-update-files}.ts`, `desktop/src/electron/service-bridge/modular-supervisor.ts`, `desktop/src/electron/ipc/update.ipc.ts`, `desktop/src/shared/types/{app-info,ipc-channels}.ts`, `desktop/src/shared/utils/app-version-state.ts`, `desktop/src/ui/components/NodeList/NodeAppVersion.tsx`, `desktop/src/ui/components/ServiceSettings/UpdatesSettings.tsx`, the preload bridge
- Test: `desktop/tests/modular/{remote-update,remote-updates-setting,app-info-report,app-version-state,mac-update-recovery}.test.ts`

**Interfaces:**
- Consumes: Task 2's notification and two requests; Task 1's setting
- Produces:
  - `interface RemoteUpdateRequest { requestId: string; version: string; requestedBy: string; local: boolean }`
  - `function handleRemoteUpdateRequest(request: RemoteUpdateRequest): Promise<void>`
  - `function freshLatestVersion(timeoutMs: number): Promise<string | null>` in `updater/index.ts`; joins a check already running
  - `installMacUpdate(release, remote?: { requestId: string; requestedBy: string; mayContinue: () => Promise<boolean> })`
  - `app-update/request.json`, mode 0600: `{ id, requestId, requestedBy }`, where `id` is the update record's ID
  - IPC `update:get-remote-allowed` and `update:set-remote-allowed`; `NodeAppInfo` with the four new fields; version state `waiting`

- [ ] **Step 1: Write failing tests**
  - Decision: each reason in the table above has a case. `undone-before` applies when the last update record is `undone` or `needs-attention` with this `toVersion`. An unconfirmed update gives `updating`, not `already-current`.
  - Order: check, reply, download, wait, install. An image already downloaded isn't downloaded again. A failed download ends as `failed` and installs nothing.
  - Waiting: 10 s idle in a row installs; a job at 9 s restarts the count. At 30 minutes it ends as `failed` with `busy`, and nothing is stopped. A gate that can't be read counts as busy and not allowed.
  - Stopping: `allowed: false` after the download, while waiting and just before the handoff each end as `failed` with `stopped`, leave no update record and no staged app, and keep PAIR running.
  - A local "Restart & install" while waiting gives one install, and the remote request ends without another.
  - After a restart: `installing` with the request ID until the record is `confirmed`, then no step. An `undone` record gives `failed` with that request ID. A `request.json` for another update is ignored.
  - Notices: `<name> asked this Mac to update PAIR to 1.5.0. PAIR restarts when running jobs finish.`, then the existing outcome text followed by `<name> asked for this update.` A local request shows no name.
  - Switch: off by default, shown only in the packaged Apple Silicon app, returns to its old position if saving fails, and changes the app record at once. Text: **Allow paired nodes to update PAIR** and `Any paired node can restart PAIR on this Mac into the latest published release. Engines stop during the restart.`
  - Row text for `waiting`: `1.4.0 · Waiting for jobs to finish`.
- [ ] **Step 2: Run** the files with `npx vitest run`. Expected: FAIL.
- [ ] **Step 3: Implement.** Ask the gate every 2 s while waiting. Call `mayContinue` as the last thing before writing the `prepared` record. Write `request.json` before that record.
- [ ] **Step 4: Run again,** plus strict lint, `typecheck`, `dead-code:check` and `service-contracts:check`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(desktop): accept update requests from paired nodes`

### Task 4: Run updates one node at a time

**Files:**
- Create: `services/nvpair-ui-broker/updaterun.go`
- Modify: `services/nvpair-ui-broker/{broker.go,README.md}`
- Test: `services/nvpair-ui-broker/updaterun_test.go`, `services/tests/app_update_test.go`

**Interfaces:**
- Consumes: `engine:remote-update-app`, `requestAppUpdate`, and each node's current `App` record
- Produces:
  - `app:update-nodes` with `{"nodes": [nodeId], "version"}`, answered with the run or an error if one is active
  - `app:get-update-run`, answered `{"run": UpdateRun | null}`; notification `app:update-run` with the run on each change
  - `type UpdateRun struct { ID, Version string; Nodes []UpdateRunNode; Finished bool }`; `type UpdateRunNode struct { NodeID, Name, State, Reason string }`, with camelCase JSON names
  - States: `pending`, `asking`, `updating`, `updated`, `failed`, `not-started`. Extra reasons: `offline`, `timed-out`, `undone`, `busy`, `stopped`.

- [ ] **Step 1: Write failing tests** on a fake clock
  - Order: other nodes by name, this Mac last whatever order was sent, never two at once. Duplicate, unknown and unverified IDs and an empty list are refused before anything is asked.
  - Success: the version is at least the target, no step is reported and the record comes from a verified connection. The new version with `installing` isn't success. `already-current` is.
  - Undone: new version with `installing`, then old version with `failed`. The run ends `undone` and the rest are `not-started`.
  - Failure: refused, `failed` with this request ID, never returns within 10 minutes of the install, and 75 minutes in total. `failed` with another ID is ignored.
  - A node offline for 3 minutes while `downloading` continues. If it was last seen `installing`, or stays away for 10 minutes, it ends `timed-out`.
  - A lost reply is asked again with the same ID, three times in all, 5 s apart. A refusal isn't asked again.
  - Nothing is saved to disk. A new broker has no run.
- [ ] **Step 2: Run in the Linux guest.** Expected: FAIL.
- [ ] **Step 3: Implement** as one goroutine that ends with the broker's context, with injected clock, node lookup and request functions. The record informs only this run.
- [ ] **Step 4: Run again,** plain and with `-race`, and extend the cross-process test with a run of one. Expected: PASS.
- [ ] **Step 5: Commit** `feat(broker): update paired nodes one at a time`

### Task 5: The controls

**Files:**
- Create: `desktop/src/shared/types/update-run.ts`, `desktop/src/shared/utils/update-plan.ts`, `desktop/src/ui/components/NodeList/{NodeUpdateButton,UpdateAllBar}.tsx`
- Modify: `desktop/src/ui/components/NodeList/{NodeList,NodeCardDetails}.tsx`, `desktop/src/electron/service-bridge/{modular-state,modular-supervisor,empty-handlers}.ts`, `desktop/src/shared/types/ipc-channels.ts`
- Test: `desktop/tests/modular/{update-plan,update-controls}.test.ts`

**Interfaces:**
- Consumes: Task 4's requests and notification; `NodeItem.app`
- Produces: `function updatePlan(nodes: NodeItem[], selfId: string, version: string): { update: NodeItem[]; skip: { node: NodeItem; reason: SkipReason }[] }` with `type SkipReason = 'offline' | 'unverified' | 'unknown-version' | 'not-allowed'`. Nodes already on the version are in neither list. This Mac is last in `update`.

- [ ] **Step 1: Write failing tests**
  - `updatePlan`: each reason, order, a node newer than the version, and this Mac without the setting still in `update`.
  - Row button **Update**: only on a verified remote row that is older than the target and allows remote updates. Disabled during any run. Not shown in the browser or on other systems.
  - **Update all**: shown when at least one *other* node can be updated. Its confirmation lists the nodes to update, those skipped with the reason in words, and says engines stop during each restart. Cancel sends nothing.
  - Progress: `Updating 2 of 3: Studio Mac`. End: `All computers are on PAIR 1.5.0.` or `Stopped at Studio Mac: <reason>. Not updated: Mac mini.` Every reason has a sentence.
  - The run reappears after the window is reopened, and clears when the broker restarts. A malformed run is ignored.
- [ ] **Step 2: Run** both files. Expected: FAIL.
- [ ] **Step 3: Implement.** The target is the higher of this Mac's version and the latest version it knows. Reuse `ConfirmModal`.
- [ ] **Step 4: Run again,** plus all desktop checks. Expected: PASS. Take screenshots at 420, 700 and 1100 px in the macOS VM.
- [ ] **Step 5: Commit** `feat(desktop): update paired nodes from the overview`

### Task 6: Try it for real, documents and full check

**Files:**
- Modify: `docs/architecture.mdx`, `docs/getting-started.mdx`, `docs/known-issues.mdx`, `docs/release-readiness.mdx`, `SECURITY.md`, `README.md`, `CHANGELOG.md` (Unreleased), the spec's status line, `services/nvpair-{engine-manager,node-settings,ui-broker}/README.md`, `desktop/docs/services-api.md` (generated)

- [ ] **Step 1: Two packaged copies in the macOS VM,** with the test feed inside the VM. The copy outside `/Applications` asks the installed copy. Check: setting off; a full update from 1.4.0 to 1.4.1 seen from the asking copy; a running job that delays it; turning the setting off during that wait; and a new version that fails its check, is undone, and is then refused.
- [ ] **Step 2: "Update all" on the installed copy,** with the other copy listed as skipped or failing, and once with only itself to update last.
- [ ] **Step 3: Document** what a paired node can and can't cause, the limits from the spec, decisions 2, 3 and 8, and that every Mac needs one update by hand first. Say plainly that it isn't tested between two real Macs.
- [ ] **Step 4: Run everything:** all Go modules plain and with `-race` in the Linux guest, `services/tests` with `lan`, all modules in the macOS VM, the 25 unattended safe-install cases again, and every desktop check including strict lint, licenses and SPDX.
- [ ] **Step 5: Commit** `docs: describe updating paired nodes`

## Not covered

- Updating Windows, Linux or Intel Macs, or a node running only the services.
- A stop button for a run. Quitting PAIR on the starting Mac stops it after the node in progress.
- Holding back new jobs in the last moments before a restart.
- Two real Macs, and a real GitHub release as the source. Both need the owner's approval.
