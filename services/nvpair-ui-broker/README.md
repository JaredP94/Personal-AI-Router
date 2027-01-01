<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# nvpair-ui-broker

### Downloaded llama.cpp inventory

The existing engine-manager `/v1/models` inventory adds `downloadedByEngine`:
`{"llamacpp":[{"id":"catalog ID or file name","file":"cache-relative.gguf","size":24,"sha256":"…","owned":true}]}`.
This cache list is available while stopped and remains separate from served
`models`/`modelsByEngine`, which continue to drive routing. The cache scan is
limited to 4096 entries and uses the existing bounded inventory response.
Scanner enrichment and verified manual peers carry it over pinned cluster mTLS;
the broker preserves it in discovery snapshots. Unverified previews receive none.
A cache-validation/read failure does not fail the served inventory: HTTP remains
200 and `engine:models` still returns all served/loaded engine models.
`downloadErrorsByEngine: {"llamacpp":"cache_unavailable"}` reports that the
llama.cpp cache is unknown (its downloaded list is omitted). This fixed public
code never contains paths or underlying error text. Manual-node updates and
scanner/broker discovery snapshots preserve it separately from engine liveness;
a successful cache read clears it. Genuine whole-inventory failures still fail
the HTTP request with 503 and retain their existing consumer behavior.
Deletion reuses `engine:remote-delete-model` and authenticated ec
`POST /v1/models/delete`, ending in engine-manager's identity-checked
`delete_model`. Unrecorded files are not deletable; a running/busy llama.cpp
engine refuses deletion with its stop-engine reason.


A Go service that exposes the NVIDIA Personal AI Router API to **UI processes**
and other clients (CLIs, dashboards, mobile companions, scripts, tests, etc.).
The shipped graphical UI is bundled alongside the backend services and launches
the broker from the same installation directory. The broker is the parent
process and canonical backend entry point: it supervises the worker subprocesses
on the UI's behalf, speaking JSON-RPC over stdio.

The broker supervises **thirteen** worker subprocesses, so a client gets the whole
backend behind one endpoint. Each is spawned at startup and relayed under its own
namespace:

| Worker | Role | Client namespace |
| --- | --- | --- |
| `nvpair-node-scanner` | Discovery daemon: advertises this host's one `_nvpair-node._tcp` record and browses the LAN | `discovery:*` |
| `nvpair-node-info` | Local GPU / CPU / memory inventory over HTTP at `/v1/node-info` | — (HTTP only) |
| `ollama-proxy` | Ollama-compatible inference proxy and router | `proxy:*` |
| `lmstudio-proxy` | The LM Studio counterpart, supervised identically | `lmstudio-proxy:*` |
| `omlx-proxy` | OpenAI-compatible oMLX proxy; broker-negotiated listen port | `omlx-proxy:*` |
| `llamacpp-proxy` | llama.cpp routing proxy, default 1237 | `llamacpp-proxy:*` |
| `nvpair-engine-manager` | Local engine and model control plane; also serves `GET /v1/models` to peers | `engine:*` |
| `nvpair-cluster-manager` | Node identity, trusted-node store, PIN pairing | `cluster:*`, `nodes:*` |
| `nvpair-workload-manager` | Cluster workload relay between this node and peers | `workloads:*` |
| `nvpair-job-scheduler` | Ranks nodes by pending work and GPU pressure for the proxies | _internal_ |
| `nvpair-errors` | Service-error datastore and cross-node sync | `errors:*` |
| `nvpair-node-settings` | Typed per-node settings store | `settings/*` |
| `nvpair-manual-nodes` | User-added nodes, merged into the discovery snapshot | `node/*`, `nodes/list` |

For the standalone broker, scanner resolution/initial spawn is required. A
missing default binary or failed initial spawn for another worker permits degraded
operation. Resolved auxiliary binaries retry failed initial spawns using the
same budget as crashes; absent defaults stay `missing` until explicitly retried. An invalid
**explicit** worker path is fatal. Desktop additionally validates the presence of
broker, scanner, Ollama proxy, node-info, and node-settings before startup.
The [worker subprocesses](#worker-subprocesses) section covers each one's link,
lifecycle, and relay rules.

These responsibilities live in the broker itself rather than in a worker:

- **Engine advertising.** The broker checks local Ollama, LM Studio, oMLX and llama.cpp
  availability on changes and registers each available engine's proxy port (`ol` / `lm` / `om` / `lc`)
  with discovery, carrying all four in this host's single `_nvpair-node` record. The
  model list is not part of that record — it is served over HTTP by
  `nvpair-engine-manager` on the `em` service and fetched by a peer's daemon
  during discovery enrichment.
- **Workload brokering.** The broker stamps the local node id onto the
  `workload:*` events a proxy emits, applies them to its authoritative store,
  feeds the scheduler, and forwards them to the workload manager for broadcast.
  Peer-origin updates come back the other way as `workloads:upsert` /
  `workloads:remove` for subscribed clients.
- **Scheduling telemetry.** Scanner and manual-node observations populate a
  source-aware cache keyed by `hostUuid`; scanner data takes precedence. The
  broker advances sample age locally. Periodic samples reach the scheduler while
  jobs are queued or running **or** the scheduler has at least two eligible nodes:
  a proxy reserves its first destination before it reports a job. With fewer
  nodes and no jobs, samples stay in the cache, and scanner/manual-nodes stay on
  15-second `background` peeks so a lone idle node samples every 10 seconds. When
  at least two eligible destinations compete or work is active, the broker raises
  `telemetry/set-scheduling-demand` (`active: true`) so polls move to the
  staggered 2-second cadence with `scheduling` intent, keeping `node-info`'s 6 s
  scheduling lease renewed (5 s sampling) and holding sample age within the
  scheduler's 10 s freshness bound for first placement. When a choice first
  becomes possible, the broker replays authorized observations *before* sending
  the expanded node list. Starting work or expanding to competing destinations
  also resumes a paused feed, and every new scheduler receives a baseline.
  Replay preserves sample age; source withdrawals remain immediate.
- **Per-node inference metrics.** The broker aggregates the engines' own
  prefill/decode measurements into a per-node accumulator — totals since the
  broker started, a 60-second rolling window of rates, presence counters and a
  per-model breakdown — and serves it as `metrics:get-node-metrics` and the
  `metrics:node-metrics` push.

### Supervision & recovery

Every resolved worker runs under a supervisor: exponential backoff (1 s → 16 s),
five replacement attempts per unhealthy streak, and a reset requiring both
60 s uptime and at least one successful health probe since that spawn. Failed
initial auxiliary spawns, crashes, and eligible hang restarts share this budget.
Scanner's **initial** failure stays fatal; invalid explicit paths stay fatal.
Absent default binaries have no monitor or automatic retries; `workers:restart`
rechecks their default path. Explicit-path validation checks accessibility, not
executable format: an existing but unlaunchable auxiliary uses bounded retries.

The broker probes `worker/health` (`{"ok":true}`) every 30 s with a 5 s deadline
(capped at the configured interval). Two consecutive failures report `degraded`;
a successful probe restores `running`. After three failures, scanner, errors,
settings, node-info, workload-manager, manual-nodes, cluster-manager, and scheduler
are stopped through the existing bounded escalation and restarted. Engine-manager
and all four proxies only degrade on a hang: restarting them automatically can
orphan engines or interrupt inference. They still accept explicit restarts.
Desktop Settings → Service → Workers shows all thirteen workers and
"Not responding — restart manually" for these degraded
rows; restarting engine-manager or a proxy asks for confirmation. TUI Overview
uses the same registry and offers `R` with confirmation for any selected worker.
Cross-process hang tests are Unix-only; Windows hang behavior remains unproven.

Crashes retain the sticky error id `supervisor:subprocess-crashed:<name>`;
hang restarts use message `subprocess <name> stopped responding`. Proven recovery
clears the error; exhaustion leaves it sticky. `nvpair-errors` cannot report its
own death into itself, so its crash logs to stderr while still being supervised.
Use the independent worker registry below even when that error sink is absent.

## Model load profiles

LM Studio per-model `engine:get-load-profile`, `engine:preview-load-profile` and
`engine:apply-load-profile` use the same local/verified-peer settings transport.
Go owns validation, private persistence and revision checks; the broker holds no
settings lock across worker calls. See the [load-profile protocol](ENGINE_SETTINGS.md#per-model-lm-studio-load-options)
for request shapes, rejection rules, pruning and nested operation deadlines.

## Engine launch settings

The [node-owned settings API](ENGINE_SETTINGS.md) exposes
`engine:get-settings`, `engine:preview-settings` and `engine:apply-settings` for
local engines and verified paired devices. It validates and journals the whole
change before coordinating the engine lifecycle and the selected one of the
four proxies. The broker, not the desktop, owns revisioning, port
reservations and recovery. oMLX's app launch remains unchanged; its settings
permit only the PAIR proxy port. llama.cpp exposes server and proxy ports and
allowlisted launch text, including a contained cached GGUF via `--model`/`-m`.
Its dedicated worker has the same settings convergence, bounded port writer,
health supervision and manual hang-restart policy as the other proxies.

Managed port moves are journaled before changing live ports. The attempt's
identity ties completion and recovery to the corresponding saved change; seeing
a listener on a port is an observation, not authority to commit that move.
Temporary fallback ports are not persisted as configured ports.

## Communication

Bidirectional newline-delimited JSON-RPC 2.0 — same conventions as every other NVPAIR subprocess. By default the broker reads stdin and writes stdout; with `--ipc <path>` it dials a Unix domain socket or Windows named pipe instead. The parent UI process owns the endpoint in both cases: it either spawns the broker with piped stdio, or sets up the pipe / socket beforehand and points the broker at it via `--ipc`. The broker always talks to exactly one peer.

## CLI Flags

| Flag | Default | Description |
|---|---|---|
| `--ipc <path>` | _(stdio)_ | IPC endpoint to dial: Unix socket path or Windows named pipe (e.g. `\\.\pipe\nvpair-ui-broker`) |
| `--scanner-path <path>` | `./nvpair-node-scanner[.exe]` in the CWD | Explicit path to the `nvpair-node-scanner` binary the broker should spawn |
| `--node-info-path <path>` | `./nvpair-node-info[.exe]` in the CWD | Explicit path to the `nvpair-node-info` binary the broker should spawn. When omitted and no default sibling exists, the broker runs without the local inventory server (non-fatal); when set to an invalid path, the broker exits with an error |
| `--proxy-path <path>` | `./ollama-proxy[.exe]` in the CWD | Explicit path to the `ollama-proxy` binary the broker spawns for the local Ollama reverse proxy. Same optional semantics as `--node-info-path`: an absent default sibling means no local proxy (non-fatal); an invalid explicit path exits with an error |
| `--lmstudio-proxy-path <path>` | `./lmstudio-proxy[.exe]` in the CWD | Explicit path to the `lmstudio-proxy` binary the broker spawns for the local LM Studio reverse proxy. Same optional semantics as `--proxy-path` |
| `--llamacpp-proxy-path <path>` | `./llamacpp-proxy` | Dedicated llama.cpp proxy worker |
| `--omlx-proxy-path <path>` | `./omlx-proxy[.exe]` in the CWD | Explicit path to the oMLX proxy. Same optional semantics as `--proxy-path`; its port is negotiated to avoid LM Studio/reservation collisions. |
| `--workload-manager-path <path>` | `./nvpair-workload-manager[.exe]` in the CWD | Explicit path to the `nvpair-workload-manager` binary the broker spawns for the cluster workload relay. Same optional semantics as `--node-info-path`: an absent default sibling means no workload relay (non-fatal); an invalid explicit path exits with an error |
| `--errors-path <path>` | `./nvpair-errors[.exe]` in the CWD | Explicit path to the `nvpair-errors` binary the broker spawns (with `--peer-sync`) for the service-error pipeline. Same optional semantics as `--node-info-path`: an absent default sibling means the error pipeline is disabled — producers' errors are dropped (non-fatal); an invalid explicit path exits with an error |
| `--engine-manager-path <path>` | `./nvpair-engine-manager[.exe]` in the CWD | Explicit path to the `nvpair-engine-manager` binary the broker spawns for engine management. Same optional semantics as `--node-info-path` |
| `--manual-nodes-path <path>` | `./nvpair-manual-nodes[.exe]` in the CWD | Explicit path to the `nvpair-manual-nodes` binary the broker spawns for user-added nodes. Same optional semantics as `--node-info-path` |
| `--settings-path <path>` | `./nvpair-node-settings[.exe]` in the CWD | Explicit path to the `nvpair-node-settings` binary the broker spawns for the typed settings store. Same optional semantics as `--node-info-path` |
| `--cluster-manager-path <path>` | `./nvpair-cluster-manager[.exe]` in the CWD | Explicit path to the `nvpair-cluster-manager` binary the broker spawns for cluster pairing / membership. Same optional semantics as `--node-info-path` |
| `--scheduler-path <path>` | `./nvpair-job-scheduler[.exe]` in the CWD | Explicit path to the `nvpair-job-scheduler` binary the broker spawns for responsive, node-wide workload and GPU-pressure ranking. Same optional semantics as `--node-info-path` |
| `--cluster-dir <path>` | `cluster/` in the per-user data dir (`%LocalAppData%\Nvidia Corporation\Personal AI Router` on Windows, `~/.config/Nvidia Corporation/Personal AI Router` on Linux) | Cluster config dir (`node.crt`/`node.key` + `trusted/`, minted by `nvpair-cluster-manager`). Threaded to the cluster-scoped workers (`nvpair-errors`, `nvpair-workload-manager`, `nvpair-node-scanner`, `nvpair-manual-nodes`, and `nvpair-engine-manager`), each of which derives its membership from it continuously — so a create, join, or leave takes effect in place and the broker does **not** restart them. The broker also passes the parent of this path to `nvpair-cluster-manager` as `--config-dir`, so the only writer of the cluster dir and the workers reading it cannot resolve different directories. `nvpair-node-info` receives the directory too, serving pinned mTLS inventory alongside public hardware previews (see repository-root `SECURITY.md`). Defaults so cluster mTLS auto-activates with nothing to pass; with an empty or cert-less dir this node is not a member, so it serves and dials no inter-node cluster traffic at all |
| `--log-level <lvl>` | _(env `NVPAIR_LOG_LEVEL` or `info`)_ | `debug` \| `info` \| `warn` \| `error` |
| `--worker-health-interval <duration>` | `30s` | Diagnostic health interval, minimum `1s`; deadline is the smaller of `5s` and the interval |
| `--version` | | Print version and exit |

For `--cluster-dir <data>/cluster`, the parent `<data>` also holds the broker's
engine settings journal. Give PAIR a dedicated, current-user-owned data folder
with mode `0700` on a supported filesystem, not a shared directory. The journal
refuses symlinks in the data path, including a linked home or config ancestor;
do not use a linked directory for this layout. PAIR does not change permissions
on ancestor folders or check their ACLs.

Logs go to **stderr** (shared `applog` format, same as every other NVPAIR binary). stdout is reserved for JSON-RPC frames in stdio mode, so logging there would corrupt the protocol. Every spawned worker's stderr is forwarded to the broker's stderr unmodified, so `[nvpair-node-scanner]`, `[nvpair-node-info]`, `[ollama-proxy]`, `[nvpair-workload-manager]`, and `[nvpair-cluster-manager]` lines interleave with the broker's `[nvpair-ui-broker]` lines on a single stream.

## Worker subprocesses

On startup, the broker attempts to spawn the scanner and all available workers
listed above over stdio before emitting `app:ready`. Scanner initial spawn is
fatal; auxiliary workers do not gate `app:ready` on readiness. The proxies announce
their bound ports asynchronously. oMLX's standalone default is `1234`; the broker
can move it to a free fallback starting at `1236` when LM Studio reserves `1234`.
All four proxies share fallback exclusions: every configured engine-server port
(including stopped engines and the proxy's own engine), **other engines'**
default, persisted/accepted and live proxy ports, the Ollama alias, and
fixed/registered node-service ports. A proxy does not exclude its own proxy
ports; a free saved port is tried before searching for an alternate. Caller
exclusions (such as a failed bind) and all engine-server reservations still win.
Inventory comes from `engine:configured-ports`, not a live status probe. Settings
locks are released before worker calls; port writes retain the per-engine
port-operation serialiser. Use the reported port, not a hardcoded endpoint.

**`nvpair-node-scanner`** (the consolidated discovery daemon) is spawned first. It pushes `discovery:node-discovered`, `discovery:node-updated`, and `discovery:node-removed` notifications into the broker, which maintains them in an in-memory map keyed by `id`. Clients query that map via `discovery:get-nodes` and — once they've opted in via `discovery:subscribe` — receive a `discovery:nodes-changed` notification on every store mutation. The raw `discovery:node-*` notifications are never forwarded as-is. The scanner polls healthy node-info endpoints every 15 seconds while idle, waking immediately and switching to a staggered two-second cadence on scheduling demand. It backs consecutive remote failures off to a 30-second cap, and emits compact `discovery:node-telemetry` observations containing maximum GPU utilization, validity, and age; these remain internal to broker scheduling. Those polls carry an `X-NVPAIR-Poll` intent the broker owns: `telemetry/set-scheduling-demand` tells the scanner (and `nvpair-manual-nodes`, which polls node-info on the same terms) whether any workload anywhere — queued, running, local, or a peer's — or at least two competing scheduler-eligible destinations still need fresh telemetry. While true, the polls run at the staggered two-second cadence and renew each node's six-second scheduling lease (five-second sampling) so observations stay within the scheduler's ten-second freshness bound; when fewer than two eligible nodes exist and the last workload reaches a terminal state, the broker pushes `{active:false}` and every poll drops back to a 15-second background read that renews no lease, so a lone idle node falls back to its ten-second idle cadence. Both workers start inactive and are re-told on every respawn, so a restart cannot pin the fleet to a faster cadence by itself. The broker registers this node's local service ports (`ni`/`er`/`wl`/`cl`/`em`, plus `ol`/`lm`/`om` from the engine pollers) with the daemon over the same link, so the daemon can advertise them all in one `_nvpair-node` record.

**`nvpair-node-info`** is spawned next. It's a server, not an event source: it stands up the local `/v1/node-info` HTTP endpoint (GPU/CPU/memory inventory). It does not advertise itself — the broker registers its `ni` port with the scanner daemon, which carries it in the node record, and a peer's daemon authenticates `/v1/node-info` over pinned cluster mTLS before using its hardware or service metadata. The broker consumes observed-address notifications and correlates health responses from node-info's stdout. Spawning it is **optional**: if the binary can't be resolved (and no `--node-info-path` override was given) the broker logs a warning and continues serving discovery without it.

**Engine advertising.** Engine state and proxy readiness changes wake the broker's settings and advertising checks. A 30 s reconciliation catches changes without a notification. For Ollama, LM Studio, oMLX and llama.cpp:

- engine healthy and proxy ready → register the **proxy** port with discovery and give the proxy the distinct loopback engine port;
- otherwise → unregister the service and clear the proxy's local engine target.

An unchanged, acknowledged target is not pushed again. A failed push is retried at reconciliation; a replacement proxy receives its own initial target.

The daemon folds those registrations into this host's single `_nvpair-node` record, so a peer discovers the engine through the shared channel. The model list is not part of that registration — it's served over HTTP by `nvpair-engine-manager` (the `em` service, `GET /v1/models`) and enriched onto each node by the peer's daemon. There is no separate advertiser subprocess and no manual-advertise RPC.

**`ollama-proxy`** is a local Ollama reverse proxy: it forwards inference requests to an Ollama node it discovers on the network. Its standalone default is `:11435`; with managed port ownership enabled (the default), the broker starts settings and engine-manager first, claims `:11434` with the proxy, and only then moves a stopped default-port Ollama backend to a free port. Custom backend ports are preserved. When the inherited `OLLAMA_HOST` names a distinct local plaintext port, the broker also gives the proxy that normalized loopback-only alias so clients already using the variable enter the same routing path; `localhost` reserves both canonical loopback families atomically, while remote and HTTPS targets are ignored. The alias port is reserved against every configured engine, local or remote engine start override, both proxy control planes, and the managed Ollama and LM Studio backend port plans, so a backend that has to move can never land on the alias. A running Ollama or unknown owner on either requested port is never stopped or moved: the primary uses a safe fallback when needed, and an occupied alias remains with its owner while the broker reports a warning. For automatic model-bearing inference, both engine proxies combine scheduler pending counts and GPU pressure with short-lived local reservations under one lock before forwarding, so concurrent requests distribute without an artificial delay or a round trip through the scheduler. Manual pins, model-owner tiers, and the complete failover list keep their existing precedence. The broker otherwise treats the proxy as **optional and non-fatal**.

The proxy announces its bound port **asynchronously**, via a `ready` notification it emits once its HTTP listener is up. The broker captures that port and exposes it through the `proxy:get-status` request. Because `ready` arrives after `app:ready` (and the proxy is optional), clients learn the proxy's port by **polling** `proxy:get-status` rather than assuming it from `app:ready`.

The proxy is a full bidirectional JSON-RPC peer with a control plane (node selection, manual nodes, ...) and an event stream. The broker acts as a **generic relay** in both directions: any request a client sends under the `proxy:` namespace (other than the reserved broker-local ones) is forwarded to the proxy with the `proxy:` prefix stripped and the response relayed straight back (see `proxy:<method>` below), and every notification the proxy emits is re-emitted to subscribed clients as `proxy:<method>` (see `proxy:<event>` below). The `proxy:` prefix is the only translation in either direction — everything after it is the proxy's own native method name.

Two classes of proxy notification are **not** re-emitted under the `proxy:` namespace, because neither is a proxy control-plane event:

- The `workload:*` lifecycle events the proxy fires per inference request. Those are workload-manager traffic — see the workload-manager paragraph below for how they're routed.
- `node/activity`, which a proxy raises while a peer's engine is streaming response bytes back through it. That is discovery input: the broker forwards it to `nvpair-node-scanner` as a `discovery:node-activity` notification, where it counts as proof the peer is alive and cancels the eviction it would otherwise face for failing a liveness probe it had no spare CPU to answer. No client has any use for a per-request liveness frame. The handoff is a bounded queue drained by one goroutine — reports arrive for as long as inference streams, so a wedged scanner must not be able to stall the proxy reader, and a dropped report only means the scanner falls back to probing a node that will very likely answer.

**`nvpair-workload-manager`** is the cluster workload relay. Its domain traffic is notification-based; its shared JSON-RPC peer also correlates health requests. The broker supervises it the same optional, non-fatal way as node-info / proxy: a missing default sibling (and no `--workload-manager-path`) just means no cluster workload relay. The broker plays the workload **broker** role between the proxy and the manager:

- **Outbound (proxy -> broker -> manager -> peers).** When any proxy emits a `workload:started` / `workload:completed` / `workload:errored`, the broker stamps the local stable `hostUuid` onto `params.workloadInfo.originatedFrom`, applies the transition to its authoritative workload store, and fans the accepted update to the scheduler before forwarding the original lifecycle frame to the manager. The manager broadcasts it to peer nodes. With no manager supervised the event still updates local scheduling and subscribed clients, but is not broadcast.
- **Inbound (peers -> manager -> broker).** The manager translates peer-origin lifecycle events into `workloads:upsert` and peer-origin removals into `workloads:remove` on stdout. The broker applies each accepted transition to the same store, fans it to the scheduler, and relays it to clients subscribed via `workloads:subscribe`.
- **Preview lifecycle.** Remote active workload claims cannot name a known unverified preview as origin or executor; terminal events remain accepted to retire existing state. Local proxy lifecycle reports are authoritative about routed work and remain accepted while discovery asynchronously refreshes a peer's certificate proof, preserving the stable origin/executor IDs rather than binding jobs to a transient proof or preview key. This exception is selected by the supervised local-proxy path, never by a claimed origin in the payload. Relayed participants not yet discovered locally are not treated as previews. Removing a preview (including scanner retirement) still fails previously tracked jobs when no verified or explicit bare-engine claim survives for that participant. A preview claiming a verified peer's UUID cannot fail that peer's jobs.
- **Local echo.** Local-origin proxy workloads are also emitted to the same `workloads:*` client stream (lifecycle translated to `workloads:upsert`), so a subscribed client sees a coherent cluster-wide view — its own workloads alongside peers'.

**`nvpair-job-scheduler`** consumes the accepted workload stream, compact GPU telemetry, and discovery snapshot. It smooths fresh utilization into pressure 0–3, uses neutral pressure 1 for invalid/missing/older-than-10-second samples, and orders by `pending + gpuPressure`, then pressure, then stable UUID. Load is node-wide across Ollama, LM Studio, and oMLX because all contend for the same resources. Each engine-specific `schedule:priority` carries `{engine,nodes,ranks}` and refreshes when order, pending counts, or pressure changes. The broker caches, generation-orders, and replays the full `{nodes,ranks}` snapshot to the matching proxy, where a newly delivered snapshot resets optimistic reservation deltas. On scheduler spawn/restart the broker replays active workloads and telemetry before discovery, then resumes all three live feeds.

`schedule:priority` and `node/set-priority` are internal worker contracts: the broker does not expose either notification to its connected client.

**`nvpair-cluster-manager`** owns the node's stable cryptographic identity (a self-generated UUID + Ed25519 self-signed certificate), the trusted-node store, and the EAP-NOOB PIN-based pairing flow that bootstraps mTLS trust between machines. Like ollama-proxy it's a full bidirectional JSON-RPC peer, and like the rest it's supervised **optionally and non-fatally**: a missing default sibling (and no `--cluster-manager-path`) just means the broker runs without cluster pairing. The broker is a **generic relay** for it in both directions: any `cluster:*` or `nodes:*` request a client sends is forwarded verbatim and the response (result or JSON-RPC error) is relayed straight back, and every notification the manager pushes is forwarded to the client unchanged. Unlike the proxy stream these events are not opt-in — they're low-volume, important pairing/membership pushes (`cluster:invite-received`, `cluster:identity-changed`, `nodes:changed`, ...), so they always flow. `errors:report` / `errors:clear` are the one exception: like the proxy's, they are routed into the supervised `nvpair-errors` pipeline rather than directly forwarded to the client. Because pairing calls drive multi-round-trip inter-node network exchanges, the relay's per-call timeout is more generous (30 s) than the proxy's local control-plane timeout.

Shared lifecycle for all workers:

- Path resolution: the explicit `--scanner-path` / `--node-info-path` / `--proxy-path` / `--workload-manager-path` / `--cluster-manager-path` (and the analogous flags for lmstudio-proxy / errors / engine-manager / manual-nodes / settings) if set, otherwise the same-named `./<binary>` (with `.exe` on Windows) in the broker's current working directory. No PATH fallback — a clear "not found" beats a surprising stale binary. A missing scanner is fatal (it's the broker's core job); every other worker is optional.
- Log level: the broker's currently resolved level is forwarded at spawn time via `--log-level <lvl>`. Runtime `log/set-level` requests are fanned out to every running child over its stdin (see `log/set-level` below).
- Hidden console window on Windows (`CREATE_NO_WINDOW`).
- Shutdown: on signal, peer EOF, or `shutdown`, the broker joins all four proxies concurrently to close ingress, requests `engine:prepare-shutdown`, then closes worker stdin and joins started workers concurrently with bounded grace/terminate/kill escalation. Bounded process teardown is not proof of orphan-free engine cleanup; engine-manager remains ineligible for automatic hang restart.
- **Auto-restart with crash surfacing** for every supervised worker (see [Supervision & recovery](#supervision--recovery)): a crash is reported as `supervisor:subprocess-crashed:<name>` and the worker is restarted with backoff, clearing the entry once it's healthy again and leaving it up if the restart budget is exhausted.

## JSON-RPC Surface

### Worker lifecycle registry

- `workers:get-status` (no params) → `{"workers": WorkerStatus[]}`.
- `workers:restart` with `{"name":"scheduler"}` → the current `WorkerStatus`
  after initiating a restart. It does not wait for Stop escalation or readiness;
  observe subsequent `workers:update` notifications. Unknown names or invalid
  params return `-32602`. A missing worker rechecks its default CWD path and
  starts if present, otherwise returns its unchanged missing status. An exhausted
  worker resets its budget and tries again. Running/degraded workers, including
  scanner, request a restart through the same supervisor.
- `workers:update` → `{"workers": WorkerStatus[]}`, a full snapshot on each
  change, unconditional (no subscription), with the normal protocol v2 stamp.

`WorkerStatus` contains `name`, `state` (`running`, `degraded`, `restarting`,
`exhausted`, or `missing`), `attempts`, optional `pid` and `lastError`,
`restartOnHang`, `since` (RFC 3339 timestamp of the last state transition), and
an always-present boolean `healthy`. A newly started process reports `false`
even when `running`. The first successful `worker/health` probe publishes
`true`; one failed probe does not clear it. Degradation, restart or stop clears
it; a successful probe after degradation sets it again.
Missing status names the expected binary path in `lastError`; it never applies
to scanner. Snapshots always list all thirteen names in startup order:
`scanner`, `errors`, `settings`, `engine-manager`, `node-info`, `proxy`,
`lmstudio-proxy`, `omlx-proxy`, `llamacpp-proxy`, `workload-manager`, `manual-nodes`,
`cluster-manager`, `scheduler`. Clients should fetch this snapshot after epoch changes;
worker health is distinct from broker heartbeat/channel liveness.

### Protocol v2 envelope and recovery

Every **notification** on the client connection carries top-level `epoch` (the
sender's process UUID) and `seq` (a per-connection notification counter starting
at 1). Requests and responses must carry **neither** field. The broker's client
input rejects a missing notification envelope or a stamped request/response.
All Go stdio readers validate through the shared codec: only malformed-frame
DecodeError is recoverable; envelope mismatch is terminal with a metadata-only
protocol-mismatch diagnostic. Worker reader termination closes its owned control
pipe, so EOF reaches the child and normal supervision observes its exit.
Outbound codec frames share one ordered writer: at most 256 outstanding frames
and 16 MiB, with a five-second deadline from admission (including queue time).
Notify/Respond wait at most 10 ms for immediate completion and otherwise return
acceptance, not delivery. Overflow or a write deadline terminates the stream;
notifications are never dropped while keeping the stream alive. Clean owners
drain accepted frames before control EOF, within existing shutdown budgets;
terminal failures retain the existing supervision/recovery policy. See the
[codec sizing measurements and lifecycle audit](../shared/jsonrpc/README.md).
Separate HTTP/mTLS cluster payloads are not stdio envelopes. Desktop TypeScript
enforces the same canonical envelope rules as Go: duplicate or case-variant
reserved members are recoverable decode errors, and envelope mismatches (missing
or wrong-typed stamps on notifications, or stamped requests/responses) terminate
the session cleanly, fail pending calls, and report a supervisor crash without
reconnecting.

```json
{"jsonrpc":"2.0","method":"app:ready","params":{"version":"dev"},"epoch":"27b5b4b2-15c3-4ccc-8938-51c985159020","seq":1}
```

Except for explicit envelope examples, notification examples below show only
method and payload for readability; real notification frames include the stamp.
A changed epoch invalidates cached state: clients request `broker:resync` and
refresh their subscribed snapshots. Sequence gaps within the same epoch do
**not** trigger recovery; subsequent full snapshots repair state. There is no
sequence-gap replay or resync mechanism.

The shared `jsonrpc.HeartbeatInterval` is **15 seconds** and
`jsonrpc.HeartbeatTimeout` is **45 seconds** (three intervals). The broker emits
`heartbeat` every interval. TUI and desktop each arm a resettable one-shot 45s
inbound-silence deadline, canceled at teardown; healthy heartbeats cause no client
RPCs. Silence invalidates the session once and wakes pending calls. TUI exits its
root model and main gracefully joins the owned broker before one automatic
Spawn+fresh-model reconnect per invocation. Desktop retains the child handle,
invalidates readiness/recovery and uses its owned graceful stop/start once until
a fresh lifetime becomes ready. New lifetimes reinstall subscriptions and
resync authoritative caches; a second failed retry surfaces disconnection.
Broker client writes are cancellation-bound before startup, including app:ready
and responses, even when stdio Close cannot unblock the underlying OS write.

### Notifications (broker → caller)

#### `broker:epoch`

Announces `{epoch, protocol}` on the first heartbeat tick, before `heartbeat`,
and again if the epoch changes. `protocol` is `2`; the payload epoch matches the
top-level envelope and `broker:resync` result. Like every notification, this frame
is stamped; it is not a response.

#### `heartbeat`

A liveness notification emitted every 15 seconds with an empty params object
and the usual epoch/seq envelope. It does not carry a state snapshot.

#### `app:ready`

Emitted once on startup, after the scanner (and, when available, node-info and ollama-proxy) have been spawned and the transport is connected. Seeing `app:ready` means the broker is accepting requests **and** discovery events are flowing into its store (even if no nodes are known yet — mDNS browsing takes a moment). It does not imply node-info came up — that worker is optional and a failure to spawn it is logged but does not block `app:ready`. Nor does it imply the proxy is serving yet: the proxy reports its bound port asynchronously, so `proxy:get-status` may briefly show `ready:false` right after `app:ready`.

```json
{"jsonrpc":"2.0","method":"app:ready","params":{"version":"0.5.0"},"epoch":"27b5b4b2-15c3-4ccc-8938-51c985159020","seq":1}
```

#### `app:update-requested`

Asks the desktop app whether it can update itself. It follows a request from
a paired node (engine-manager's `/v1/app-update`) or the local update run's
turn for this Mac. The desktop must have sent `app:set-info`. Only a request
from a peer needs the remote-app-updates permission. Answer with
`app:update-reply`.

```json
{"jsonrpc":"2.0","method":"app:update-requested","params":{"requestId":"0123456789abcdef0123456789abcdef","version":"1.5.0","requestedBy":"studio","local":false},"epoch":"27b5b4b2-15c3-4ccc-8938-51c985159020","seq":2}
```

`requestedBy` is the name from this node's verified discovery record for the
asking node, or `""` if it has none. `local` is true when this computer asked itself, which needs no
permission.

#### `app:update-run`

The whole update run, sent each time a node's state changes and when the run
finishes. The shape is under [`app:update-nodes`](#appupdate-nodes).

#### `discovery:nodes-changed`

**Opt-in.** Only delivered to a peer that has called `discovery:subscribe`; until then (and after `discovery:unsubscribe`) the stream is silent. Once subscribed, it's fired every time the discovery store mutates — that is, whenever the daemon reports a `discovery:node-discovered`, `discovery:node-updated`, or `discovery:node-removed` (or a manual node changes). The payload is the full current snapshot as a **bare array** of `AvailableNode` objects (same shape as the array element in `discovery:get-nodes`), sorted by `id`.

```json
{
  "jsonrpc":"2.0",
  "method":"discovery:nodes-changed",
  "params":[
    {
      "id":"MY-PC",
      "name":"MY-PC",
      "ipAddress":"192.168.1.10",
      "port":14318,
      "lastSeen":1748275200
    }
  ]
}
```

A few semantics worth knowing:

- **Always the full snapshot, never a diff.** Replace your local list on every event.
- **A baseline is emitted on subscribe.** The first `discovery:nodes-changed` after a fresh `discovery:subscribe` carries the current snapshot (possibly an empty array), sent right after the subscribe response. Every later event corresponds to a real store mutation. (`discovery:get-nodes` remains available for an on-demand snapshot at any time.)
- **Fires on `lastSeen`-only changes too.** A periodic re-discovery that produces an otherwise byte-identical record still bumps `lastSeen`, which is a genuine freshness signal worth surfacing.
- **Empty array is a valid payload.** If every previously-known node ages out, you'll get a `discovery:nodes-changed` with `"params": []`.
- **Best-effort delivery.** The broker tries the notification once per mutation; transient write errors are logged but not retried.

#### `proxy:<event>`

**Opt-in.** Only delivered to a peer that has called `proxy:subscribe`; silent otherwise. Once subscribed, every notification `ollama-proxy` emits is re-emitted to the client as `proxy:<method>` — the proxy's native method name with the `proxy:` prefix, and `params` passed through verbatim (the proxy's own snake_case schema). The proxy's current notifications are:

| Forwarded as | Proxy emits | Meaning |
|---|---|---|
| `proxy:ready` | `ready` | The proxy bound its HTTP port (`{version, port}`). Also replayed as the baseline on a fresh subscribe. |
| `proxy:node/discovered` | `node/discovered` | A manual node was added to the proxy (relay-sourced routing targets don't emit these). |
| `proxy:node/updated` | `node/updated` | A manual node's fields changed. |
| `proxy:node/removed` | `node/removed` | A manual node was removed. |
| `proxy:node/selection-changed` | `node/selection-changed` | The active upstream changed (`{id}`; empty `id` = auto-select). |
| `proxy:proxy/request-started` | `proxy/request-started` | An HTTP request began being forwarded. |
| `proxy:proxy/request` | `proxy/request` | An HTTP request completed (status, durations, `cache_affinity` routing decision). |

```json
{"jsonrpc":"2.0","method":"proxy:node/discovered","params":{"id":"MY-GPU-BOX","host":"my-gpu-box.local.","port":11434,"addresses":["192.168.1.10"],"txt":["models=llama3"]}}
```

Two classes of proxy notification are **not** re-emitted under the `proxy:` namespace: `errors:report` / `errors:clear` are routed into the `nvpair-errors` pipeline and surface on the `errors:update` stream (see [`errors:update`](#errorsupdate)); the proxy's `workload:*` events go to the workload-manager and surface on the separate `workloads:*` stream below.

#### `workloads:upsert` / `workloads:remove`

**Opt-in.** Only delivered to a peer that has called `workloads:subscribe`; silent otherwise. Once subscribed, the broker pushes a `workloads:upsert` whenever a workload is created or its state changes, and a `workloads:remove` when one is retired. The stream is the union of two sources, in the same shape regardless of origin:

- **Local workloads** — the `workload:*` lifecycle events the supervised Ollama and LM Studio proxies emit per inference request, stamped with this host's stable `hostUuid` (`originatedFrom`) and translated to `workloads:upsert`. The proxy also fills in `scheduledOn` with the destination node's `hostUuid`; the broker passes that through unchanged.
- **Peer workloads** — the `workloads:upsert` / `workloads:remove` the `nvpair-workload-manager` relays from other nodes after validating and de-duplicating their broadcasts.

- **Inferred workloads** — a `workloads:upsert` transitioning a workload to `failed` that **no origin ever sent**. The broker synthesizes one in two situations: when a node leaves discovery while workloads are pinned to it, and when a remote origin that is still present stops re-asserting a workload this node believes is running (the origin's re-sync heartbeat asserts each of its active workloads indefinitely, so prolonged silence about one means it is finished or the origin is gone). Both are recorded as *inferred*, so the origin's next authoritative event overrides them; a client should treat a `failed` as the broker's best current answer rather than proof the origin reported a failure, and its `error` text names the reason. Workloads this node originated or is itself executing are never inferred about.

`workloads:upsert` carries `params.workloadInfo` (a full `Workload`); `workloads:remove` carries `params.workloadId` and the origin `params.originatedFrom`. See [`nvpair-workload-manager`](../nvpair-workload-manager/README.md) for the `Workload` shape.

```json
{"jsonrpc":"2.0","method":"workloads:upsert","params":{"workloadInfo":{"id":"42","model":"llama-3-70b","engine":"ollama","state":"running","originatedFrom":"MY-PC","scheduledOn":"GPU-RIG","createdAt":1716998400000,"startedAt":1716998400000,"completedAt":null,"error":null,"requesterId":null}}}
```

A few semantics worth knowing:

- **Baseline is explicit.** `workloads:subscribe` itself replays nothing; subscribe first, then call `workloads:get-initial` and merge the snapshot with any overlapping transitions by workload key.
- **`upsert`, not a method replay.** A local `workload:completed` and a peer's running-state update both arrive as `workloads:upsert`; key on `(originatedFrom, engine, runId, id)` so concurrent engines and proxy restarts cannot collide.
- **Best-effort delivery**, like the other streams: one write attempt per event, transient errors logged not retried.

#### `workloads:progress`

**Opt-in.** Delivered on the same `workloads:subscribe` stream as
`workloads:upsert` / `workloads:remove`; silent otherwise. It carries the
broker's **live view of one running request** — a snapshot, not a state
transition. It never enters the workload catalog and never changes a job's
state; a `workloads:upsert` that reports a job finished retires its live
view, so a frame that arrives after the terminal event is dropped rather than
resurrecting a finished job. A `workloads:remove` retires the job wherever
it ran, and the retirement covers every view it removed.

A frame is a **partial** view, and merging is field by field. Two different
nodes publish under the same job id: the origin proxy publishes the facts
PAIR measured of the client's stream (the elapsed time, the content chunks
received, the response bytes received, the time to the first byte), and the
serving node publishes what the engine reported of its own request. Neither
publisher can see the other's facts, so a field a frame does not carry means
"not measured here" and never "zero". The engine's reading is the one
exception: it is a single reading of a single engine row, so it is replaced
as a unit rather than merged field by field. What the client receives is the
**merged** view, so it always sees the fullest picture the node has of that
job.

| Field | Notes |
| --- | --- |
| `jobId` | PAIR's own id for the request; the same id the workload lifecycle events carry |
| `originatedFrom` | the node the request entered the cluster on — the origin, and part of the identity a job is keyed by (PAIR's job id is a per-proxy counter, so two origins can both hold a job "1") |
| `engine` | the engine that serves the job — `omlx`, `ollama` or `lmstudio`. It is part of the identity too: every proxy counts its own requests from 1, so an oMLX job "1" and an Ollama job "1" on one node are two different jobs |
| `runId` | the origin proxy's per-process run nonce, the same value the workload carries. It tells a recycled job id from the job it replaced: a proxy that restarts counts from 1 again |
| `nodeId` | the node that is **serving** the request, when the request was forwarded to a peer |
| `elapsedMs` | the time since the request reached the proxy |
| `chunks` | the content chunks received so far — a chunk count is never a token count |
| `bytes` | the response body bytes received so far |
| `ttfbMs` | the time to the first response byte, absent until a byte has arrived |
| `engineProgress` | the engine's own live reading: `requestId`, `phase` (`waiting`, `prefilling`, `generating`), `generatedTokens`, `tokensPerSecond`, `prefillProgress`, `queuePosition`. Absent when the engine reported nothing (only oMLX reports live numbers) |

The broker keys a live view by the **origin, the engine and the job id** —
the same identity the frames carry. The engine is in the key because every
proxy counts its own requests from 1: without it, an oMLX job "1" and an
Ollama job "1" on the same node would share one view, and one job's counts
would be shown on the other job's card. The serving node is deliberately
**not** in the key: the origin, the engine and the job id already identify
the job, and every frame of one job carries the same origin and engine.

Every field but the job id and the engine is optional and omitted when it was
not measured, so a measured zero stays distinguishable from an absent
measurement. The broker keeps a bounded number of live views, so a node that
never sees a job's terminal event cannot accumulate them forever.

```json
{"jsonrpc":"2.0","method":"workloads:progress","params":{"jobId":"42","originatedFrom":"MY-PC","engine":"omlx","runId":"a1b2c3","nodeId":"GPU-RIG","elapsedMs":1840,"chunks":96,"bytes":24576,"ttfbMs":112}}
```

#### `metrics:node-metrics`

**Opt-in.** Only delivered to a peer that has called `metrics:subscribe`; silent otherwise. The per-node inference-metrics snapshot: for every node that has served traffic, its totals since the broker started, its current rates over the broker's 60-second rolling window, and the same totals broken down per model. The payload is the **full snapshot, never a delta** — a client that missed a push recovers by re-reading everything rather than by accumulating differences it never saw.

The broker coalesces the pushes: at most one snapshot per second, carrying the newest state, however many completions arrived in between. The broker also schedules a push when a sample leaves the rolling window, so rates can fall to zero without another completion. With no subscriber, or no pending change or expiry, the push loop waits without a timer.

The numbers are the engines' own measurements, aggregated by the broker; the broker never estimates a phase it cannot observe. See [`nvpair-ui-broker/nodemetrics`](nodemetrics/store.go) for the aggregation rules, and the `metrics:get-node-metrics` request below for the exact shape.

```json
{"jsonrpc":"2.0","method":"metrics:node-metrics","params":{"nodes":[{"nodeId":"22222222-2222-2222-2222-222222222222","totals":{"requests":12,"prefillTokens":1440,"decodeTokens":408,"cachedTokens":900,"prefillMs":15000,"decodeMs":54000,"ttftMs":15600,"ttftRequests":12,"tokenRequests":12,"prefillRequests":12,"decodeRequests":12},"rates":{"prefillTokensPerSecond":96,"decodeTokensPerSecond":7.55,"meanTtftMs":1300},"models":[{"model":"mlx-community/Qwen2.5-Coder-7B-Instruct-4bit","totals":{"requests":12,"prefillTokens":1440,"decodeTokens":408,"cachedTokens":900,"prefillMs":15000,"decodeMs":54000,"ttftMs":15600,"ttftRequests":12,"tokenRequests":12,"prefillRequests":12,"decodeRequests":12}}]}]}}
```

#### `errors:update`

The full service-error snapshot from `nvpair-errors`, relayed verbatim on every change (a bare `ServiceError[]`). **Not opt-in:** following the established error-reporting protocol the broker forwards it unconditionally. Every supervised worker's `errors:report` / `errors:clear` — proxy upstream-unreachable, engine-manager install/exit failures, manual-node probe failures, and the supervisor's own `supervisor:subprocess-crashed:<name>` — is forwarded into `nvpair-errors`, deduped there, and re-emitted here. A client can also inject its own `errors:report` (see Requests below); it is forwarded into `nvpair-errors` the same way a worker's is.

```
ServiceError = { id, message, timestamp, nodeId?, severity?, action?, engineType?, operation?, modelName? }
```

#### `engine:<event>`

**Opt-in** (`engine:subscribe`). The notifications `nvpair-engine-manager` emits — `engine:ready`, `engine:state-changed` (full `EngineStatus`), `engine:models-changed` (`{engine, models}`, pushed when an engine's set of models loaded in memory changes), `engine:install-progress`, `engine:pull-progress` (live progress for a local model pull), `engine:remote-progress` (live progress for a remote install/pull) — re-emitted verbatim (their method names are already `engine:`-prefixed). Off by default.

The broker owns relayed download lifetimes, tagged internally by broker epoch
and engine-manager launch instance. Losing that worker publishes local
`engine:pull-progress` or `engine:remote-progress` with `stage:"interrupted"`,
the original `opId`, engine/model/node, and the retired `instanceId`. This is
not cancellation confirmation. Old-instance notifications cannot change a
replacement's downloads. Clients also interrupt rows on broker epoch changes
and worker restart/PID changes, allowing retry after a pending cancel.
Peer stream loss or verified-inventory removal is reported as interruption by
engine-manager.

Install progress is relayed without filling absent fields: an omitted `percent`
means an unmeasured stage, not zero percent or the previous download percentage.

#### `connection/cluster-identity` / `connection/cluster-auto-sync`

The change-only cluster signals `nvpair-node-settings` pushes when `cluster_id` / `cluster_auto_sync` change. Relayed verbatim and unconditionally — the same way the UI receives them from the settings subprocess directly.

### Requests (caller → broker)

#### `app:set-info`

Takes the local desktop's `{version, latestVersion?, updateStep?, remoteUpdates?,
requestId?, stepReason?}` and returns
`{"ok": true}`. Versions contain three dot-separated ASCII decimal parts without
leading zeros and are at most 32 characters. An omitted, null, or empty
`latestVersion` is treated as not known. An omitted or null `updateStep` is
empty; nonempty steps are `downloading`, `waiting`, `installing`, or `failed`.
`remoteUpdates` is true when remote updates are supported here and turned on.
`requestId`, the remote request the step belongs to, is 32 lowercase hex
characters; without a step it means that request's update was confirmed. The
record is for display and update progress, never for routing or trust.
`stepReason` is `busy` or `stopped` and needs the `failed` step. Params that
cannot decode into the record or fail value validation return `-32602` without
replacing the last accepted value.

`ok` acknowledges the broker's in-memory record, not delivery. The broker pushes
changes to a running node-info as `peerMetadata.app` and replays the current
record when node-info starts. Repeating the same record sends nothing. Only
requests with a matching client pin and an unchanged active peer admission
binding receive it; the record does not affect trust or routing.

#### `app:update-reply`

Takes `{requestId, accepted, reason?}`. `accepted` must be `true` or `false`,
each key must be spelled as shown and appear once, and no other key is allowed;
anything else returns `-32602` and leaves the question open. `reason` explains a
refusal: `disabled`, `already-current`, `not-latest`, `undone-before`,
`updating`, `unsupported`, `check-failed` or `unavailable`. Any other string
becomes `unavailable`.

The result is `{"ok": true}`. It arrives after the broker has recorded its
decision, so the desktop may call `app:get-update-gate` as soon as it has it. A
reply to no open question is ignored, as is one that arrives after the deadline.

The broker waits 20 s for the reply, then records `unavailable`; a relayed
question is bounded at 25 s, and at most 4 relayed questions wait at once,
apart from the limit on ordinary settings requests. Only one question is open
at a time, and another request ID meanwhile is refused with `updating`. A
repeat of the same request ID gets the same answer without asking again, for
the last 8 decided requests and for the latest accepted one, however old. A
repeat with a different version or caller is refused with `unavailable`. Any
answer for a paired node is `disabled` if the node has stopped being paired,
and an acceptance also if the permission has been turned off.

If the asking connection ends before the question is sent to the desktop, or
sending it fails (also when the desktop connection closes while the queued
notification waits for a reply), the desktop is not asked, engine-manager gets an error and the
same request ID can be asked again. If the connection ends after that,
engine-manager still gets an error, and the question stays open.

#### `app:get-update-gate`

Takes `{requestId}` and returns `{allowed, busy}`. The desktop polls the gate
from acceptance (including during the download) and calls it again before
handing over to the installer.

- `allowed` is true only for the most recently accepted request. For a paired
  node's request, that node must still be paired and the permission on; a setting
  that can't be read counts as off. This computer's own request needs neither.
  A broker restart forgets the request, so it is no longer allowed.
- `busy` reports work a restart would interrupt: jobs this node runs or sent
  elsewhere; engine setting changes; load option changes; engine and tool
  installs, engine uninstalls, model downloads and model deletes on this node;
  engine and tool installs, model downloads and model deletes sent to a paired
  node; and interruptible HTTP requests (including streams and upgrades) on
  the plaintext and cluster entrances of all four proxies. The broker asks the
  workers concurrently before checking permission. A stopped or missing proxy
  counts as idle; a running proxy or engine-manager that cannot confirm it is
  idle counts as busy. A missing engine-manager also counts as busy.

#### `app:update-nodes`

Takes `{nodes, version}` and starts an update run over those node IDs. It is
answered with the run, before any node is asked. It is refused with `-32602` when
the list is empty, repeats an ID, or names a node that is neither this computer
nor a verified paired node, and with `-32000` while another run is unfinished.
Only the broker's own client can call it, over stdio or the local `--ipc`
endpoint. Peers can't. For ordering, lifetime and how a verified record
completes a turn, see [Paired App Updates](../../docs/architecture.mdx#paired-app-updates).

```json
{"id":"0123456789abcdef0123456789abcdef","version":"1.5.0","nodes":[{"nodeId":"6f1c0d2e-1111-4222-8333-944455556666","name":"studio","state":"updating","reason":""},{"nodeId":"7a2d1e3f-1111-4222-8333-944455556666","name":"mini","state":"pending","reason":""}],"finished":false}
```

Nodes are updated one at a time, sorted by name, with this computer last. A
node's `state` is `pending`, `asking`, `updating`, `updated`, `failed` or
`not-started`. It is `updated` once its verified `app` record carries this
request's ID with no step at the target version or newer, which says the update
was confirmed, or it answers `already-current`. The run reads the record only
for progress, never for routing or trust. A record without this request's
ID, whatever its version or step, changes nothing. Any other end is `failed`; the
run finishes there and the later nodes are `not-started`.

A `failed` node's `reason` is one of:

- the answer's reason, such as `disabled`, `not-latest` or `unavailable`;
- `busy` or `stopped`, as the node's own failed update reports it, or empty;
- `offline`: unreachable when its turn came, or after three unanswered requests;
- `unpaired`: it is no longer paired;
- `undone`: this request was reported as failed at the target version, or after
  its record had shown that version;
- `timed-out`: 10 minutes after the first observed `installing` step, 10 minutes
  unreachable before that, or 75 minutes in all. The desktop reports `waiting`
  through staging, so staging does not start the install clock.

An unanswered request is sent again with the same request ID, three times in
all, 5 seconds apart. A record that carries that request ID shows it was
accepted.

Nodes are updated one at a time within a run only. A `failed` or `timed-out`
turn does not cancel an update the node has already accepted. If the client can
no longer be written to, no further node is asked, and a run whose start can't
be answered is not started.

The run is held in memory only. It is not resumed after the broker stops, so the
run that updates this computer ends when this computer restarts.

#### `app:get-update-run`

Returns `{"run": <run>}`: the current or last finished run, or `null` if this
broker has not started one.

#### `broker:resync`

Returns the current `{epoch, protocol}` so a client can invalidate stale caches
and then request current snapshots. It does not itself replay subscriptions or
return those snapshots. Both request and response are **unstamped**: the epoch
belongs inside `result`, not on the response envelope.

```json
{"jsonrpc":"2.0","id":1,"method":"broker:resync"}
{"jsonrpc":"2.0","id":1,"result":{"epoch":"27b5b4b2-15c3-4ccc-8938-51c985159020","protocol":2}}
```

#### `discovery:get-nodes`

Returns the broker's current snapshot of every node `nvpair-node-scanner` has reported as live on the network. The list is sorted by `id` for stable rendering.

```json
{"jsonrpc":"2.0","id":1,"method":"discovery:get-nodes"}
```

Response:

```json
{
  "jsonrpc":"2.0",
  "id":1,
  "result":{
    "nodes":[
      {
        "id":"MY-PC",
        "name":"MY-PC",
        "ipAddress":"192.168.1.10",
        "port":14318,
        "lastSeen":1748275200
      }
    ]
  }
}
```

The per-node payload uses **camelCase** keys at this external boundary, in contrast to the snake_case the internal discovery wire uses elsewhere in the codebase.

Field-by-field:

| Field | Type | Source |
|---|---|---|
| `id` | string | the node's mDNS instance name (its hostname) from the `_nvpair-node` record |
| `name` | string | Currently mirrors `id`; will diverge once a node can advertise a human-readable name. |
| `ipAddress` | string | the node's authoritative `ip=` (else the best-ranked advertised address); empty string when none is usable. |
| `port` | number | the node's `ni` (node-info) port from its `_nvpair-node` TXT, typically `14318`. |
| `lastSeen` | number | **Unix seconds**. Updated on every `discovery:node-discovered` / `discovery:node-updated` event the broker receives from the daemon; not refreshed by `discovery:get-nodes` itself (a pure read). |
| `trusted` | bool | peer identity proven over pinned cluster mTLS with a current authorization-bound proof; a claimed pinned UUID alone never grants trust. |
| `peerRecordId` | string | opaque proof binding for verified peers, or independent `preview:` / `manual:` record key for unverified previews and explicit manual configurations. |
| `identityVerification` | string | `local`, `verified`, `unverified`, or `manual`. Unverified records are keyed by `peerRecordId`, never their claimed host UUID; desktop adoption of these additive fields is follow-up work. |
| `clustered` | bool | whether this node belongs to some cluster (it advertises a `cluster-uuid`), independent of whether we're paired with it (`trusted`). A client uses it to suppress a cluster invite that an already-clustered peer would reject. Omitted (false) for standalone/unknown nodes. |
| `models` | string[] | the node's available model names, enriched by the daemon from the node's engine-manager `em` endpoint (`GET /v1/models`). Omitted when the node advertises no engine-manager or no engine is running. |
| `modelsByEngine` | object | the same models attributed to the engine that serves each (keyed by engine name, e.g. `ollama` / `lmstudio`). Additive alongside the flat `models` union. A present engine key with `[]` means its inventory was successfully queried and is empty; a missing key means it was not running/queryable. Omitted when no engine inventory was successfully reported. |
| `loadedByEngine` | object | the models currently **loaded in memory** for each engine (normally a subset of `modelsByEngine`), keyed by engine name. Enriched from the peer's `loadedByEngine`. An engine key with an empty list means "running, nothing loaded"; a missing key means loaded state wasn't reported. Omitted when no engine reports loaded state. |
| `app` | object (optional) | For display and update progress, never routing or trust; a `requestId` without `updateStep` means that request's update was confirmed. `{ version, latestVersion?, updateStep?, remoteUpdates?, requestId?, stepReason? }` from the current verified source for this row (scanner or manual probe). An invalid, missing, or withdrawn record is omitted. The broker rechecks the selected source's proof for every get and notification; it never substitutes the other source's record. Preview rows and this broker's own UUID omit it. App-only changes reach subscribed clients without updating worker routes, scheduler inventory or telemetry. The usual proof recovery checks still run. |
| `appUnreported` | boolean (optional) | Display-only; `true` when the selected source is a currently authorized, verified remote peer with no usable `app` record. Omitted on all other rows, including when proof is no longer current and while a manual source whose entry has moved to another row is being retired. Only the desktop-facing get and notification project it; it is never sent to the relay, scheduler, or proxies. |
| `engineNative` | object | the engine's **own** report of itself, enriched by the daemon from the node's engine-manager (`GET /v1/engine-stats`): `{ engine, supported, totals, rates, models, error?, observedAt? }`. `totals` holds the engine's cumulative counters and `rates` its **speeds** (average prefill and generation throughput) — there are no phase durations, because the engine's stats endpoint reports none. These are the engine's counters, which include traffic PAIR did not route, so a client must show them separately from PAIR's own numbers and never add the two together. `observedAt` is when the reading was taken (milliseconds since the epoch), and it advances on every sweep: a client computes staleness as `now - observedAt`, which is what tells a live but idle engine apart from one that stopped answering. Omitted when the node never produced a view: its engine publishes no admin API, or it could not be reached. A node whose fetch fails keeps the view it had. |

A node that the scanner reports as removed is deleted from the snapshot; `lastSeen` is not preserved for removed nodes. The response is wrapped in `{nodes: [...]}` (rather than a bare array) so we can grow summary fields later without breaking clients. An empty list is a normal early-startup state, not an error.

The broker also stores the scanner's richer per-node payload internally (`host`, all `addresses`, `txt`, `gpus`, `cpu`, `memory`); that data isn't currently exposed but will back future RPCs without re-querying the scanner.

#### `discovery:subscribe`

Opts the peer into the `discovery:nodes-changed` notification stream. The stream is **off by default** — a freshly connected peer receives no `discovery:nodes-changed` until it calls this. On a fresh subscription the broker immediately pushes one `discovery:nodes-changed` with the current snapshot (a baseline) right after the response, so a subscriber doesn't need a separate `discovery:get-nodes` to seed its view.

```json
{"jsonrpc":"2.0","id":6,"method":"discovery:subscribe"}
```

Response:

```json
{"jsonrpc":"2.0","id":6,"result":{"subscribed":true}}
```

Idempotent: subscribing while already subscribed returns `{"subscribed":true}` and does **not** re-send a baseline (the stream is already flowing). The subscription is per-connection state — it does not persist across reconnects.

#### `discovery:unsubscribe`

Stops the `discovery:nodes-changed` stream for this peer. The discovery store keeps tracking nodes; the peer simply stops being notified. `discovery:get-nodes` still works while unsubscribed.

```json
{"jsonrpc":"2.0","id":7,"method":"discovery:unsubscribe"}
```

Response:

```json
{"jsonrpc":"2.0","id":7,"result":{"subscribed":false}}
```

Idempotent: unsubscribing while not subscribed returns `{"subscribed":false}` with no error.

#### `ping`

Liveness check. Returns the broker's version and how long it has been running.

```json
{"jsonrpc":"2.0","id":2,"method":"ping"}
```

Response:

```json
{"jsonrpc":"2.0","id":2,"result":{"pong":true,"version":"0.5.0","uptime_ms":1234}}
```

#### `version`

Returns the broker's stamped version.

```json
{"jsonrpc":"2.0","id":3,"method":"version"}
```

Response:

```json
{"jsonrpc":"2.0","id":3,"result":{"version":"0.5.0"}}
```

#### `proxy:get-status`

Reports whether the supervised `ollama-proxy` is up and, if so, the HTTP port it bound. `ready` is `false` and `port` is `0` until the proxy emits its `ready` notification — and stays that way if no proxy is being supervised or the proxy has crashed — so the call is always safe and never errors. Answered locally from the broker's captured state (no round-trip to the proxy).

```json
{"jsonrpc":"2.0","id":8,"method":"proxy:get-status"}
```

Response (once the proxy is serving):

```json
{"jsonrpc":"2.0","id":8,"result":{"ready":true,"port":11435}}
```

`port` is the proxy's HTTP reverse-proxy listener — point an Ollama client at `http://localhost:<port>` to route inference traffic through it. The proxy comes up asynchronously, so a client typically polls this shortly after `app:ready` until `ready` is `true`.

#### `proxy:<method>` (generic relay)

Any request whose method starts with `proxy:` — except the reserved broker-local methods (`proxy:get-status`, `proxy:set-port`, and the subscription methods below) — is **forwarded to `ollama-proxy`** with the `proxy:` prefix stripped, and the proxy's result or error is relayed straight back to the caller unchanged. The `proxy:` prefix is the only translation: everything after it is the proxy's own native method name, and `params` pass through verbatim. This means the proxy's whole control plane is reachable through the broker without the broker enumerating individual methods. Current proxy methods include `nodes/list`, `node/select`, `node/selected`, `node/add-manual`, and `node/remove-manual` (see the `ollama-proxy` README for their params/results).

For example, to list the Ollama nodes the proxy currently knows and pin traffic to one:

```json
{"jsonrpc":"2.0","id":10,"method":"proxy:nodes/list"}
{"jsonrpc":"2.0","id":11,"method":"proxy:node/select","params":{"id":"MY-GPU-BOX"}}
```

The responses are exactly what the proxy returns (its payloads use the proxy's own snake_case `Node` schema — `id` / `host` / `port` / `addresses` / `txt` — not the camelCase `discovery:*` shape; the `proxy:` namespace is a deliberate exception kept thin to avoid coupling).

Two relay-specific error cases:

- If no proxy is being supervised (or it has exited), the broker replies with error `-32000` `"ollama-proxy not available"`.
- `proxy:shutdown` is **refused** with error `-32601` — the broker owns the proxy's lifecycle, so a client can't terminate it independently. Shut the broker down instead (which tears the proxy down with it).

#### `proxy:set-port`

**Intercepted, not relayed verbatim** — this is where the broker coordinates the engine ↔ proxy port conflict, because it's the only component that sees both. On `proxy:set-port {port}` the broker asks `nvpair-engine-manager` (`engine:get-installed`) which ports its **running** engines hold. If the requested port is free, it relays `set-port {port}` to the proxy unchanged. If a running engine already holds it, **the engine wins**: the broker bumps the proxy to the next free port, relays `set-port {effectivePort}`, and surfaces a sticky `warning` into the errors pipeline (id `ollama-proxy:port-bumped`, `action:"none"`) explaining the move; a later non-colliding `proxy:set-port` clears that warning. The conflict path **never changes an engine's port** — only the proxy is moved. The response is the proxy's own `set-port` result (`{version, port}` with the actually-bound port).

```json
{"jsonrpc":"2.0","id":9,"method":"proxy:set-port","params":{"port":11500}}
```

The same check runs whenever the proxy announces a (re)bound port (its restored port on startup), so a proxy that comes back up on a port a running engine has since taken is steered to a free one automatically. Error `-32000 "ollama-proxy not available"` when no proxy is supervised.

#### `lmstudio-proxy:get-status` / `lmstudio-proxy:subscribe` / `lmstudio-proxy:unsubscribe` / `lmstudio-proxy:<method>` (generic relay)

The LM Studio counterpart of the `proxy:*` surface runs the supervised `lmstudio-proxy` on compatibility port `:1234` and tracks the managed LM Studio backend on `:1235`. With managed port ownership enabled (the default), the broker identifies and moves an existing LM Studio server through engine-manager before allowing the proxy to claim `1234`; unknown owners are left untouched and force a warned proxy fallback. Disabling managed ownership preserves explicit custom backend and proxy ports. `lmstudio-proxy:get-status` reports the actual bound port; `lmstudio-proxy:subscribe` / `lmstudio-proxy:unsubscribe` opt into / out of its `lmstudio-proxy:<event>` stream; and any other `lmstudio-proxy:<method>` is relayed verbatim with the prefix stripped (`nodes/list`, `node/select`, `node/add-manual`, `node/remove-manual`, ...). `lmstudio-proxy:shutdown` is refused because the broker owns lifecycle ordering. Workload and error events feed the shared streams exactly as Ollama's do.

#### `proxy:subscribe`

Opts the peer into the `proxy:<event>` stream (off by default). On a fresh subscription the broker immediately replays the proxy's last `ready` payload as a baseline `proxy:ready` (if the proxy has come up), so a subscriber learns the port without a separate `proxy:get-status`.

```json
{"jsonrpc":"2.0","id":12,"method":"proxy:subscribe"}
```

Response:

```json
{"jsonrpc":"2.0","id":12,"result":{"subscribed":true}}
```

Idempotent: re-subscribing returns `{"subscribed":true}` and does not re-send a baseline. This is a reserved broker-local method — it is not forwarded to the proxy.

#### `proxy:unsubscribe`

Stops the `proxy:<event>` stream for this peer. Reserved broker-local; not forwarded. Idempotent.

```json
{"jsonrpc":"2.0","id":13,"method":"proxy:unsubscribe"}
```

Response:

```json
{"jsonrpc":"2.0","id":13,"result":{"subscribed":false}}
```

#### `workloads:subscribe`

Opts the peer into the `workloads:upsert` / `workloads:remove` stream (off by default). No baseline is pushed automatically; subscribe first, then call `workloads:get-initial` and merge by workload key so no transition can fall into a snapshot/subscribe gap.

The same subscription carries the `workloads:progress` live frames (see [`workloads:progress`](#workloadsprogress)); there is no separate subscription for them.

```json
{"jsonrpc":"2.0","id":14,"method":"workloads:subscribe"}
```

Response:

```json
{"jsonrpc":"2.0","id":14,"result":{"subscribed":true}}
```

Idempotent: re-subscribing returns `{"subscribed":true}`. Per-connection state; not persisted across reconnects.

#### `workloads:unsubscribe`

Stops the `workloads:*` stream for this peer. Idempotent.

```json
{"jsonrpc":"2.0","id":15,"method":"workloads:unsubscribe"}
```

Response:

```json
{"jsonrpc":"2.0","id":15,"result":{"subscribed":false}}
```

#### `workloads:get-initial`

Returns `{ "workloads": [Workload, ...] }`, the broker's full-fidelity current and historic workload snapshot. Active records are kept in memory; bounded completed/failed history is persisted across broker restarts. The scheduler uses an internal active-only replay of the same catalog when its subprocess restarts.

#### `metrics:get-node-metrics`

Returns `{ "nodes": [NodeSnapshot, ...] }`, the broker's full per-node inference-metrics snapshot. It is the same object the `metrics:node-metrics` push carries, and is how a client hydrates after subscribing.

The request returns current windowed rates. Subscribed clients get coalesced snapshots on completions and when samples expire from the 60-second window, including the transition to zero; an empty window needs no periodic push. The visible Overview also re-reads the snapshot every five seconds.

Each entry holds:

| Field | Meaning |
| --- | --- |
| `nodeId` | The node the totals belong to. A node that has served traffic but is idle now still appears, with zeroed rates. |
| `totals` | Totals **since the broker started** — they restart with the broker and are not the life of the engine: `requests`, the summed `prefillTokens`, `decodeTokens`, `cachedTokens`, `prefillMs`, `decodeMs` and `ttftMs`, plus the presence counters `tokenRequests`, `prefillRequests`, `decodeRequests` and `ttftRequests`. |
| `rates` | The node's current throughput over the broker's 60-second rolling window: `prefillTokensPerSecond`, `decodeTokensPerSecond` and the mean `meanTtftMs`. A rate whose denominator is zero is zero, never NaN. |
| `models` | The same totals broken down per model, ordered by model id. |

The **presence counters** are what make the totals readable. A rate of `0` is ambiguous on its own: an engine that reported no prefill duration looks identical to one that reported a zero-length prefill. A counter of zero means the engine never reported that value at all, so a consumer can show "not reported" instead of a real `0 tok/s`. `tokenRequests` counts the requests that reported at least one token count, `prefillRequests` and `decodeRequests` the requests that reported each phase duration, and `ttftRequests` the requests that reported a time-to-first-token — which is also the denominator of `meanTtftMs`, so a request without a TTFT cannot dilute the mean of the ones that had one.

The rates are computed over the broker's own clock, never by comparing a relayed event's timestamp to the local clock. Two members of the cluster can therefore hold slightly different sample sets at a window boundary and report slightly different instantaneous rates, while their totals agree exactly.

Only the values the engine reported are summed, so an absent value never contributes a zero to a sum it did not measure, and a reported zero contributes a zero for the reason a consumer can rely on. `cachedTokens` is the total the engines reported for the node's traffic — only oMLX reports a cached-token count, and a request that missed the prefix cache reports zero. The desktop shows that count per job, where the engine reported one; it shows no node-level cached total, because the node's totals carry no counter for the requests that reported a cached count, and such a total would read as a measured zero on a node whose engine never measured one.

#### `metrics:subscribe` / `metrics:unsubscribe`

Opt into / out of the `metrics:node-metrics` push (off by default, like `workloads:subscribe`). Acks `{ subscribed: bool }`. No baseline is pushed automatically — call `metrics:get-node-metrics` for the initial snapshot, exactly as with the workload stream.

```json
{"jsonrpc":"2.0","id":16,"method":"metrics:subscribe"}
{"jsonrpc":"2.0","id":16,"result":{"subscribed":true}}
```

Idempotent; per-connection state, not persisted across reconnects.

#### `errors:get-initial`

Returns the current `ServiceError[]` snapshot from `nvpair-errors` (an empty array when no datastore is supervised, so it never errors). Relayed to `nvpair-errors`' own `errors:get-initial`.

#### `errors:clear`

Clears a service error by id. Params: `{ "id": "<error id>" }`. The broker stamps the `clearedBy` attribution and forwards the clear to `nvpair-errors`; it acks `null` immediately, with the authoritative state change arriving on the next `errors:update`.

#### `errors:report`

Forwards a client-originated service error into `nvpair-errors`, letting a client surface its own operational errors (e.g. a model-pull failure the engine itself doesn't report) through the same registry that drives `errors:update`. Params are a `ServiceError` (`{ id, message, severity?, action?, ... }`); the broker fills in the origin `nodeId` and `timestamp` when omitted, exactly as it does for a supervised worker's report. Accepted in two forms: as a **notification** (fire-and-forget, mirroring how a worker emits one on its stdout) or as a **request** (acked `null` once received — like `errors:clear`, the authoritative state change arrives on the next `errors:update`; an empty `id` is rejected with `-32602`).

#### `engine:subscribe` / `engine:unsubscribe`

Opt into / out of existing engine events and the broker inspection events below (off by default). Acks `{ subscribed: bool }`. No baseline is replayed — call `engine:get-installed` for installed engines or `broker:inspect-engine-updates` for local inspection.

#### `broker:inspect-engine-updates`

Read-only local IPC. Params must be exactly an empty object (`{}`); omitted,
nonempty, or malformed params return `-32602`. This is not a peer or HTTP
method and accepts no target. The result is `{ generation, instanceId,
revision, entries }`. Entries are in the order `ollama`, `llamacpp`, `lmstudio`,
`omlx`; each contains `engine`, `state`, `reason`, and optionally
`installedVersion` and `bundleVersion`. See the engine-manager's [inspection
contract](../nvpair-engine-manager/README.md#local-bundled-engine-inspection-internal-worker-ipc)
for what those facts mean. Inspection never installs or reinstalls an engine.

Subscribe with `engine:subscribe` before the initial read. Subscribed clients
receive `broker:engine-updates-changed` with the same full snapshot shape and
`broker:engine-updates-source` with `{ generation, ready }` on source
retirement, activation, and invalidation. The source generation strictly
increases within a broker epoch and is independent of the worker's `revision`
and the relay's `seq`. A worker must be registered and ready before activation.
Only notifications carry `epoch` and `seq`.

A malformed change from the active worker advances the source generation and
publishes `ready: false`, fencing in-flight reads and suppressing further
changes from that source. Desktop and TUI must clear entries on a newer source
event, discard older reads and events, and not automatically inspect while
`ready` is false. An explicit retry may still call `broker:inspect-engine-updates`
with `{}`. If the same worker returns a valid snapshot, the broker advances the
generation again, queues `ready: true` before the retry response, and stamps
the response with that same new generation. Treat `ready: true` as a normal
activation and coalesce one fresh hydration read. Clients that receive the
retry response first must not use it to mark a known retired source ready.
A failed retry leaves the source unavailable; no notification or broker timer
triggers a retry. On reconnect, resubscribe and request the initial snapshot.

The broker returns `-32000` (inspection unavailable) if the source cannot be
read or is superseded before the result can be queued, or if the worker fails,
times out, returns an invalid result, or does not implement inspection. A
malformed event from a retired worker cannot invalidate its successor. The
internal names `engine:inspect-updates` and `engine:updates-changed` are not
part of the generic relay. Neither the internal names nor the broker-owned
events are forwarded verbatim from workers. There is no polling or legacy fallback.

#### `engine:<method>` (generic relay)

Model pulls carry `opId` through unchanged. `engine:cancel-pull` and
`engine:remote-cancel-pull` return `{ accepted: bool }` without waiting for stop;
the original pull's terminal update confirms the outcome. Pull progress carries
`model`, `opId` and adapter-reported `canCancel`. Engine-manager owns tracking,
confirmation and verified pinned-peer admission; the broker neither deletes
cache files nor synthesizes stopped state. Cancel acceptance is bounded by
`engineCancelRelayTimeout` (10 s), between engine-manager's 5 s and clients'
15 s. `enginePullRelayTimeout` (31 min) bounds pull replies, outside the worker's
30 min action plus bounded stop and inside the clients' 32 min envelope.

`engine:model-catalog` relays the Go-owned llama.cpp catalog with a 25-second
budget outside the worker's 20-second metadata deadline. Existing action/pull,
cancel and remote methods also support PAIR-owned llama.cpp cache operations;
see the engine-manager [cache contract](../nvpair-engine-manager/LLAMACPP.md#go-model-hub-and-owned-cache).

Any other `engine:*` request is forwarded to `nvpair-engine-manager` verbatim and its response relayed straight back. This covers the whole engine control plane: `engine:get-installed`, `engine:describe`, `engine:status`, `engine:install`, `engine:uninstall`, `engine:start`, `engine:stop`, `engine:restart`, `engine:set-port`, `engine:action`, `engine:logs`, `engine:errors`, `engine:models`. (`engine:set-port` persists the engine's server port as a manifest override that survives a restart — see the `nvpair-engine-manager` README.) Lifecycle ops run for minutes (reporting progress via the `engine:install-progress` / `engine:state-changed` push events), so the relay imposes **no broker-side timeout** — fire the request and watch the event stream for the outcome. Error `-32000 "engine-manager not available"` when no engine-manager is supervised.

`engine:repair`, `engine:intent-status`, and `engine:reset-intent` are relayed
verbatim to the local engine-manager, bypassing the Ollama and LM Studio
managed-port gates because they do not probe listeners. The broker refreshes
cached settings after `engine:repair`. See the worker's
[recovery contract](../nvpair-engine-manager/README.md#engine-coordination-and-recovery).

The broker's prepare-shutdown request and subsequent stdin close join the same
engine-manager shutdown sweep; the EOF backstop remains, without re-probing
foreign listeners a second time. Failed actionable stops can still be retried.

Engine-manager's internal `engine:settings-request{id, method}` is handled
separately from subscriptions. Only `settings/get-engine-allow-lan-bind` is
forwarded to node-settings, with a two-second bound, and the correlated
`engine:settings-reply{id, result, error?}` goes directly to the captured worker.
It is read-only and is never broadcast to desktop or TUI clients. Missing workers
and failed reads deny the non-loopback override.

#### `settings/<method>` (generic relay)

Any `settings/*` request is forwarded to `nvpair-node-settings` and its response relayed back: `settings/get-force-ports`, `settings/set-force-ports`, `settings/get-cluster-id`, `settings/set-cluster-id`, `settings/get-cluster-auto-sync`, `settings/set-cluster-auto-sync`, `settings/get-cluster-friendly-name`, `settings/set-cluster-friendly-name`, `settings/get-telemetry-config`, `settings/set-telemetry-config`, `settings/get-remote-app-updates`, `settings/set-remote-app-updates`. Error `-32000 "node-settings not available"` when no settings worker is supervised.

The remote-app-updates pair takes and returns `{"value": bool}` (the setter answers `{"ok": true}`). It is the permission for paired nodes to update PAIR on this computer, off by default. Only this computer's broker client can change it; no network endpoint forwards it. A setting that can't be read, including this request failing, counts as off. When the set fails, only `-32603` means the old value was kept; after any other failure (the relay gives up after 5 s with `-32000`, but the save may still finish) read the value again.

#### `telemetry/get-status`

Returns the desired telemetry snapshot (`revision`, `enabled`, `collectorPort`,
`recordPayloads`, `payloadConsentVersion`, `payloadPolicyVersion`) plus:

- `workers`: one entry for each of `proxy`, `lmstudio-proxy`, and `omlx-proxy`,
  with `name`, `appliedRevision`, `state` (`applied`, `pending`, `failed`, or
  `unavailable`), `error`, `lastExportOk`, `lastExportError`, and
  `lastExportErrorAt`. Delivery health comes from `telemetry/status` (2-second
  timeout per ready worker); unavailable health values are null.
- `containerState`, `collectorReachable`, `uiUrl` (always
  `http://127.0.0.1:6006`), and `imageVersion`. The collector TCP probe targets
  `127.0.0.1:<collectorPort>`.
- `bindingsLoopbackOnly`: true only when every `HostConfig.PortBindings`
  binding has `HostIp` equal to `127.0.0.1`; null with no container.
- `managedConfig`: `current` when the running container's `nvpair.managed-config`
  label matches the canonical rendered configuration hash, `outdated` otherwise,
  or `missing` with no container. The canonical SHA-256 is computed with the
  managed-config label value empty, then inserted into the final render.
- `imageVersion`: the pinned Phoenix release tag (`version-20.23.0`).
- `storage`: `{ "bytes": integer|null, "volumes": [{ "name": string,
  "bytes": integer|null }], "measuredAt": string|null, "error": string|null }`.
  Only volumes labelled `com.docker.compose.volume=nvpair-phoenix-data` count,
  including earlier PAIR Compose projects. Measurement has a 10-second timeout;
  any command/decoding/missing-size failure returns `bytes: null` and an error,
  not a misleading zero. Successful measurements include a UTC RFC3339 timestamp
  and a sum of the listed volume sizes (zero with an empty array when none exist).
  Sizes come from Docker's formatted disk usage and inherit its rounding.

The broker loads `settings/get-telemetry-config` whenever settings announces ready,
including restarts, and consumes/forwards `settings/telemetry-changed` snapshots.
Until settings has ever loaded, the desired policy is disabled at revision 0,
port 4317, with no payload recording or consent. If the settings worker becomes
unavailable after loading, the broker retains the last loaded desired revision
and all configuration fields (the user's persisted choice). Proxies restarted
while settings is unavailable receive that retained configuration. When settings
returns and announces ready, the broker reloads and reconciles as usual.
Proxies start disabled; after every proxy ready and desired change, serialized
`telemetry/configure` requests (5-second timeout each) apply the latest desired
policy. Failed application is reported separately from desired state.

Status no longer includes `endpoint`, `currentVersion`, `updateAvailable`, or
`latestVersion`, and reading status does not initiate an image update check.
Collector lifecycle operations remain separate from proxy tracing policy.
`telemetry/check-update` and `telemetry/update` have been removed (error `-32601`).
Phoenix updates now ship as reviewed, pinned images with PAIR releases.

#### `telemetry/start`

Renders the broker's embedded Compose template to
`<appdir>/telemetry/phoenix-compose.yml` (0644) and runs
`docker compose -p nvpair-telemetry -f <that file> up -d`. No custom Compose
path or environment override is supported. The image is release-tagged and
manifest-digest pinned. Only `127.0.0.1:6006:6006` (UI/HTTP) and
`127.0.0.1:<collectorPort>:4317` (gRPC) are published. The named data volume is
`nvpair-phoenix-data`; both container and volume carry `nvpair.managed=true`.

If `nvpair-phoenix` belongs to a different Compose project (or none), only that
container is force-stopped and removed before startup; no volumes or other
containers are removed. After a quick start the broker probes reachability for
up to 2 seconds. Startup taking over 1.5 seconds returns `starting` and continues
in the background, probing for up to 45 seconds after Compose completes.
Returns the updated `TelemetryStatusResult`.

#### `telemetry/stop`

Stops the managed Arize Phoenix container via
`docker compose -p nvpair-telemetry -f <appdir>/telemetry/phoenix-compose.yml stop`
and returns the updated `TelemetryStatusResult`. Its named trace-data volume is
retained; this is not trace deletion or proxy tracing disablement.

#### `telemetry/purge-storage`

Permanently deletes PAIR-created Phoenix trace volumes on this machine. Requires
params `{ "confirm": "delete-traces" }`; a wrong, missing, or malformed confirmation
returns `-32602` without Docker operations. This does not disable tracing policy.

Cancels pending startup and stops the managed Compose deployment (20-second
command timeout), then enumerates **only** volumes labelled
`com.docker.compose.volume=nvpair-phoenix-data`. This includes earlier PAIR
Compose projects, not just the current `nvpair-telemetry` project. A stop or
volume-list failure returns `-32000` without attempting volume deletion.

For each labelled volume, lists all referencing containers. Any running container
(including non-PAIR containers), paused/restarting container, unknown state, or
failed users lookup refuses deletion. When safe, removes a stopped container named
exactly `nvpair-phoenix` referencing that volume, then runs `docker volume rm
<name>`. Other containers and unlabelled/unrelated volumes are never removed.
Volume removal is not forced; references from other stopped containers can cause
Docker to refuse it. No `prune` command is used. Phoenix stays stopped; deletion
is not automatically followed by a restart.

Returns `{ "removed": ["volume-name"], "refused": [{ "name": "volume-name",
"reason": "description" }], "storage": <storage object above> }`. Per-volume
failures are reported in `refused` and do not prevent attempts on the other
labelled volumes. `storage` is a fresh post-purge measurement, which can itself
report an error even when deletion succeeded.

#### `node/add` / `node/remove` / `nodes/list` (manual nodes)

Relayed to `nvpair-manual-nodes`. `node/add` (`{ address, kind?, name?, tls_port?, mtls? }`) registers a user-added node and probes it; `node/remove` (`{ id }`) drops it; `nodes/list` returns the tracked manual nodes. Manually added nodes also surface in the shared `discovery:get-nodes` / `discovery:nodes-changed` snapshot — the broker merges `nvpair-manual-nodes`' `node/discovered|updated|removed` into the same store the scanner feeds. Separately from 10-second topology probes, `nvpair-manual-nodes` runs a 2 s ± 250 ms telemetry loop emitting internal `node/telemetry` frames (`id`, `hostUuid`, `gpuUtilizationPct`, `telemetryValid`, `msSince`, `sampleSeq`) for reachable nodes; the broker ingests these observations into its scheduling telemetry cache without modifying discovery state or proxy bindings. The broker persists successful `node/add` operations to `configs/manual-nodes.json` in the per-user data directory and replays them into a replacement `nvpair-manual-nodes` worker after startup; successful `node/remove` operations update the same durable list. Error `-32000 "manual-nodes not available"` when no manual-nodes worker is supervised.

**Persistent intent.** `kind` is `pair` or `engine`; omission conservatively means `pair`. The broker persists kind and replays it on worker/broker restart. Historical entries without kind are rewritten as `pair` before replay, so former bare engines need explicit removal/re-addition as **Engine only**. Unknown kinds fail closed. Status includes kind and `identityVerification`; automatically tracked cluster addresses are marked `from_cluster: true`, not user-configured entries. A remembered `peer_uuid` associates an address for offline lifecycle removal, never for routing authorization. The broker consumes internal `cluster:pairing-completed` (`{ address, peerUuid, clusterId, admissionEpoch }`) only from its supervised cluster-manager after authenticated pairing commit. The original dial hostname associates matching manual PAIR aliases even before node-info proof and when the roster holds an observed numeric address. Only a current roster member with the same cluster/admission can persist an association; obsolete or removed completions are ignored. During an in-flight unpair, up to 16 original-address hints may be retained only until that request ends, to forget unassociated aliases even if the roster file already reflects removal when the ordered notification is consumed. Hints are never persisted or used for identity/routing. A non-empty persisted `peer_uuid` is authoritative for that entry: cached identities, reused addresses and hints cannot select it for a different peer's removal. Cached inventory can seed an unassociated entry but cannot replace an existing association, including on ordinary re-add. Deletion rechecks the association under the persistence lock so an in-flight reassociation is preserved. The event is never forwarded to desktop/TUI or admitted as peer inventory.

**Manual → routing bridge.** Verified PAIR entries enter the authenticated relay with their manual address and proven service map, using pinned mTLS just like verified discovered peers. Unverified PAIR entries remain `preview:<sha>` and never route. Only explicitly chosen `engine` entries use `node/add-manual`, under `manual:<hash>` and verification `manual`, for reachable Ollama, LM Studio and oMLX engines. They trust no PAIR claims and provide no scheduling telemetry. Failed probes or worker retirement withdraw live routing without forgetting durable intent. A missing proxy makes that leg a no-op.

**Manual probe loss and workloads.** A failed manual probe withdraws that source's route, scheduling telemetry and decision inventory immediately. Before publishing the preview, the broker clears the old manual row's app record; a surviving scanner row keeps its own record, and a surviving alias can supply its own on reprojection. If no verified source survives the withdrawal, the broker waits 30 seconds before inferring workload failures. Current proof from any manual alias or the scanner cancels the wait; a later miss starts a new one. The deadline only fails jobs whose records have not changed since selection, and only while the same wait is still current and the peer has no valid inventory. Local proxy reports, relayed reports for locally undiscovered participants, and real terminal events still apply. Removing the alias, changing its configured address, proving a replacement identity, or losing trust in the original peer bypasses the wait if no valid source survives. A trust refresh rechecks each alias using its own cached status, even when another alias supplies the preferred route. A manual-nodes worker restart preserves pending waits, but still retires live claims as before. Broker shutdown cancels pending waits.

**Manual-node engine view.** A manual node carries the same `engineNative` field a discovered node carries: the engine's own counters, rates and active models, as `nvpair-manual-nodes` read them from the node's engine-manager over the peer's pinned mTLS path (the same path the model list is read over). The broker projects the field onto the manual node's record in both the discovery store the `discovery:get-nodes` snapshot is taken from and the internal relay directory that feeds service subscribers, so a manual node and a discovered node present the engine's view identically. Without it, a manual node's record would carry no engine view at all: the node-scanner, which fetches the view for the nodes it discovers over mDNS, never sees a manual node.

#### `cluster:<method>` / `nodes:<method>` (generic relay)

After successful `nodes:remove`, the broker also forgets every associated manual
PAIR address (including remembered associations when offline). Failed unpair keeps
them; cleanup errors are surfaced to the caller. This shared behavior covers both
desktop and TUI clients. Bare-engine entries remain independent.

Any request whose method starts with `cluster:` or `nodes:` is **forwarded to `nvpair-cluster-manager`** verbatim (no prefix stripping — these are the manager's own native namespaces), and the manager's result or JSON-RPC error is relayed straight back to the caller unchanged. As with the proxy relay this means the cluster-manager's whole surface is reachable through the broker without enumerating individual methods. Current methods include `cluster:get-node-id`, `cluster:set-identity`, `cluster:create`, `cluster:invite-node`, `cluster:respond-to-invite`, `cluster:cancel-invite`, `cluster:invite-status`, `nodes:get-initial`, and `nodes:remove` (see the [`nvpair-cluster-manager` README](../nvpair-cluster-manager/README.md) for their params/results and app-defined error codes).

For pairing, the broker preserves the optional `attemptsRemaining` on pending
`cluster:respond-to-invite` and `cluster:invite-status` results. It neither
counts attempts nor resends submissions. Terminal results omit the count and
retain the manager’s failure reason, including `pin-attempts-exhausted` or
`incorrect-pin` when the peer did not confirm retry support.

The cluster-manager also pushes notifications (`cluster:invite-received`, `cluster:invite-canceled`, `cluster:identity-changed`, `nodes:changed`, ...); the broker forwards them to the caller verbatim. Unlike `proxy:<event>` / `workloads:*` these are **not opt-in** — there is no `cluster:subscribe`; the events always flow.

If no cluster-manager is being supervised (or it has exited), the broker replies with error `-32000` `"nvpair-cluster-manager not available"`. Because pairing calls drive multi-round-trip inter-node network exchanges, the relay's per-call timeout is 30 s (vs. the proxy's 5 s).

#### `shutdown`

Acknowledges, then terminates the broker. All started proxies close ingress concurrently before engine-manager is asked to stop engines (`engine:prepare-shutdown`, bounded by the preparation allowance below). Started worker subprocesses then join concurrently, not one at a time. Stdin closure allows 3 s for ordinary workers or 6 s for engine-manager, followed by terminate and kill waits of at most 2 s each. Every wait is clipped to a shared 10 s teardown deadline. The ingress phase (including the heartbeat join) is capped at the first 2 s: each proxy gets at most 1 s after EOF and 500 ms each for terminate and kill. This reserves at least 2 s for engine preparation and 6 s for the final concurrent workers' EOF cleanup. Preparation may use unused ingress time but must stop with the final 6 s still reserved. No per-worker floor extends an exhausted deadline. Workload-history flushing has a separate 5 s join allowance, within the 15 s desktop/TUI shutdown window. Runtime worker restarts do not arm the teardown deadline. On Windows, engine-manager is not forcibly terminated mid-cleanup; its join is abandoned instead. Bounded joins are not proof of orphan-free engine cleanup.

```json
{"jsonrpc":"2.0","id":4,"method":"shutdown"}
```

#### `log/set-level`

Standard NVPAIR log-level toggle (see `shared/applog`). Accepts `debug` \| `info` \| `warn` \| `error`. The broker applies the level to itself and then **fans it out to every child subprocess it supervises** (the scanner, and — when running — node-info, the proxy, the workload-manager, the cluster-manager, and the job-scheduler) by forwarding a `log/set-level` notification down each child's stdin, so a single call adjusts the whole process tree. The response reflects the broker's own resolved level; child forwarding is best-effort (a child that's mid-teardown or never started is skipped and logged, never failing the call).

```json
{"jsonrpc":"2.0","id":5,"method":"log/set-level","params":{"level":"debug"}}
```

Response:

```json
{"jsonrpc":"2.0","id":5,"result":{"level":"debug"}}
```

## Shutdown

The broker shuts down on:

- stdin EOF (parent closed the pipe) or IPC peer disconnect
- `SIGINT` / `SIGTERM`
- A `shutdown` JSON-RPC request

## Running

The broker needs `nvpair-node-scanner` reachable as a sibling file in its working directory (or via `--scanner-path`); it also looks for `nvpair-node-info` (or via `--node-info-path`), `ollama-proxy` (or via `--proxy-path`), `nvpair-workload-manager` (or via `--workload-manager-path`), and `nvpair-cluster-manager` (or via `--cluster-manager-path`) the same way (plus lmstudio-proxy / errors / engine-manager / manual-nodes / settings), though all but the scanner are optional. The simplest local layout is to put all the built `.exe`s next to each other — which is exactly how the installer lays them out.

Quick smoke test in stdio mode (PowerShell, run from a directory that has the worker binaries — at minimum `nvpair-node-scanner`, plus `nvpair-node-info` if you want the local inventory server, `ollama-proxy` if you want the local Ollama proxy, `nvpair-workload-manager` if you want the cluster workload relay, and `nvpair-cluster-manager` if you want cluster pairing):

```powershell
'{"jsonrpc":"2.0","id":1,"method":"discovery:get-nodes"}' | .\nvpair-ui-broker.exe
```

You should see an `app:ready` notification followed by a `discovery:get-nodes` response. The `nodes` array will likely be empty on the first request — mDNS browsing needs a few seconds to populate the store. Issue the call again after a short wait to see real entries (assuming an `_nvpair-node._tcp` record is live on the LAN). To watch live updates, subscribe to the push stream first — every store change then pushes a `discovery:nodes-changed` notification:

```powershell
'{"jsonrpc":"2.0","id":1,"method":"discovery:subscribe"}' | .\nvpair-ui-broker.exe
```

Pass explicit worker paths:

```powershell
.\nvpair-ui-broker.exe --scanner-path C:\path\to\nvpair-node-scanner.exe --node-info-path C:\path\to\nvpair-node-info.exe --proxy-path C:\path\to\ollama-proxy.exe --workload-manager-path C:\path\to\nvpair-workload-manager.exe --errors-path C:\path\to\nvpair-errors.exe --engine-manager-path C:\path\to\nvpair-engine-manager.exe --manual-nodes-path C:\path\to\nvpair-manual-nodes.exe --settings-path C:\path\to\nvpair-node-settings.exe --cluster-manager-path C:\path\to\nvpair-cluster-manager.exe
```

Attach to a pre-existing endpoint:

```powershell
# Windows named pipe (the UI process must already be listening on it)
.\nvpair-ui-broker.exe --ipc \\.\pipe\nvpair-ui-broker
```

```bash
# Unix domain socket (the UI process must already be listening on it)
./nvpair-ui-broker --ipc /tmp/nvpair-ui-broker.sock
```

## What this version intentionally does NOT do (yet)

- **Engine-advertise control surface.** Engine registration is auto-driven only: the broker tracks local ollama / LM Studio on their fixed coordinates and registers `ol` / `lm` with the daemon while up. There's no manual-advertise RPC (custom service, port, name, or TXT), and no way to advertise anything other than the detected engines.
- **node-info control surface.** The broker passes its cluster directory and local node ID, pushes demand and log-level controls, and publishes broker-owned service metadata via `nodeinfo:set-peer-metadata`. Public hardware previews remain available; only pinned mTLS inventory can feed service decisions. There is no public reconfiguration RPC or custom node-info port through the broker.
- **Per-event push semantics.** `discovery:nodes-changed` always carries the full current snapshot, not a delta. For small N this is fine and lets the client treat the payload as authoritative without state reconciliation. `errors:update` is likewise a full snapshot.
- **BYO-TLS peer authorization.** Operator CA trust and plaintext previews do not establish PAIR peer identity. Service inventory requires pinned cluster mTLS and matching authenticated metadata; older peers lacking that metadata remain previews until upgraded.
- **Per-worker log-level granularity.** `log/set-level` fans the broker's single level out to every running child, but there's no way to set a different level per worker — it's one level for the whole process tree.
- **AuthN / AuthZ.** Transport security relies on the parent's pipe / socket ACL. There is no per-message token.
- **HTTP / WebSocket transport.** JSON-RPC over stdio or pipe only — no web bridge yet. Likely lives in a separate component if/when added.
- **Automatic workload baseline on subscribe.** `workloads:subscribe` starts only the live stream; clients explicitly request `workloads:get-initial` after subscribing and merge overlapping records. The broker persists bounded terminal history, while active state is rebuilt from live workload reconciliation rather than treated as durable across a full process-tree restart.

Proxy completion notifications preserve the `cache_affinity` boolean unchanged for
all three engines, including `omlx-proxy:proxy/request`. It describes passive router
affinity, not an engine-confirmed KV-cache hit.
