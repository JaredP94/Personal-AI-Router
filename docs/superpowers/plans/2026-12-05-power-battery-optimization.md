<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Power & Battery Optimization Implementation Plan (5 Phases)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Cut PAIR's idle and background battery drain across the Electron desktop app (`desktop/`) and all 14 Go services (`services/`) without degrading foreground responsiveness or scheduler freshness guarantees.

**Architecture:** Five independently shippable phases moving from highest-impact desktop GPU/IPC fixes (Phases 1–2), to `nvpair-node-info` native `purego` macOS collectors and lease/idle throttling (Phase 3), to shared `clustertrust` / mDNS / SSD write-amplification elimination (Phase 4), and finally Go service polling consolidation and event-driven wakeups (Phase 5).

**Tech Stack:** Electron 42, React, TypeScript, Zustand, Vitest (`desktop/`); Go 1.25 (`CGO_ENABLED=0`), `github.com/ebitengine/purego`, macOS `IOKit` / `CoreFoundation` / `libsystem_notify` (`services/`).

---

## Baseline Measurements (v1.1.1, Commit `5d6c6e22`)

Measured on macOS `27.2.1` (`Darwin 27.2.0`, Apple Silicon M5 Max `ARM64_T6050`) on **Battery Power** (Stage Manager enabled, 0 active jobs, 0 running local engines, 1 paired peer over Tailscale, 25 s steady-state `top` windows + `RUSAGE_CHILDREN` subprocess benchmarks):

- **Background — Visible / Stage Manager (Unfocused)**: `7.96%` 20-process `TIME%` + `+0.75%` hidden transient `ioreg`/`notifyutil` spawns = **~8.71% effective CPU**, **6.90 macOS Energy Impact (`POWER`)**, `2.04 IDLEW/s`, `1,229 CSW/s`, `PAIR-GPU` at `3.28%` CPU (`132–450 MB` Metal oscillation), `PAIR-Renderer-4` at `1.96%`.
- **Foreground — Active & Focused (Overview Idle)**: `6.76%` + `+0.75%` = **~7.51% effective CPU**, **5.96 `POWER`**, `3.24 IDLEW/s`, `1,178 CSW/s`, `PAIR-GPU` at `2.32%` (`88–448 MB`).
- **Background — App Hidden (`Cmd+H` / Tray-only)**: `3.20%` + `+0.75%` = **~3.95% effective CPU**, **2.30 `POWER`**, `0.72 IDLEW/s`, `900 CSW/s`, `PAIR-GPU` at `0.00%` (`50–64 MB`), Go services + `macmon` at `2.92%` (+ `+0.75%` spawns).
- **Idle Disk & Lifecycle Overhead**: `members.json` rewritten to SSD every 30 s (`2,880 writes/day`); `workloads-history.json` rotated & rewritten identically every 5 min (`288 writes/day`); all 14 Go services killed & respawned on every macOS sleep/wake (`powerMonitor` absent around 45 s silence watchdog).
- **Baseline Reference Worker**: `nvpair-node-settings` accumulated **0.02 s CPU** over 23 minutes (`0.4–0.6 CSW/s`).

## Global Constraints

- **`CGO_ENABLED=0` everywhere** (`desktop/scripts/build-modular-binaries.ts`): macOS native API replacements must use `github.com/ebitengine/purego` (already in `services/nvpair-node-info/go.mod`), with zero new Go or npm dependencies and no `THIRD_PARTY_NOTICES.md` churn.
- **Scheduler freshness budget stays ≤ 10 s**: any idle backoff in `nvpair-node-info`, `nvpair-node-scanner`, or `nvpair-manual-nodes` wakes immediately when `telemetry/set-scheduling-demand` becomes active or a local workload starts. Windows keeps its existing collector.
- **Disk-authoritative cluster trust**: `clustertrust.Mesh` remains authoritative from on-disk state; caching/backoff must preserve cluster join/leave convergence.
- **Approved Design Decisions**:
  1. **Phase 3 `macmon` in `ModeIdle`**: stop `macmon` completely when idle (0% idle CPU, preserving `"macmon": "available"` while paused), and restart immediately via the `wake` channel when entering `ModeInteractive`.
  2. **Phase 3 remote peer `X-NVPAIR-Poll: foreground` on battery**: cap remote `foreground` polls to `IdleInterval` (10 s) when this host is on battery power unless local UI is focused or a local workload/scheduling lease is active.
- **Repo Conventions & Gates**:
  - Two-line SPDX header on every file (`node scripts/spdx-headers.mjs`).
  - TypeScript: no `as` casts, no `any`, no `unknown` in signatures, `@/` imports across directories, static imports only, zero unused exports (`cd desktop && npm run dead-code:check`).
  - Run `make check`, `make test`, `cd desktop && npm run dead-code:check`, and `cd desktop && npm run service-contracts:check` (whenever IPC/HTTP changes).
  - Bump modified Go component versions in `services/versions.json` (only in phases that modify Go binaries).
  - Sign off every commit (`git commit -s`).
  - Re-run the 3-state macOS live power benchmark after each phase lands.

---

## Phase 1 — Desktop GPU, Stage Manager Polling, & Renderer IPC Hygiene (`desktop/` only)

**Target**: Eliminate `PAIR-GPU` Metal/blur thrash (`132–450 MB`), stop Stage Manager unfocused polling at `2 s`, eliminate 7-message IPC amplification per telemetry tick, unmount hidden SVG line charts, and gate Electron production debug flags.

- [x] **Task 1.1: `GpuRadialChartSvg` focus-gated / no-op-safe RAF, remove per-frame SVG blur filter, remove forced `#root` GPU layer**
  - Modify: `desktop/src/ui/components/GpuRadialChartSvg.tsx`, `desktop/src/ui/styles/index.css`
  - Test: `desktop/tests/modular/gpu-radial-chart-focus.test.ts`
  - Details: Gate `requestAnimationFrame` on `useWindowFocused()` and `!document.hidden`; short-circuit when values are unchanged or already settled (`<= 0.5`); remove `<filter><feGaussianBlur /></filter>` and `glowMask` in favor of unblurred soft outer stroke; remove `transform: translateZ(0); backface-visibility: hidden;` from `#root`.
  - Verify: `cd desktop && npx vitest run tests/modular/gpu-radial-chart-focus.test.ts tests/modular/NodeChartLegend-NodePerformance-radial-TrayNodeRow.test.ts`

- [x] **Task 1.2: Three-tier window-state polling (`focused` 2 s / `unfocused` 15 s / `hidden` 30 s) in `node-info-poller.ts`**
  - Modify: `desktop/src/shared/constants/modular-runtime.ts`, `desktop/src/electron/service-bridge/node-info-poller.ts`, `desktop/src/electron/window.ts`
  - Test: `desktop/tests/modular/node-info-poll-intent.test.ts`, `desktop/tests/modular/node-info-poll-cycle.test.ts`
  - Details: Add `MODULAR_NODE_INFO_UNFOCUSED_POLL_INTERVAL_MS = 15_000`; replace `hasVisibleUiWindow()` with `currentUiPollTier()` (`'focused' | 'unfocused' | 'hidden'`); send `X-NVPAIR-Poll: foreground` only when `'focused'`; export `rescheduleNodeInfoPoller()` for `blur`/`hide`/`minimize` and keep `wakeNodeInfoPoller()` for `focus`/`show`/`restore`.
  - Verify: `cd desktop && npx vitest run tests/modular/node-info-poll-intent.test.ts tests/modular/node-info-poll-cycle.test.ts tests/modular/window-reveal-stall.test.ts`

- [x] **Task 1.3: Decouple live telemetry from structural node upserts & add store equality guards**
  - Modify: `desktop/src/electron/service-bridge/modular-state.ts`, `desktop/src/ui/stores/engine-status.store.ts`, `desktop/src/ui/stores/engine-models.store.ts`, `desktop/src/ui/stores/discovered-nodes.store.ts`
  - Test: `desktop/tests/modular/modular-state-gpu-metrics.test.ts`, `desktop/tests/modular/store-equality-guards.test.ts`
  - Details: Compare topology-only fields (`sameNodeTopology`) in `mergeNodeInfoResponse()` so live CPU/GPU/VRAM/RAM/sensor changes emit only `metrics:update`; add explicit equality guards to `useEngineStatusStore`, `useEngineModelsStore`, and `useDiscoveredNodesStore`.
  - Verify: `cd desktop && npx vitest run tests/modular/modular-state-gpu-metrics.test.ts tests/modular/modular-state-sensors.test.ts tests/modular/store-equality-guards.test.ts tests/modular/engine-state.test.ts`

- [x] **Task 1.4: Unmount collapsed `<NodePerformance>` and `<NodeSensors>` in `NodeCardDetails.tsx`**
  - Modify: `desktop/src/ui/components/NodeList/NodeCardDetails.tsx`
  - Test: `desktop/tests/modular/node-sensors.test.ts` (or dedicated collapsed-mount test)
  - Details: Conditionally mount `<NodePerformance>` only when `isExpanded && metricsReady` and `<NodeSensors>` only when `isSensorsExpanded`.
  - Verify: `cd desktop && npx vitest run tests/modular/node-sensors.test.ts tests/modular/inference-metrics-rendering.test.ts tests/modular/peer-verification-rendering.test.ts`

- [x] **Task 1.5: Gate production Electron debug switches & slow hidden event-loop monitor**
  - Modify: `desktop/src/electron/main.ts`, `desktop/src/electron/window.ts`, `desktop/src/electron/event-loop-monitor.ts`
  - Test: `desktop/tests/modular/event-loop-monitor.test.ts`
  - Details: Gate `--enable-logging`, `--disable-http-cache`, and `devTools = true` behind `is.dev || process.env.NVPAIR_DEBUG_ELECTRON === '1'`; convert `event-loop-monitor.ts` to adaptive `setTimeout` (`500 ms` while a window is visible and unminimized, `2_000 ms` when hidden).
  - Verify: `cd desktop && npm run lint && npm run typecheck && npm run test:unit && npm run dead-code:check && npm run service-contracts:check` and `node scripts/spdx-headers.mjs`.

---

## Phase 2 — Electron Power Lifecycle & Lazy Tray Renderer (`desktop/` only)

**Target**: Eliminate full 14-process broker/worker restarts on macOS sleep/wake, adapt polling on battery and lock-screen, and remove the always-hot hidden Tray Renderer (`PAIR-Renderer-5`, ~38 MB RSS, doubled 5 s RPCs).

- [x] **Task 2.1: Sleep/wake-safe broker silence watchdog (`powerMonitor`)**
  - Modify: `desktop/src/electron/service-bridge/json-rpc-subprocess.ts`, `desktop/src/electron/service-bridge/modular-supervisor.ts`
  - Details: Pause/clear `silenceTimer` on `powerMonitor` `'suspend'`, re-arm cleanly with a fresh 45 s deadline on `'resume'` and verify broker health/`broker:resync` without killing/respawning all 14 Go processes.
- [x] **Task 2.2: Screen-lock & battery-state polling adaptation**
  - Create: `desktop/src/electron/power-state.ts`
  - Modify: `desktop/src/electron/service-bridge/node-info-poller.ts`, `desktop/src/electron/service-bridge/broadcaster.ts`
  - Details: Subscribe to `powerMonitor` `lock-screen`/`unlock-screen` and `on-battery`/`on-ac`; treat locked screen as `'hidden'`, widen unfocused/hidden polling intervals on battery (`30 s` unfocused / `60 s` hidden), suppress disposable `metrics:update` pushes to hidden/minimized windows in `broadcaster.ts` while preserving discrete invite and terminal operation events (and waking the hardware poller on show/restore without a destructive `state:request-refresh`).
- [x] **Task 2.3: Lazy tray window & scoped tray renderer initialization**
  - Modify: `desktop/src/electron/tray.ts`, `desktop/src/electron/window.ts`, `desktop/src/ui/main.tsx`, `desktop/src/ui/stores/metrics.store.ts`
  - Details: Defer `createTrayWindow()` until first tray icon click (and destroy after an idle hidden grace period); skip full 15-store init and the 5 s `metrics:get-node-metrics` RPC poll in tray mode.
- [x] **Phase 2 Verification**: `node scripts/spdx-headers.mjs`, `cd desktop && npm run lint && npm run typecheck && npm run test:unit && npm run dead-code:check && npm run service-contracts:check`, plus live wake/tray benchmark.

---

## Phase 3 — `nvpair-node-info`: Purego Native macOS Collectors, True Idle Throttling, & Battery-Safe Leases (`services/nvpair-node-info/`)

**Target**: Eliminate 86,400 subprocess spawns/day (`/usr/sbin/ioreg` + `/usr/bin/notifyutil`), stop `macmon` in `ModeIdle`, wire `runSystem()`/`runDirect()` to `SamplingPolicy`, cap remote `foreground` leases on battery, and remove double JSON encoding.

- [x] **Task 3.1: In-process `purego` IOKit & `libsystem_notify` collectors (`CGO_ENABLED=0`)**
  - Modify: `services/nvpair-node-info/{go.mod,gpu_darwin.go,ioreg_parse.go,sensors_darwin_arm64.go}`
  - Details: Promote `github.com/ebitengine/purego` to direct dependency; replace `/usr/sbin/ioreg` with `IOKit.framework` + `CoreFoundation.framework` (`IOServiceMatching("IOAccelerator")`, `IOServiceGetMatchingServices`, `IORegistryEntryCreateCFProperties`, `IORegistryEntryGetRegistryEntryID`, explicit `CFRelease`/`IOObjectRelease`); replace `/usr/bin/notifyutil` with `libsystem_notify.dylib` (`notify_register_check` + `notify_get_state`).
- [x] **Task 3.2: Wire `runSystem()` & `runDirect()` to `SamplingPolicy` and remove double JSON encode**
  - Modify: `services/nvpair-node-info/{stats_darwin.go,sensors_darwin_arm64.go,main.go,metadata.go}`
  - Details: Replace hardcoded 2 s tickers in `runSystem()` and `runDirect()` with `SamplingPolicy.Interval()` + wake signal; write metadata fields directly before a single `json.Marshal` per `/v1/node-info` request.
- [x] **Task 3.3: Event-driven `macmonSupervisor` & complete suspension in `ModeIdle`**
  - Modify: `services/nvpair-node-info/{macmon_supervisor.go,sampling.go,sensors.go}`
  - Details: Replace 1 s `CheckEvery` polling ticker with mode-change wake channel + dynamic `3 * interval` stall timer; stop `macmon` child cleanly in `ModeIdle` (preserving `"macmon": "available"` status while paused) and restart immediately when mode rises to `ModeInteractive` / `ModeScheduling`.
- [x] **Task 3.4: Battery-safe remote peer `foreground` lease cap**
  - Create: `services/nvpair-node-info/power_darwin.go` (purego `IOPSCopyPowerSourcesInfo` / `IOPSGetProvidingPowerSourceType`, cached)
  - Modify: `services/nvpair-node-info/{sampling.go,main.go,README.md}`
  - Details: Cap non-loopback `X-NVPAIR-Poll: foreground` requests to `IdleInterval` (10 s) when on battery power unless local UI is focused or local workload/scheduling demand is active.
- [x] **Phase 3 Verification**: Bump `nvpair-node-info` in `services/versions.json`, `cd services/nvpair-node-info && go test -race ./...`, `make check && make test`, verify 0 `ioreg`/`notifyutil` spawns and `macmon` exit in `ModeIdle`.

---

## Phase 4 — Cross-Cutting Shared Infra & Idle SSD Write Fixes (`services/shared/`, `cluster-manager`, `ui-broker`, all workers)

**Target**: Bring all idle proxies + `errors` + `workload-manager` toward the `nvpair-node-settings` `0.02 s` baseline, fix both idle SSD write bugs (`members.json` 30 s + `workloads-history.json` 5 m), and remove the 500 ms mDNS deadline spin.

- [x] **Task 4.1: `clustertrust` stat-fingerprint fast path & cached `PeerRecordID`**
  - Modify: `services/shared/clustertrust/{clustertrust.go,mesh.go,membership.go,watch.go}`
  - Details: Cache stat fingerprints (`mtime`, `size`, `ino`) for `trusted/`, `node.crt`, and `admission.json` so unchanged refreshes do zero `ReadDir`/`ReadFile`/`json.Unmarshal`; cache parsed leaf validity window & `PeerRecordID` binding hashes so `PeerRecordID()` avoids `x509.ParseCertificate()`; widen `RefreshInterval` from `2 s` to `10 s` with immediate refresh on auth error or `cluster:changed` hint.
- [x] **Task 4.2: Fix `nvpair-cluster-manager` 30 s `members.json` SSD write bug**
  - Modify: `services/nvpair-cluster-manager/{addresses.go,roster_http.go,invite_expiry.go}`
  - Details: Exclude timestamp-only `LastSuccess` refreshes from dirty-check/persistence (rate-limit `LastSuccess` disk flushes to >= 1 h unless IP/port/candidate order changed); cache `localRosterAddresses` via `netmon`; arm `inviteExpiryLoop` only while active invites/sessions exist.
- [x] **Task 4.3: Fix `nvpair-ui-broker` 5 m unconditional `workloads-history.json` rewrite/rotation**
  - Modify: `services/nvpair-ui-broker/{broker.go,workloadmanager_test.go}` (and history store helper)
  - Details: Persist/rotate `workloads-history.json` only when a dirty flag/sequence indicates workload history changed.
- [x] **Task 4.4: Remove 500 ms mDNS `SetReadDeadline` spin**
  - Modify: `services/shared/mdns/responder.go`
  - Details: Remove `_ = udpConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))` (existing `context.AfterFunc` closes `udpConn` on cancel).
- [x] **Phase 4 Verification**: Bump modified Go components in `services/versions.json`, run `make check && make test`, and verify `members.json` / `workloads-history.json` mtimes remain static while idle.

---

## Phase 5 — Service Polling Consolidation & Event-Driven Idle Hygiene (`services/`)

**Target**: Eliminate remaining broker ↔ `engine-manager` RPC storms, 20–26/min `.gguf` sweeps, 1 s mTLS keepalives, unthrottled 2 s idle telemetry loops, 1 s `scheduleLoop`, 5 s self-answering mDNS loops, and 13 staggered health tickers.

- [x] **Task 5.1: Broker ↔ `nvpair-engine-manager` caching & change-driven pushes**
  - Modify: `services/nvpair-engine-manager/{models.go,stream.go,...}`, `services/nvpair-ui-broker/{enginesettings.go,advertiser.go}`
  - Details: Cache `modelsResult()` with event + `.gguf` directory mtime invalidation; lengthen `streamSettings` mTLS keepalive from `1 s` to `10 s` (staying inside pre-upgrade 15 s watchdogs while cutting idle writes 10×; new consumers use `20 s`); replace broker's 2 s `refreshEngineSettings` and 4× 5 s unconditional `node/set-local-backend` pushes with state-change diffs + 30 s backstop.
- [x] **Task 5.2: Demand-driven idle telemetry & discovery cleanup (`node-scanner` & `manual-nodes`)**
  - Modify: `services/nvpair-manual-nodes/{manager.go,spec.md,README.md}`, `services/nvpair-node-scanner/daemon.go`
  - Details: Slow `/v1/node-info` loops from `2 s` to `15 s` when `schedulingDemand == false` (waking immediately when `telemetry/set-scheduling-demand` sets `active: true`); keep scheduling demand active when `workloads.HasActive() || len(schedulerNodes()) > 1` so competing idle destinations keep telemetry within the 10 s freshness bound for first placement while a lone idle node drops to 15 s background peeks / 10 s `node-info` idle; exclude `MSSince` from structural `node/updated` comparisons in `nvpair-manual-nodes`; deduplicate `nvpair-node-scanner`'s back-to-back `/v1/models` self-fetch, merge its 3 `netmon.Watch` sockets into 1, and widen steady-state mDNS browse from `5 s` to `30 s`. After a missed scan the browser keeps the 5 s retry interval so eviction and empty-scan grace do not stretch sixfold.
- [x] **Task 5.3: Event-driven `job-scheduler`, `errors`, `workload-manager`, & `ui-broker` fan-out**
  - Modify: `services/nvpair-job-scheduler/schedule.go`, `services/nvpair-errors/peersync.go`, `services/nvpair-workload-manager/manager.go`, `services/nvpair-ui-broker/{node_metrics.go,relay/relay.go,supervisor.go,telemetry.go}`
  - Details: Replace `job-scheduler`'s 1 s ticker with a one-shot timer armed only when jobs or fresh telemetry exist; suppress idle `scheduler:telemetry` where it cannot affect placement (fewer than two eligible nodes) and volatile-only `discovery:nodes` broker fan-out; preserve fresh pre-placement ranking when destinations compete; skip `nvpair-errors` 30 s empty-snapshot mTLS POSTs; remove `workload-manager`'s vestigial 5 s `discoveryLoop`; make broker `runNodeMetricsPush` dirty-driven; coalesce 13 `worker/health` tickers into one synchronized 30 s sweep.
- [x] **Phase 5 repository verification**: Bump modified Go components in `services/versions.json`; run `cd desktop && npm run service-contracts:check`, `make check && make test`, and `cd desktop && npm run dead-code:check`.
  - On the development Mac, `make check` passed (107 files, 1,047 desktop tests). The installed app initially occupied ports required by eight cross-process tests. With PAIR stopped, the unfiltered `make test` passed on the pre-publication candidate (`services/tests`: 519.247 s). The normal gate does not enable opt-in live-engine tests or list individual environment skips.
- [x] **Phase 5 live power comparison** (not established by unit tests): Run the packaged candidate on battery with Stage Manager enabled, one paired peer, no jobs and no local engines. Verify the process tree and listening ports belong to the candidate, not the installed v1.1.1 app. Measure focused Overview, visible/unfocused Overview and hidden/tray-only separately. Allow at least 60 seconds for the idle tier and tray grace before sampling. For each state run `top -l 6 -s 5` with one `-pid` per descendant plus the app PID and `-stats pid,command,cpu,time,power,idlew,csw,mem`. Record the process set at both ends, discard the initial instantaneous counters, compare CPU-time deltas and wakeups over the same 25-second window, and flag process churn. Report Energy Impact as an index, not watts. Restore the original app and window state after the run.

### Packaged foreground and background measurements — 2026-12-05

Historical v1.1.1 baseline (`5d6c6e22`) versus the stacked Phases 1–5 candidate (before publication redaction), on the same M5 Max Mac on battery with Stage Manager enabled. CPU here is observed process-tree CPU time, **excluding** the baseline's separate 0.75% transient-child estimate. These are individual 25-second samples, not a battery-runtime test or a Phase 5-only comparison.

| UI state | CPU %, baseline → candidate | macOS `POWER`, baseline → candidate | Idle wakeups/s, baseline → candidate | Context switches/s, baseline → candidate |
| --- | ---: | ---: | ---: | ---: |
| Hidden | 3.20 → 0.80 | 2.30 → 0.26 | 0.72 → 0.04 | 900 → 229 |
| Unfocused, unhidden in Stage Manager | 7.96 → 1.16 | 6.90 → 0.74 | 2.04 → 0.20 | 1,229 → 310 |
| Focused Overview | 6.76 → 5.24 | 5.96 → 3.90 | 3.24 → 0.08 | 1,178 → 604 |

For each completed sample the benchmark checked the candidate executable path, listener ownership, battery power, and active/hidden window state. Both background runs had 18 processes and no `macmon` child. The focused repeat had 19, including `macmon`; a macOS activation observer detected no focus loss during the 60 s settle and 25 s sample. The display was kept awake for that run. Each process set was unchanged across all six `top` readings. After the benchmark, the installed app again owned ports 11434, 14318, 14320 and 14322, and focus was returned to the prior app.

**Post-remediation update:** The measurements above were captured prior to the post-review remediation commits (which restore active scheduling demand when two or more eligible destinations compete while idle, lower the remote settings keepalive to `10 s` for rolling-upgrade compatibility, harden workload-history rotation pruning and `clustertrust` stamp settlement, and fix desktop hidden-window delivery and invite bootstrap ordering). Post-remediation repository verification passed on the merged public stack (`make check`, 108 desktop test files / 1,048 tests, `dead-code:check`, `service-contracts:check`, and Go tests including `-race` across all modified service modules).

### Post-remediation background measurements — 2026-12-05

Re-measured from the packaged post-remediation `perf/power-public-5-services-polling` (`8ac3490f`) candidate on the same M5 Max Mac on battery (`60%`, discharging) with Stage Manager enabled, one paired peer, no active workloads, and no local engines (display kept awake via `caffeinate -d`; 60 s settle and 25 s `top -l 6 -s 5` window per state).

| UI state | CPU %, baseline → pre-remediation → post-remediation | macOS `POWER`, baseline → pre-remediation → post-remediation | Idle wakeups/s, baseline → pre-remediation → post-remediation | Context switches/s, baseline → pre-remediation → post-remediation |
| --- | ---: | ---: | ---: | ---: |
| Hidden | 3.20 → 0.80 → 0.92 | 2.30 → 0.26 → 0.54 | 0.72 → 0.04 → 0.08 | 900 → 229 → 279 |
| Unfocused, unhidden in Stage Manager | 7.96 → 1.16 → 1.96 | 6.90 → 0.74 → 1.34 | 2.04 → 0.20 → 0.04 | 1,229 → 310 → 381 |

Both post-remediation background samples had 19 stable processes with zero process churn (`churn: set()`), verified candidate binary ownership, and verified listening ports (`14318`, `14320`, `14322`). Unlike the pre-remediation run (18 processes), `macmon` remained active (`0.28%` CPU / `0.20` `POWER` in hidden; `0.24%` CPU / `0.20` `POWER` in unfocused) because one paired peer gives two scheduler-eligible destinations, keeping `2 s` `X-NVPAIR-Poll: scheduling` polls and `nvpair-node-info` `ModeScheduling` (`5 s`) active. Focused Overview was not re-measured in this pass. After the run, the installed app again owned ports `11434`, `14318`, `14320`, and `14322`.

### Phase 6 idle follow-up background measurements — 2026-12-05

Re-measured from the packaged `perf/power-public-6-idle-followups` (`c140de9c`) candidate on the same M5 Max Mac on battery (`88%`, discharging) with Stage Manager enabled, one paired peer, no active workloads, and no local engines (display kept awake via `caffeinate -d`; 60 s settle and 25 s `top -l 6 -s 5` window per state).

| UI state | CPU %, baseline → PR #96 → Phase 6 | macOS `POWER`, baseline → PR #96 → Phase 6 | Idle wakeups/s, baseline → PR #96 → Phase 6 | Context switches/s, baseline → PR #96 → Phase 6 |
| --- | ---: | ---: | ---: | ---: |
| Hidden | 3.20 → 0.92 → 0.80 | 2.30 → 0.54 → 0.30 | 0.72 → 0.08 → 0.08 | 900 → 279 → 236 |
| Unfocused, unhidden in Stage Manager | 7.96 → 1.96 → 1.56 | 6.90 → 1.34 → 1.08 | 2.04 → 0.04 → 0.00 | 1,229 → 381 → 318 |

Both Phase 6 background samples had 18 stable processes with zero process churn (`churn: set()`), verified candidate binary ownership, verified listening ports (`14318`, `14320`, `14322`), and no `macmon` child: gating `macmon` to `ModeInteractive` removed its `0.28%`/`0.24%` CPU and `0.20` `POWER` overhead even while one paired peer kept `ModeScheduling` active. Between `8ac3490f` and `c140de9c`, `nvpair-engine-manager` dropped from `0.16%` CPU / `0.10` `POWER` / `62.7/s` csw to `0.08%` / `0.06` / `44.1/s` (hidden) and from `0.20%` / `0.14` / `72.6/s` to `0.16%` / `0.10` / `60.8/s` (unfocused); `nvpair-manual-nodes` context switches dropped from `40.9/s` to `37.6/s` (hidden) and `46.9/s` to `37.7/s` (`0.12% → 0.08%` CPU, unfocused); and in unfocused mode `PAIR` + `PAIR Helper (Renderer)` dropped from `22.1 + 12.7/s` csw (`0.20% + 0.24%` CPU, `0.14 + 0.20` `POWER`) to `12.4 + 11.2/s` csw (`0.20% + 0.20%` CPU, `0.14 + 0.14` `POWER`). Focused Overview was not re-measured in this pass. After the run, the installed app again owned ports `11434`, `14318`, `14320`, and `14322`.
