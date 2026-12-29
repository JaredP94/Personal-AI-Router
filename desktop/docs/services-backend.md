<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Services Backend Integration

The `services/` tree is Personal AI Router's backend and the source of truth for
service behavior. It lives as a sibling directory in this monorepo, and Personal
AI Router builds its bundled binaries directly from that source.

Personal AI Router does not reimplement backend behavior in TypeScript. Electron main owns
process startup, translates JSON-RPC into the stable frontend contract, and
projects backend notifications into renderer state.

Model inventory carries the additive `downloadErrorsByEngine` map through verified
manual peers, scanner enrichment and broker discovery. The fixed llama.cpp code
`cache_unavailable` becomes an engine-scoped `EngineModels.downloadError`; only
llama.cpp's installed-models panel shows “Couldn't read llama.cpp's downloaded
models”. No filesystem errors are displayed, no other engine is marked down,
and the next successful cache read clears the message.

## Runtime ownership

`nvpair-ui-broker` is the only backend process Electron starts directly. The
broker supervises every worker and relays its control plane.

| Binary                    | Runtime role                                              |
| ------------------------- | --------------------------------------------------------- |
| `nvpair-ui-broker`        | Worker supervision and relay                              |
| `ollama-proxy`            | Ollama-compatible routing proxy with cluster-mTLS ingress |
| `lmstudio-proxy`          | LM Studio routing proxy with cluster-mTLS ingress         |
| `omlx-proxy`              | oMLX routing proxy with cluster-mTLS ingress              |
| `llamacpp-proxy`          | llama.cpp routing proxy with cluster-mTLS ingress         |
| `nvpair-node-scanner`     | Discovery and node announcement                           |
| `nvpair-node-info`        | Node metadata and telemetry                               |
| `nvpair-manual-nodes`     | User-managed node entries                                 |
| `nvpair-workload-manager` | Workload replication                                      |
| `nvpair-errors`           | Error registry and peer sync                              |
| `nvpair-node-settings`    | Persisted node settings                                   |
| `nvpair-engine-manager`   | Engine lifecycle and model operations                     |
| `nvpair-cluster-manager`  | Pairing, trust, and membership                            |
| `nvpair-job-scheduler`    | Node-wide routing priority                                |
| `nvpair-tui`              | Bundled standalone terminal client                        |
| `nvpair-app-updater`      | Unsupervised macOS app installation and recovery helper   |

The runtime inventory and ownership flags live in
`src/shared/constants/modular-binaries.ts`. Product and component versions live
only in `services/versions.json` and are rendered into `docs/services-api.md` by
`service-contracts:write` — do not restate version numbers in this document.

```mermaid
flowchart TB
    Electron["Electron ModularSupervisor"]
    Broker["nvpair-ui-broker"]
    Scanner["nvpair-node-scanner"]
    NodeInfo["nvpair-node-info"]
    Proxies["ollama-proxy / lmstudio-proxy / omlx-proxy / llamacpp-proxy"]
    Engines["nvpair-engine-manager"]
    Cluster["nvpair-cluster-manager"]
    Settings["nvpair-node-settings"]
    Manual["nvpair-manual-nodes"]
    Workloads["nvpair-workload-manager"]
    Errors["nvpair-errors"]
    Scheduler["nvpair-job-scheduler"]

    Electron <-->|"stdio JSON-RPC"| Broker
    Broker --> Scanner
    Broker --> NodeInfo
    Broker --> Proxies
    Broker --> Engines
    Broker --> Cluster
    Broker --> Settings
    Broker --> Manual
    Broker --> Workloads
    Broker --> Errors
    Broker --> Scheduler
```

Optional workers are non-fatal at runtime, but a normal build produces every
binary from the `services/` source.

## Electron integration

The main integration points are:

| Responsibility                                                     | File                                                 |
| ------------------------------------------------------------------ | ---------------------------------------------------- |
| Process startup, broker flags, subscriptions, notification routing | `src/electron/service-bridge/modular-supervisor.ts`  |
| JSON-RPC stdio framing                                             | `src/electron/service-bridge/json-rpc-subprocess.ts` |
| Logical invoke handlers                                            | `src/electron/service-bridge/empty-handlers.ts`      |
| Node, engine, workload, and error projection                       | `src/electron/service-bridge/modular-state.ts`       |
| Node telemetry polling                                             | `src/electron/service-bridge/node-info-poller.ts`    |
| Runtime binary inventory                                           | `src/shared/constants/modular-binaries.ts`           |
| Backend-coupled defaults                                           | `src/shared/constants/modular-runtime.ts`            |
| Frontend channel contract                                          | `src/shared/types/ws-channels.ts`                    |

After the broker emits `app:ready`, Electron subscribes to discovery, proxy,
engine, workload, cluster, and error relays. The bridge then emits renderer push
events from backend notifications.

Connector readiness follows the broker contract: `app:ready` establishes the
service connection, while Ollama, LM Studio, and oMLX proxy readiness remains an
asynchronous capability signal. Personal AI Router waits up to the canonical
startup deadline in `src/shared/constants/modular-runtime.ts` for
`app:ready`; an outright failure or stalled broker startup is surfaced in
Settings > Service with retry and log access. If a stalled broker reports ready
later, the connector transitions to connected without spawning a second broker.

### Direct HTTP exception

The broker does not expose rich node telemetry over JSON-RPC. Electron therefore
polls each healthy discovered node's advertised `/v1/node-info` endpoint every
two seconds with a visible UI or every 30 seconds when hidden/minimized, merging
CPU, memory, GPU, and VRAM data into `metrics:update`. Consecutive failures back
off to a 30-second cap and reset on success. Local hardware GPU sampling is
lease-driven via `X-NVPAIR-Poll` request headers (`foreground`, `scheduling`,
`background`) and broker demand signaling (`stats/set-demand`), relaxing from
2-second interactive sampling to 5-second scheduling sampling and 10-second idle
sampling on macOS and Linux (Windows retains its native 1-second collector).
1-second collection timeouts and proven <= 8.5-second decision-point age strictly
preserve the scheduler's 10-second freshness budget.
Those renderer snapshots are display-only. Independently, the backend scanner
samples a compact maximum-GPU utilization value on the same healthy cadence,
with the same capped failure backoff, and sends it through the broker to the
scheduler. Separately, manual nodes deliver `node/telemetry` every ~2 seconds with
honest sample age, decoupled from 10-second topology probes.

All other service control flows through broker JSON-RPC. Engine proxy HTTP is
reserved for inference clients.

### Relay recovery and observability boundaries

Relay protocol v2 requires stamped notifications (`epoch`, `seq`) and unstamped
requests/responses. Broker epoch/resync payloads report `protocol: 2`. Both Go codecs
and the desktop parser enforce canonical envelope structure: duplicate and case-variant
reserved members are rejected as recoverable decode errors (tested against
`services/shared/jsonrpc/testdata/envelope-conformance.jsonl`). Desktop decodes
`seq` losslessly as `bigint`. Malformed frames are dropped without resetting the
45-second inbound-silence deadline. On an envelope protocol mismatch, desktop
fails pending calls, terminates the subprocess, and reports a supervisor crash
with `{ protocolMismatch: true }` without reconnecting. The legacy `broker:epoch`
params fallback has been removed. Epoch changes drive per-domain snapshot hydration,
not sequence-gap polling. Broker heartbeats every 15 seconds support a 45-second
inbound-silence deadline and frontend-owned recovery. This is not per-worker hang detection.

Worker health is independently broker-owned: `worker/health` probes every 30 s
with a 5 s deadline; two failures degrade, three restart eligible workers only.
Engine-manager and the four proxies never auto-restart on a hang. Optional
initial spawn failures share the bounded crash/hang budget, while missing default
binaries remain `missing` until explicit retry. The bridge hydrates
`workers:get-status` on every epoch, replaces rows on full `workers:update`
snapshots, and relays `workers:restart {name}`. Settings → Service → Workers
shows all thirteen, attempts and last errors, including "Not responding — restart
manually" where applicable. Engine-manager and proxy restarts ask for
confirmation. No health/retry policy is duplicated in TypeScript; see the
[broker contract](../../services/nvpair-ui-broker/README.md#worker-lifecycle-registry).

Telemetry configuration is managed by `nvpair-node-settings` (`settings/get-telemetry-config`)
and reconciled into proxies dynamically by `nvpair-ui-broker` via `telemetry/configure`.
Proxies start with tracing disabled; environment variables (`PAIR_TELEMETRY_*`, `OTEL_*`)
are not evaluated. Tracing is strictly local, exporters dial `127.0.0.1:<collectorPort>`,
serving nodes record no peer spans, and no trace context crosses nodes. See
[Security](../../SECURITY.md#opentelemetry-and-phoenix-boundaries-and-privacy-controls) for
consent policies, loopback-only Arize Phoenix deployment, and trace storage purge.

## Current domain routing

| Backend notification                                                                 | Personal AI Router handling                                                                                                     | Renderer push                                              |
| ------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------- |
| `app:ready`                                                                          | Complete broker startup and refresh snapshots                                                                                   | `state:request-refresh`                                    |
| `discovery:nodes-changed`                                                            | Replace discovery snapshot and diff nodes                                                                                       | `discovery:nodes-changed`, `nodes:upsert`, `nodes:remove`  |
| `proxy:ready` / `lmstudio-proxy:ready` / `omlx-proxy:ready` / `llamacpp-proxy:ready` | Record engine proxy port                                                                                                        | `engines:state-changed`                                    |
| proxy `node/*`                                                                       | Update per-engine node presence; the advertised port is the peer's promoted proxy port (not the engine's private loopback port) | node and engine pushes                                     |
| `engine:ready` / `engine:state-changed`                                              | Update engine facts and models                                                                                                  | `engines:state-changed`                                    |
| `engine:install-progress` / `engine:remote-progress`                                 | Update operation progress                                                                                                       | engine progress pushes                                     |
| `errors:update`                                                                      | Replace the error snapshot                                                                                                      | `errors:update`                                            |
| `cluster:invite-received`                                                            | Parse inbound invite                                                                                                            | `cluster:invite-received`                                  |
| `cluster:invite-failed`                                                              | For a cached inbound invite only, forward the terminal reason before pruning the pending set                                    | `cluster:invite-failed`, `cluster:pending-invites-changed` |
| `cluster:invite-canceled` / `cluster:invite-expired`                                 | Prune the canceled or timed-out inbound invite from the authoritative set                                                       | `cluster:pending-invites-changed`                          |
| `cluster:identity-changed`                                                           | Persist local identity                                                                                                          | `connection:cluster-identity`                              |
| `nodes:changed`                                                                      | Replace membership snapshot                                                                                                     | `nodes:changed`                                            |
| `workloads:upsert` / `workloads:remove`                                              | Update workload catalog                                                                                                         | workload pushes                                            |

`nvpair-job-scheduler` combines queued and running work across all three engines with
a smoothed 0–3 pressure from the busiest GPU. Invalid, missing, or
older-than-10-second telemetry receives neutral pressure. It emits
`schedule:priority` with order, pending count, and pressure; the broker applies
each snapshot to the matching proxy through `node/set-priority`
(generation-ordered so a stale async call cannot overwrite a newer snapshot,
and re-pushed when a proxy respawns). Each proxy atomically minimizes
`pending + gpuPressure + localReservations`, so simultaneous requests account
for one another before workload feedback arrives. None of this internal
scheduling traffic is forwarded to Personal AI Router.

## Engine lifecycle behavior

`nvpair-engine-manager` owns installed/running state, persisted engine ports,
model operations, and desired engine state across app restarts.

The backend emits terminal lifecycle state and install progress. Personal AI Router maintains
one centralized pending-action layer so controls respond immediately while
waiting for authoritative state. Pending state clears on matching engine state,
progress, or error pushes.

Local engine operations include install, start, stop, uninstall, update, port
changes, and model actions. Remote cluster operations use the engine manager's
remote control surface where supported.

`engine:stop` (and its cluster `ec` equivalent) reclaims an orphan a prior run
left on the engine's own managed port, terminating it only when that PID is
running the binary NVPAIR manages. A genuinely foreign listener on a different
port is declined with an actionable error, but the user's OFF intent is still
persisted. Personal AI Router therefore treats the saved desired state as authoritative and
surfaces a stop error as guidance, not as proof the OFF choice was lost.

Stopping a managed engine sends one stop signal and then waits for the process
to exit, with no timeout — there is no grace-then-force escalation. On Unix that
signal is SIGTERM to the process group (graceful, never escalated to SIGKILL);
on Windows it is `taskkill /T /F`, because the windowless engines NVPAIR spawns
cannot receive a graceful (non-`/F`) close. A forced PID kill survives only in
the orphan-reclaim path, for a process whose `exec.Cmd` handle was lost.

Personal AI Router calls `engine:prepare-shutdown` before broker teardown so local processes
stop without clearing their persisted desired state. The broker also
first closes its four proxies concurrently, then self-initiates
`engine:prepare-shutdown` and joins started workers concurrently. Worker joins use
bounded stdin-close, terminate, and kill escalation, clipped together with the
engine shutdown request to a shared 10 s budget. Ingress (including the heartbeat
join) is capped at the first 2 s, preserving at least 2 s for engine preparation
and 6 s for the final concurrent workers' EOF cleanup. Proxy teardown allows up
to 1 s after EOF and 500 ms each for terminate and kill. Preparation can use
unused ingress time, but cannot consume the final cleanup reserve. The final workload-history flush
has a separate 5 s allowance within the desktop/TUI's 15 s window. Runtime restarts
keep their normal per-worker grace. Windows engine-manager joins are abandoned
rather than forcibly terminated mid-cleanup; bounded joins do not guarantee
orphan-free engine cleanup. The broker restores enabled
engines on the next startup.

## Discovery and models

`nvpair-node-scanner` is the discovery authority. Broker
`AvailableNode` snapshots provide the stable per-host UUID (`hostUuid`), canonical
addresses, the `trusted` and `clustered` flags, model inventory, and per-engine
model attribution.

Personal AI Router keys every node by that `hostUuid`, the same identity the backend stamps on
workloads (`originatedFrom`/`scheduledOn`), errors (`nodeId`), proxy routing
(`Node.ID`), `/v1/node-info`, and cluster membership (`ClusterNode.nodeUuid`); the
hostname is kept only as the display `name`. This lets a single broker+proxy merge
resolve to one node and lets workload/error attribution land on the right node.

Local model state comes from `nvpair-engine-manager`; remote model state comes
from scanner enrichment of each peer's engine-manager `/v1/models` endpoint.

### When the backend drops a node

A node leaves the directory only after it has been absent from every mDNS scan
for the browser's full miss threshold — twelve scans at five seconds, so a full
minute — with a failed liveness probe on every one of those scans from the
fifteen-second mark onward. The window is sized to outlast a node saturated by
its own inference load, because such a node starves its own control plane: it
stops answering mDNS and stops accepting probe connections for as long as the
load runs, while still serving requests normally.

Waiting a minute does not mean looking once at the end of it. The scan cadence,
the two-second node-info telemetry sweep, and the per-scan liveness probe all
keep running, and any single success resets the counter and recovers the node
outright — so eviction rests on a run of about ten consecutive failures rather
than on whichever dial happens to land on the deadline.

A scan that returns _none_ of several known nodes is treated as a local receive
failure rather than a mass departure, and penalizes nobody, for up to six
consecutive scans. Independent machines do not leave in the same five-second
window; a starved process hears silence from all of them at once. This needs two
or more known nodes to engage — losing a lone peer is ambiguous either way.

Two independent signals can vouch for a node inside that window and cancel the
eviction:

- a successful node-info enrichment in the last ten seconds;
- inference response bytes from that node in the last minute. Both proxies raise
  `node/activity` when a peer's engine streams a response back through them; the
  broker relays it to the scanner as `discovery:node-activity`. This is the only
  liveness signal that gets stronger as a node gets busier, which is exactly when
  the probe-based signals fail.

Eviction is a strong claim, not a guess: it is what fails the in-flight workloads
pinned to that node (`node <name> went offline`). Personal AI Router consumes the
result through the discovery snapshot and must not add a second, shorter
reachability verdict of its own — a failed `/v1/node-info` poll keeps the last
good metrics and never marks a node offline.

The renderer model hub is not a backend search service. Electron main obtains
curated Ollama and LM Studio catalogs, then sends pull-ready model IDs through
the engine manager.

## Pairing and security

`nvpair-cluster-manager` owns node identity, PIN pairing, trusted certificates,
membership, and removal. Personal AI Router implements no cluster cryptography or transport
security.

Personal AI Router:

- starts and responds to pairing sessions;
- displays the inviter's six-digit PIN;
- keeps the joiner's prompt open on a confirmed retry and shows the remaining
  count from the manager; exhaustion and older-peer first-error closure both
  require a new invitation;
- cancels an in-flight outbound invite through `cluster:cancel-invite` (the
  backend invalidates the PIN and best-effort notifies the joiner, which reflects
  it via the consumed `cluster:invite-canceled` push);
- dismisses the receiver's PIN prompt when an unanswered invite times out — the
  backend expires inbound invites and pushes `cluster:invite-expired`, which
  Personal AI Router consumes to prune the pending invite;
- surfaces a `rejected` invite reason (notably `already-clustered`) and disables
  inviting a discovered node the broker reports as already `clustered`;
- persists identity changes through `nvpair-node-settings`;
- renders membership from `nodes:changed`.

Cluster membership correlates by `ClusterNode.nodeUuid` — the stable per-host
UUID that also keys discovery, workloads, errors, and `selfId` — never the
hostname (`ClusterNode.id`, which is display only). `nodes:remove` is sent the
UUID (self-removal routes to `cluster:leave`); a manual node's `node/remove` is
resolved back to the hostname the entry was keyed by.

### Secure inference (backend-owned)

An NVPAIR-launched engine binds to loopback only and is never directly
LAN-reachable. Each node fronts its engine with its `ollama-proxy` /
`lmstudio-proxy`, whose LAN ingress is gated by cluster mTLS: only a pinned
cluster member can send it work. Discovery advertises the promoted **proxy**
port (never the engine port), and the broker hands the private loopback engine to
the local proxy via `node/set-local-backend`. Every cluster-scoped worker derives
its own membership from the cluster directory continuously, so a proxy's mTLS
ingress tracks a create, join, or leave with no worker restart. Loopback
plaintext requests from local clients are unaffected. This is entirely
backend-owned; Personal AI Router only reflects the advertised proxy port and does not
implement any of the transport security.

## Building binaries

```bash
npm run build:modular-binaries
```

`scripts/build-modular-binaries.ts`:

1. validates the backend source and Go toolchain;
2. clears stale `cli-bin/` content;
3. cross-compiles every shipped component for the selected target;
4. stamps component versions from `versions.json`;
5. writes `cli-bin/manifest.json` with source fingerprint, target, versions, and hashes.

The build is cache-aware. CI passes `--force`. Packaging validates that
`cli-bin/` contains only the expected binaries and manifest.

## Contract artifacts

- `docs/service-contract-exceptions.json` records intentional ignored methods.
- `docs/services-api.md` is generated from `services/` Go source and records the
  current JSON-RPC method surface.
- `docs/services-parity.md` records current domain capability status without
  release history.

## Updating the backend

1. Change the backend source deliberately. The backend is the sibling
   `services/` tree in this monorepo. After edits, report drift from
   `desktop/`:

    ```bash
    npm run service-contracts
    ```

2. Review component version changes, emitted notifications, handled requests,
   and new binary components, then regenerate `docs/services-api.md` with
   `service-contracts:write`. Bump the affected components in
   `services/versions.json` as `services/VERSIONING.md` describes. Do not
   hardcode product or component versions in this document or
   `docs/services-parity.md` — `service-contracts:check` fails if they appear.
3. Read the changed backend `README.md` / `spec.md` and the Go implementation.
4. Update Personal AI Router's runtime inventory, broker flags, handlers, state projection,
   frontend contracts, and current documentation as required.
5. Resolve every missing notification with a real consumer or a documented
   `ignoredMethods` reason in `service-contract-exceptions.json`.
6. Regenerate the API doc when RPC surfaces changed:

    ```bash
    npm run service-contracts:write
    ```

7. Verify:

    ```bash
    npm run service-contracts:check
    npm run build:modular-binaries -- --force
    npm run typecheck
    ```

8. Commit the `services/` change, the generated backend API surface, parity
   status, and integration changes together.

## Integration rules

- Edit the backend under `services/`; do not add a backend checkout inside
  `desktop/`.
- Do not run a worker from Electron and the broker simultaneously.
- Do not duplicate backend behavior in the renderer.
- Do not add alternate compatibility paths for old backend layouts.
- Treat `ws-channels.ts` as the renderer contract and backend JSON-RPC as an
  implementation detail of Electron main.
- Verify notification payload fields, not only method names.

### Cache-affinity diagnostics

The bridge consumes `proxy/request` from Ollama, LM Studio and oMLX and exposes
per-engine counters through `metrics:get-routing` and `metrics:routing-update`.
Service Settings displays the affinity selection rate for the desktop session.
Only completed POST chat/completion/generate requests with an explicit boolean
`cache_affinity` enter the denominator, including failures. Model-list and embedding
requests are excluded. These are passive router selections, not measured engine
KV-cache hits; no prompt, response or digest is retained by this telemetry.
