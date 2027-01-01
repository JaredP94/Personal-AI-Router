<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# oMLX Proxy

A discovery-aware HTTP reverse proxy for oMLX nodes on the local network (Apple Silicon / MLX). It runs no mDNS browse of its own: its routing targets come from the broker's discovery relay (it sends `discovery:subscribe {services:[om]}` and replaces its routing overlay from each pushed `discovery:nodes` snapshot) plus user-added manual nodes. It forwards HTTP requests to the selected node, aggregates the model-list route across candidate nodes, and exposes a bidirectional JSON-RPC 2.0 control channel over stdio (or an IPC socket).

> **OpenAI API Compatibility.** This proxy shares identical routing, failover, CORS, and node-selection behavior with [`lmstudio-proxy`](../lmstudio-proxy/README.md) and [`ollama-proxy`](../ollama-proxy/README.md). It subscribes to the discovery relay for `om` nodes, forwards the OpenAI-compatible inference routes (`/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/responses`), tags workloads `omlx`, and persists its port to `omlx-proxy-port.json`.

The local routing endpoint buffers at most **32 MiB per request body** for replay. Larger bodies return HTTP 413 before dispatch; incomplete reads are not forwarded. This is not a limit on streamed responses or terminal peer ingress.

## OpenAI Responses API

`POST /v1/responses` selects from owners of the requested model and tracks a dispatched model-bearing request as one workload, including across pre-output failover. The engine must serve Responses natively. Response IDs are not shared between engines; PAIR does not guarantee stateful follow-ups, retrieval or cancellation on a different peer.

While a model-bearing Responses job is running, the serving oMLX proxy can report the engine’s own progress when its response includes a request ID and its activity endpoint reports a matching row. This works for local and peer-served jobs without extracting prompts or completions from the Responses stream.

## Anthropic Messages API

`POST /v1/messages` is an inference route, supported with **oMLX
0.1.0 or newer** (see the engine's [route registration](https://github.com/jundot/omlx/blob/v0.1.0/omlx/server.py)).
The body’s `model` selects eligible owners through the same selection,
scheduler, failover, and workload path as other inference routes. PAIR performs
no protocol translation: the request body and response, including SSE with
`stream: true`, pass through unchanged. SSE is flushed as it arrives;
the existing first-body deadline and cooldown rules apply, and no attempt is
retried after response bytes reach the client.

`x-api-key` and `anthropic-version` follow existing request-header forwarding;
`x-api-key` is not PAIR authentication. Existing proxy authentication and
loopback/cluster policies are unchanged.

PAIR does not negotiate engine API versions. An older engine without this
endpoint returns its HTTP error (typically `404`); that status may try the next
eligible model owner, but only within the existing finite candidate list.
If none supports the endpoint, the final engine error is returned, not translated
or redirected to another model. Upgrade the serving engines to use this route.

## Worker control health

An id-bearing `worker/health` request (no params) returns `{"ok":true}` with
that same id, inline on the stdin dispatch loop. Notifications receive no
response. This checks control-loop responsiveness, not engine, HTTP listener,
or domain readiness; it does not wait for engine operations.

## Build

```bash
go build -o omlx-proxy .
```

## Usage

```
omlx-proxy [flags]
```

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--port` | `1234` | HTTP listen port for request forwarding |
| `--ignore-persisted-port` | `false` | Use `--port` even when a prior runtime port was saved |
| `--ipc` | *(empty — use stdio)* | Path to a Unix domain socket or Windows named pipe for IPC |
| `--response-header-timeout` | `$NVPAIR_PROXY_RESPONSE_HEADER_TIMEOUT`, else `120s` | Upstream response-header deadline only (Go duration, e.g. `10m`). Does not limit prefill after headers. An invalid or non-positive value keeps the unchanged `120s` default |
| `--first-body-timeout` | `$NVPAIR_PROXY_FIRST_BODY_TIMEOUT`, else `0` (disabled) | Opt-in, independent wait for initial successful inference body bytes after headers (Go duration, e.g. `10m`). No post-header deadline by default. The flag overrides the environment; `0` explicitly disables it even if the environment opts in. Invalid or negative values leave it disabled |
| `--cluster-dir` | *(empty)* | Cluster trust directory (`node.crt`/`node.key` plus trusted pins). Enables the LAN mTLS inference ingress while this node is a cluster member; empty means no ingress and no peer candidates. |
| `--log-level` | *(`$NVPAIR_LOG_LEVEL`, else `info`)* | Initial log level: `debug`, `info`, `warn`, or `error`. Changeable at runtime with `log/set-level`. |
| `--version` | | Print version and exit |

### HTTP Reverse Proxy

The proxy listens on `--port` (default 1234) and forwards incoming HTTP requests to the currently active oMLX node — except the model-list route `GET /v1/models`, which is queried across every candidate node concurrently and merged into one de-duplicated inventory. Point your OpenAI-compatible client at `http://localhost:1234` and the proxy handles routing.

**Cluster ingress.** The listener carries two personalities, demultiplexed by each connection's first byte. Plaintext HTTP is accepted only from loopback; a LAN caller is refused. When `--cluster-dir` shows this node is a cluster member, the same listener also terminates cluster mTLS: a peer whose client certificate matches one of this node's pins is forwarded straight to the local engine reported by `node/set-local-backend`, and is never re-routed onward to another node. Membership and pins are re-derived per request, so joining or leaving a cluster needs no restart.

**Persisted port.** A port chosen at runtime via the `set-port` request (see below) is saved as `omlx-proxy-port.json` in the per-user data dir and **restored on startup**, taking precedence over `--port`/the default. Any stored port is honoured.

Node selection:
- **Eligibility**: Before routing model-bearing inference, the proxy keeps only nodes whose current oMLX inventory advertises the exact requested model ID. An empty or non-matching inventory is excluded until a later discovery update; if no advertised owner is routable, the proxy returns a local `502`.
- **Auto**: When no eligible node is explicitly selected, the proxy follows `node/set-priority` (see below), then discovered nodes in stable ID order.
- **Priority (scheduler-driven)**: The Job Scheduler ranks the cluster least-loaded-first by pending workload plus smoothed GPU pressure and, via `nvpair-ui-broker`, pushes the ordered node list with those per-node counts to this proxy with `node/set-priority`. Auto routing sends the request to the listed node carrying the least estimated load. See [`nvpair-job-scheduler`](../nvpair-job-scheduler/README.md).
- **Manual**: Use the `node/select` JSON-RPC method to pin traffic to a specific node. A manual pin **overrides the priority list only when that node is eligible** for the requested model.
- **Failover**: If the selected node disappears from the discovery set, the proxy falls back to auto-select and emits a `node/selection-changed` notification. A transport error or retryable status, including a model `404` from an advertised owner with stale inventory, steps to the next eligible owner. Successful inference responses wait for initial body bytes (or a valid empty EOF) before committing. Pre-commit body read failures retry by default within the same candidate list. There is no first-body deadline unless `--first-body-timeout` / `NVPAIR_PROXY_FIRST_BODY_TIMEOUT` explicitly opts in; only then can post-header silence trigger timeout-based retry. Once committed, a stream is never retried. Failover keeps one request/workload identity.
- **Deadline cooldown**: A full response-header wait with no answer, or an explicitly enabled inference first-body deadline with no content, moves that candidate behind its eligible peers for one configured response-header duration. This stable demotion overrides selection, reservations, and prefix affinity but never excludes a node: a sole candidate, or a candidate after its peers fail, is still tried. State is per proxy process, in memory only; time expiry or a successful response clears it. Fast errors and caller cancellation neither set nor clear it. Header-stall cooldown remains on by default with the unchanged `120s` header deadline; first-body timing is off by default to avoid interrupting legitimate long-context prefill. See [troubleshooting](../../docs/troubleshooting.mdx#requests-are-silent-after-headers) before enabling it.

### IPC Transport

By default the proxy communicates over **stdin/stdout** using newline-delimited JSON-RPC 2.0 (one message per line). All diagnostic logging goes to **stderr**.

For environments where stdout may conflict with the host process (e.g. Electron), pass `--ipc` to redirect the JSON-RPC channel to a named socket or pipe. The parent process should create and listen on the endpoint before spawning the proxy.

```bash
# Default: stdin/stdout
omlx-proxy

# Unix domain socket
omlx-proxy --ipc /tmp/omlx-proxy.sock

# Windows named pipe
omlx-proxy --ipc \\.\pipe\omlx-proxy
```

## JSON-RPC 2.0 Protocol

All messages conform to the [JSON-RPC 2.0 specification](https://www.jsonrpc.org/specification). Messages are newline-delimited (one JSON object per `\n`).

### Node Object

Nodes are represented throughout the protocol with this shape:

```json
{
  "id": "22222222-2222-2222-2222-222222222222",
  "host": "my-workstation",
  "port": 1234,
  "addresses": ["192.168.1.50"],
  "txt": ["uuid=22222222-2222-2222-2222-222222222222", "lm=1234"],
  "models": ["qwen2.5-7b-instruct"],
  "ip": "192.168.1.50"
}
```

| Field | Type | Description |
|-------|------|-------------|
| `id` | string | Stable per-host UUID from the discovery record (the ID you supply, for a manual node) |
| `host` | string | Hostname, for display — routing never keys on it |
| `port` | int | LM Studio port from the discovery record's `lm` service entry |
| `addresses` | string[] | Addresses to dial. A node fed by the discovery relay always carries exactly one canonical address; several only ever appear on a manual node |
| `txt` | string[] | The discovery record's TXT pairs, carried verbatim |
| `models` | string[] | The node's LM Studio model inventory from the discovery snapshot. Model-bearing inference is eligible only when this list advertises the exact requested model ID. An omitted or empty list excludes the node from that request until inventory updates; it remains available for non-inference routes and model-list aggregation |
| `ip` | string | The single canonical LAN address to dial or display, resolved from the node's `ip=` TXT if present and otherwise the best-scored advertised IPv4. Stamped onto outbound `node/*` notifications so consumers agree with the address the proxy routes to |

---

### Notifications (proxy → client)

Notifications have no `id` field and do not expect a response.

#### `ready`

Sent after startup, before discovery begins, and again after every successful `set-port` rebind — `port` carries the port now bound.

```json
{"jsonrpc":"2.0","method":"ready","params":{"version":"0.1.0","port":1234}}
```

| Param | Type | Description |
|-------|------|-------------|
| `version` | string | Proxy version |
| `port` | int | HTTP listen port |

#### `error`

Sent when a fatal startup condition stops the proxy from serving — currently only a failed bind — immediately before the process exits non-zero.

```json
{"jsonrpc":"2.0","method":"error","params":{"code":"bind-failed","message":"failed to bind port 1234: ...","port":1234}}
```

#### `node/discovered`

A new LM Studio node appeared on the network.

```json
{"jsonrpc":"2.0","method":"node/discovered","params":{"id":"22222222-2222-2222-2222-222222222222","host":"my-workstation","port":1234,"addresses":["192.168.1.50"]}}
```

#### `node/updated`

A previously discovered node changed its host, port, or addresses.

```json
{"jsonrpc":"2.0","method":"node/updated","params":{"id":"22222222-2222-2222-2222-222222222222","host":"my-workstation","port":1234,"addresses":["192.168.1.51"]}}
```

#### `node/removed`

A node is no longer present in the discovery set (it left the relay's `lm` nodes, or a manual node was removed).

```json
{"jsonrpc":"2.0","method":"node/removed","params":{"id":"22222222-2222-2222-2222-222222222222","host":"my-workstation","port":1234,"addresses":["192.168.1.50"]}}
```

#### `node/selection-changed`

The active node selection changed (either explicitly via `node/select` or because the selected node was removed).

```json
{"jsonrpc":"2.0","method":"node/selection-changed","params":{"id":"22222222-2222-2222-2222-222222222222"}}
```

An empty `id` means the proxy has reverted to auto-select mode.

#### `proxy/request-started`

A request has been committed to a target and its response body is about to stream. It pairs by `id` with the matching `proxy/request`, so a consumer can keep an in-flight count per node. Model-list aggregation has no single target, so it reports `"target":"cluster"` with no `node_id`; a request rejected before forwarding was never in flight and gets no started event.

```json
{"jsonrpc":"2.0","method":"proxy/request-started","params":{"id":"17","node_id":"22222222-2222-2222-2222-222222222222","method":"POST","path":"/v1/chat/completions","target":"192.168.1.50:1234"}}
```

#### `proxy/request`

A buffered body rejected before routing emits one `proxy/request` with `target: "rejected"` and `status: 413` (too large) or `400` (incomplete read). No `proxy/request-started` or workload is emitted.

A proxied request finished, or was rejected before forwarding. `duration_ms` covers the whole request; `ttfb_ms` is the time to the upstream's status line and is omitted where no response header arrived (rejection and transport-error paths). `error` carries normalized error text. This is operational metadata only — request and response bodies are never reported.

```json
{"jsonrpc":"2.0","method":"proxy/request","params":{"id":"17","node_id":"22222222-2222-2222-2222-222222222222","method":"POST","path":"/v1/chat/completions","target":"192.168.1.50:1234","status":200,"duration_ms":6120,"ttfb_ms":95}}
```

#### `workload:started` / `workload:completed` / `workload:errored`

One lifecycle transition per forwarded inference request, carrying a single `workloadInfo`. `engine` is always `omlx`; `originatedFrom` is left empty for the broker to stamp, and `scheduledOn` names the node that actually served (re-pointed if failover moved the request). The broker relays these to `nvpair-workload-manager`. The proxy never emits `workload:submitted` — it forwards immediately rather than queueing.

A streaming client may close the connection as soon as it has the engine's terminal marker instead of reading to the end of the response body; the OpenAI SDKs do. The marker is `data: [DONE]` on `/v1/chat/completions` and `/v1/completions`, a `response.completed`, `response.incomplete` or `response.failed` event on `/v1/responses`, and a `message_stop` event on `/v1/messages`. An event-stream marker counts once its event is complete, with the blank line that ends it, which is when a client's parser hands it over. Once the marker has been flushed to the client the request ends in `workload:completed`, exactly as it would for a client that read to the end. It retains any measurement available for the request and records cache affinity on routes that support it. Completion describes delivery, not engine success: a delivered `response.failed` is still a failed inference. A client that leaves before the marker ends in `workload:errored` (`client disconnected before completion`).

```json
{"jsonrpc":"2.0","method":"workload:started","params":{"workloadInfo":{"id":"17","model":"mlx-community/Qwen2.5-Coder-7B-Instruct-4bit","engine":"omlx","runId":"3ce8a1740b62df95","state":"running","originatedFrom":"","scheduledOn":"22222222-2222-2222-2222-222222222222","createdAt":1716998400000,"startedAt":1716998400000,"completedAt":null,"error":null,"requesterId":null}}}
```

The terminal transition also carries the engine's own inference measurement, taken from the `usage` block oMLX reports on its final chunk:

```json
{"jsonrpc":"2.0","method":"workload:completed","params":{"workloadInfo":{"id":"17","model":"mlx-community/Qwen2.5-Coder-7B-Instruct-4bit","engine":"omlx","runId":"3ce8a1740b62df95","state":"completed","originatedFrom":"","scheduledOn":"22222222-2222-2222-2222-222222222222","createdAt":1716998400000,"startedAt":1716998400000,"completedAt":1716998406120,"error":null,"requesterId":null,"prefillTokens":120,"decodeTokens":34,"cachedTokens":90,"prefillMs":1250,"decodeMs":4500,"ttftMs":1300,"totalMs":5900}}}
```

| Field | Meaning | oMLX source |
| --- | --- | --- |
| `prefillTokens` | Prompt tokens processed before the first output token | `usage.prompt_tokens`, or the chunk's `prompt_eval_count` |
| `decodeTokens` | Output tokens generated | `usage.completion_tokens`, or the chunk's `eval_count` |
| `cachedTokens` | Prompt tokens served from the engine's prefix cache | `usage.prompt_tokens_details.cached_tokens` |
| `prefillMs` | Time the engine spent prefilling | `usage.prompt_eval_duration` (seconds, converted to milliseconds) |
| `decodeMs` | Time the engine spent generating | `usage.generation_duration` (seconds, converted to milliseconds) |
| `ttftMs` | Time to first token | `usage.time_to_first_token` (seconds, converted to milliseconds) |
| `totalMs` | Total generation time | `usage.total_time` (seconds, converted to milliseconds) |

Every field is optional and present only when oMLX reported that value — a phase the engine did not measure stays absent rather than becoming a zero. The numbers are the engine's own measurements; the proxy never estimates a phase it cannot observe, and it never substitutes a number of its own for one the engine did not report: `totalMs` is the engine's `usage.total_time` and nothing else, because a proxy-measured wall-clock duration (queueing, transport and client write time included) would not mean the same thing. The measurement is reported whether or not telemetry is enabled, and is absent for a request that was cancelled before the engine finished. `cachedTokens` is the cached subset of the prompt, reported separately: it is not subtracted from `prefillTokens`.

**A reported zero stays a zero.** oMLX reports `cached_tokens: 0` on every request that missed its prefix cache, and that zero reaches the workload event as a measured zero rather than being dropped as if the engine had said nothing. A value the engine did not report at all stays absent. The desktop shows the cached count on the job card, where the engine reported one; the node card shows no cached total, because the broker's node totals carry no counter for the requests that reported a cached count, so a node-level total would read as a measured zero on a node whose engine never measured one.

oMLX emits that streaming `usage` chunk only when the request asks for it, so the proxy asks on the client's behalf: for a streaming request to an inference route whose body is a JSON object and carries no `stream_options` of its own, the forwarded body is a copy with `{"stream_options":{"include_usage":true}}` added. The client's own body is never modified in place, a client-supplied `stream_options` is never overridden, a non-streaming request is forwarded unchanged, and every failover attempt replays the same body.

#### `workload:progress`

A live snapshot of an in-flight request, published while the response is streaming: what PAIR measured of the client's stream, exactly. The proxy counts the content chunks and the response body bytes it received, and times the first response byte. The frame carries **no token count and no rate** of its own — PAIR does not know the engine's token count until the response ends, and a chunk is not a token.

A frame leaves at most once every two seconds per request, so a busy engine cannot flood the stream. Every field but the job id and the engine is optional and omitted when it was not measured, so a measured zero stays distinguishable from an absent measurement.

The frame is a **partial** view: it never enters the workload catalog and never changes a job's state. The broker hands it to `nvpair-workload-manager`, which broadcasts it to the pinned peers; each broker merges it into the live view of its job and pushes the merged view to the clients as `workloads:progress`.

`nodeId` names the node that is **serving** the request — the peer's id for a request this proxy forwarded onward, not this node's.

```json
{"jsonrpc":"2.0","method":"workload:progress","params":{"jobId":"17","engine":"omlx","runId":"a1b2c3","nodeId":"22222222-2222-2222-2222-222222222222","elapsedMs":1840,"chunks":96,"bytes":24576,"ttfbMs":112}}
```

`originatedFrom` is not set by the proxy: the proxy that received the request cannot know it is the origin of a job it forwarded onward. The origin's own broker stamps it, exactly as it stamps `originatedFrom` onto a workload lifecycle event.

`engine` names the engine that serves the job, and `runId` the proxy's per-process run nonce. Both are part of the job's identity: every proxy counts its own requests from 1, so this engine's job "1" and another engine's job "1" on the same node are two different jobs, and a proxy that restarts counts from 1 again. The broker keys a live view by the origin, the engine and the job id.

**The engine's own live numbers ride on the same job id.** oMLX is the only engine that reports live numbers, so the oMLX proxy publishes them as a second, differently shaped frame: it reads the engine's live rows from the engine-manager's `em` surface (`GET /v1/engine-activity`) over loopback, refreshing them every two seconds while it is serving at least one request. The `em` surface is preferred because it answers with PAIR's own type and needs no API key; it is read over loopback, and the path is not served to peers at all, so no peer reads another node's live engine rows; when it cannot be reached, the engine's own admin API is the fallback, and the key it needs never leaves this node. The proxy pairs each row with the job it belongs to through the engine's own request id, and publishes the reading as the frame's `engineProgress` object — `requestId`, `phase` (`waiting`, `prefilling`, `generating`), `generatedTokens`, `tokensPerSecond`, `prefillProgress` and `queuePosition`. Only what the engine reported is carried: a reading it did not report stays absent rather than becoming a zero. The reading is one row of one engine, so a later reading replaces it as a unit rather than merging with it field by field.

The two frames describe the same request from two sides. On a request this proxy serves itself, the frame that leaves carries both sides: the facts PAIR measured of the client's stream and the engine's own reading. The two publishers share the job's one window, so only one of them leaves a frame in it, and the publisher driven by the response's chunks wins nearly every window — a frame that carried only its own half would leave the other half to a publisher that never wins.

A request served for a peer is measured on two nodes: the origin's proxy publishes what PAIR measured of the client's stream, and this node's proxy publishes the engine's reading under the origin's job id. A broker merges those frames field by field, so a field a frame does not carry means "not measured here", never "zero".

#### `node/activity`

Raised while a node's engine is streaming a response back through the proxy: every successful write of upstream body bytes reports the node that produced them. The broker relays it to `nvpair-node-scanner`, which treats it as proof of life and cancels that node's eviction — a node saturated by inference cannot answer a liveness probe, but it is demonstrably alive precisely because it is streaming. Coalesced to one report per node per 2s (`nvpair-shared/nodeactivity`), since a generation writes hundreds of chunks and the scanner treats one report as good for a minute. `msSince` is the age of the observation; the broker adds its own relay delay before passing it on.

Only bytes that came from the upstream count. The proxy's own error bodies travel through the same writer and are never reported, because they say nothing about the node.

```json
{"jsonrpc":"2.0","method":"node/activity","params":{"hostUuid":"22222222-2222-2222-2222-222222222222","msSince":0}}
```

#### `errors:report` / `errors:clear`

Entries for the `nvpair-errors` pipeline, keyed by a stable `id` so a report and its clear cannot drift. A node dropping out of the discovery set raises `omlx-proxy:upstream-unreachable:<nodeId>`; its reappearance clears the same id. `nodeId` and `timestamp` are left unset for the broker to stamp.

```json
{"jsonrpc":"2.0","method":"errors:report","params":{"id":"omlx-proxy:upstream-unreachable:22222222-2222-2222-2222-222222222222","message":"Upstream node \"my-workstation\" is no longer reachable (dropped from discovery)","severity":"warning","action":"none"}}
```

---

### Requests (client → proxy)

`worker/health` (no params) returns `{"ok":true}` for an id-bearing request;
see [Worker control health](#worker-control-health) for its limited meaning.

Requests carry an `id` and receive a response.

#### `nodes/list`

Returns all currently discovered nodes.

**Request:**
```json
{"jsonrpc":"2.0","id":1,"method":"nodes/list"}
```

**Response:**
```json
{"jsonrpc":"2.0","id":1,"result":{"nodes":[{"id":"22222222-2222-2222-2222-222222222222","host":"my-workstation","port":1234,"addresses":["192.168.1.50"]}]}}
```

#### `node/select`

Pin the proxy to route HTTP traffic to a specific node. Pass an empty `id` to return to auto-select.

**Request:**
```json
{"jsonrpc":"2.0","id":2,"method":"node/select","params":{"id":"22222222-2222-2222-2222-222222222222"}}
```

**Response:**
```json
{"jsonrpc":"2.0","id":2,"result":{"id":"22222222-2222-2222-2222-222222222222"}}
```

**Error** (node not found):
```json
{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"node \"xyz\" not found"}}
```

#### `node/selected`

Query the currently selected node.

**Request:**
```json
{"jsonrpc":"2.0","id":3,"method":"node/selected"}
```

**Response:**
```json
{"jsonrpc":"2.0","id":3,"result":{"id":"22222222-2222-2222-2222-222222222222"}}
```

An empty `id` means auto-select is active.

#### `node/set-priority`

Set the **auto-routing priority order** — an ordered list of node IDs, highest
priority first, optionally with each node's pending-work count and GPU pressure
in `ranks`. Delivered by `nvpair-ui-broker` on behalf of `nvpair-job-scheduler`,
which ranks the cluster least-loaded-first by total pending workload across
engines plus smoothed GPU pressure (see
[`nvpair-job-scheduler`](../nvpair-job-scheduler/README.md)). The snapshot is
stored verbatim and applied at request time. A `nodes`-only payload is valid and
supplies zero pending and GPU-pressure baselines.

**Request:**
```json
{"jsonrpc":"2.0","id":8,"method":"node/set-priority","params":{"nodes":["MY-PC","LAB-DESK-B","GPU-RIG"],"ranks":[{"id":"MY-PC","pending":0,"gpuPressure":0,"rank":0},{"id":"LAB-DESK-B","pending":1,"gpuPressure":1,"rank":1},{"id":"GPU-RIG","pending":3,"gpuPressure":3,"rank":2}]}}
```

**Response:**
```json
{"jsonrpc":"2.0","id":8,"result":{"count":3}}
```

| Field | Type | Description |
|-------|------|-------------|
| `count` | int | Number of node IDs stored (the length of the accepted list) |

Semantics:
- **Capability gate.** A model-bearing inference request first intersects the
  discovery snapshot with nodes advertising that exact LM Studio model ID.
  Selection, priority, reservations, and failover operate only on that
  request-local owner set. If it is empty, the proxy returns `502` without
  contacting an engine.
- **Auto ordering.** Within the eligible owner set, the proxy picks the listed
  node carrying the least estimated load —
  `pending + gpuPressure` from the last snapshot plus the proxy's own
  reservations for requests it has already dispatched but whose workload feedback
  has not come back yet — breaking ties by position in `nodes`. It increments the
  chosen node's reservation before forwarding, so a concurrent burst spreads
  instead of repeatedly choosing from the same stale snapshot. That node moves to
  the front of this request's failover list and the rest keeps its order, so a
  transport error or retryable status (the existing failover trigger) steps to
  the next candidate.
- **Snapshot reset.** Each new snapshot replaces the pending and GPU-pressure
  baselines and clears the reservations. GPU pressure is clamped to the
  scheduler's 0–3 range.
- **Eligible manual pin wins unless cooling.** An active `node/select` pin
  takes precedence when it is in the request's owner set and is not behind
  peers in deadline cooldown. An ineligible pin is ignored for that request,
  so automatic reservations still apply among eligible owners. Clearing the pin
  (`node/select` with an empty `id`) activates the most-recently-set list. Setting
  a priority list does **not** emit `node/selection-changed` (the manual selection
  is unchanged).
- **Unknown IDs are ignored.** IDs not currently in discovery are kept in the
  stored list (a node may appear later) but contribute nothing until discovered.
- **Eligible unlisted nodes are a lowest-priority fallback.** An advertised owner
  absent from the list stays routable, but only after every listed owner in
  the same cooldown group — ordered among themselves by the default stable ID sort. This ensures an
  eligible manually-added node the scheduler never saw is never stranded.
- **Empty list reverts to default.** `{"nodes":[]}` clears the scheduler's
  influence and returns the proxy to its default auto ordering (eligible
  discovered nodes by stable ID).

The list persists only in memory for the proxy's lifetime; it is not saved across
restarts. On restart the proxy comes back with an empty list, and the broker
re-pushes the last order once the proxy re-announces `ready`.

#### `set-port`

Broker-owned writes also include a unique `operationId`. The internal request
`internal:cancel-set-port {operationId}` cancels that write and returns null only
after it has finished, including a queued listener-lock wait. Registration happens
on the reader before dispatch; listener work and cancellation joins run off-reader.
A canceled queued write cannot bind or persist a port later. The broker bounds
both the write and cancellation join to five seconds each; an unconfirmed join
quarantines and terminates that worker instead of reusing it. The port-only
request and existing result below remain unchanged.

Change the HTTP listen port at runtime and persist the choice. The proxy
binds the new port first (so a bind failure leaves the current listener
serving), starts serving on it, then closes the old listener — in-flight
connections on the old port drain naturally. The new port is saved to
`omlx-proxy-port.json` and a fresh `ready` notification announces it.

**Request:**
```json
{"jsonrpc":"2.0","id":7,"method":"set-port","params":{"port":1300}}
```

**Response:**
```json
{"jsonrpc":"2.0","id":7,"result":{"version":"0.9.0","port":1300}}
```

**Error** (port in use / out of range):
```json
{"jsonrpc":"2.0","id":7,"error":{"code":-32000,"message":"failed to bind port 1300: ..."}}
```

When supervised by `nvpair-ui-broker`, callers reach this as `omlx-proxy:set-port`,
and the broker first steers the port clear of any running engine's port
(engines take precedence) before handing it down — see the broker README.

#### `node/add-manual`

Add a node manually (for networks where mDNS is blocked). If the node ID already exists as a manual node, it is updated.

**Request:**
```json
{"jsonrpc":"2.0","id":5,"method":"node/add-manual","params":{"id":"remote-server","host":"remote-server","port":1234,"addresses":["10.0.1.50"]}}
```

**Response:**
```json
{"jsonrpc":"2.0","id":5,"result":{"added":true}}
```

The proxy emits a `node/discovered` notification (or `node/updated` if the node was already registered). Manual nodes are a separate overlay that discovery snapshots never touch — they persist until explicitly removed.

#### `node/remove-manual`

Remove a previously added manual node.

**Request:**
```json
{"jsonrpc":"2.0","id":6,"method":"node/remove-manual","params":{"id":"remote-server"}}
```

**Response:**
```json
{"jsonrpc":"2.0","id":6,"result":{"removed":true}}
```

The proxy emits a `node/removed` notification and clears the active selection if it pointed to this node.

#### `proxy/get-activity`

`proxy/get-activity` takes no parameters and returns `{ "busy": true }` while
any interruptible HTTP request is in flight on either the plaintext or cluster
listener. It counts every method except GET, HEAD and OPTIONS, plus requests
of any method with a nonempty `Upgrade` header and the `upgrade` token in
`Connection` (case-insensitive, across all values). Requests count until the
handler returns, including streamed responses, rejected upgrade attempts and,
for successful cluster-ingress upgrades, until the hijacked connection closes.
Ordinary GET, HEAD and OPTIONS requests do not count.

#### `node/set-local-backend`

For `node/set-local-backend`, supply a numeric loopback host, `localhost`, or the empty default. Invalid hosts return `-32602` without changing the last accepted target. Clearing a target still requires a valid host and `healthy: false` or port zero. This restriction does not apply to separately configured **Engine only** addresses.

Tell the proxy which loopback engine this node's own traffic terminates on. The broker sends it once the local oMLX address and health are known. It is the target the cluster mTLS ingress forwards to, and the substitute used when discovery advertises this node's own proxy endpoint as a candidate. A zero `port` or `"healthy":false` effectively clears it, and the ingress then answers `503`.

**Request:**
```json
{"jsonrpc":"2.0","id":9,"method":"node/set-local-backend","params":{"engine":"omlx","host":"127.0.0.1","port":1235,"healthy":true}}
```

**Response:**
```json
{"jsonrpc":"2.0","id":9,"result":{"ok":true}}
```

#### `log/set-level`

Change the active log level at runtime (`debug`, `info`, `warn`, `error`). Accepted as a request or a notification; as a request it responds with the resolved level and rejects an unknown one with `-32602`.

**Request:**
```json
{"jsonrpc":"2.0","id":10,"method":"log/set-level","params":{"level":"debug"}}
```

**Response:**
```json
{"jsonrpc":"2.0","id":10,"result":{"level":"debug"}}
```

#### `shutdown`

Gracefully shuts down the proxy.

**Request:**
```json
{"jsonrpc":"2.0","id":4,"method":"shutdown"}
```

**Response:**
```json
{"jsonrpc":"2.0","id":4,"result":null}
```

---

### Error Codes

Standard JSON-RPC 2.0 error codes apply:

| Code | Meaning |
|------|---------|
| `-32601` | Method not found |
| `-32602` | Invalid params |
| `-32000` | The request was well-formed but could not be carried out — returned by `set-port` when the new port cannot be bound |

---

## Shutdown

The proxy shuts down gracefully on any of:

1. **stdin EOF** — parent closes stdin (stdio mode only)
2. **`shutdown` JSON-RPC request** — programmatic shutdown
3. **SIGINT / SIGTERM** — standard OS signals

## Discovery

The proxy does not browse mDNS. On startup it subscribes to the broker's discovery relay for `lm` (LM Studio) nodes (`discovery:subscribe {services:[lm]}`). Targets then arrive as `discovery:nodes` notifications carrying the relay's full filtered node set, and each snapshot replaces the routing overlay wholesale — a departed node is simply absent from the next one — while the diff against the previous overlay is what produces the `node/discovered`, `node/updated`, and `node/removed` notifications. User-added manual nodes are merged on top. Nodes are keyed by the discovery record's stable per-host UUID, so routing survives a machine being renamed. The single `_nvpair-node` browse that feeds the relay lives in the `nvpair-node-scanner` daemon (see its README) — this proxy is a pure consumer of the resulting routing set.

## Prefix-cache affinity

Model-bearing chat and completion requests use passive, process-local routing
hints. After a successful HTTP 200 body reaches clean EOF and the client remains
connected, the proxy records the served node against a canonical SHA-256 request
digest. The table holds at most 10,000 entries, expires hints after five minutes
without use, and evicts least recently used entries. It retains no prompt or
response text and is never persisted or shared with peers.

Chat lookup tries prior message boundaries from longest to shortest. This lets a
follow-up containing an assistant reply match the previous request without
reading or storing the generated reply. Tools, templates, images, endpoint, and
other prompt-affecting options separate hint identities. Plain completions use
the first 1,024 prompt bytes only for prompts at least that long. Ollama supplied
`context` arrays support repeated-context affinity; advancing response context
is not predicted. Embeddings and unsupported/malformed bodies use normal routing.

An eligible manual pin wins. Otherwise, the hinted node is promoted only when it
is in the current model-owner set, pending work plus optimistic reservations is
at most one, and GPU pressure is below three. Promotion and reservation happen
under one lock. Other candidates retain their failover order. A successful
failover records the node that actually served the request.

Every `proxy/request` completion includes `cache_affinity: boolean`: true when
passive affinity selected the serving node, false for ordinary routing, manual
pins, or failover away from the hinted node. This reports a routing decision,
not confirmed KV-cache availability or an engine cache-hit rate. No engine cache
query API is called; eviction inside the engine may make a hint stale.
