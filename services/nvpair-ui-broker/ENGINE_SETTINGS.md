<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Node-owned engine settings protocol

The broker coordinates validation, private persistence, engine stop/restart,
proxy rebind and service advertisement as one revisioned operation. Desktop
clients relay commands and render reported state; they do not implement this
transaction. The fork retains its four separate proxy workers and each
worker's existing `set-port` RPC and `ready` port notification.

## Client requests

| Method | Request | Result |
| --- | --- | --- |
| `engine:get-settings` | `{nodeId?, engine}` | authoritative `Snapshot` |
| `engine:preview-settings` | `Request` | `Preview`, without saving or runtime mutation |
| `engine:apply-settings` | `Request`, with `requestId` | `{revision, phase}` receipt |

`engine` is `ollama`, `lmstudio`, `omlx` or `llamacpp`. Omitted/local `nodeId` addresses
this device; a remote stable host UUID routes through engine-manager's
verified peer directory and pinned cluster mTLS. Previews and bare manual
engines do not qualify, even if a claimed identity matches a saved pin.

`Request` contains `engine`, optional `nodeId`, `expectedRevision`,
`requestId` (required for apply), and `settings`:

```json
{
  "serverPort": 11435,
  "proxyPort": 11434,
  "launchText": "MY_SETTING=literal --future-option 3"
}
```

`launchText` follows
[`pair-arguments-v1`](../nvpair-engine-manager/LAUNCH_TEXT.md). Bind-address,
port and proxy-wiring assignments are rejected, not reconciled with numeric
fields. Unrelated vendor arguments/environment are opaque for Ollama and LM Studio.
llama.cpp instead uses the pinned, typed inference-only allowlist documented in
[LLAMACPP.md](../nvpair-engine-manager/LLAMACPP.md#launch-allowlist-b12171), with no
user environment assignments. Unlike #48's server launch text, its parser exposes
host execution, agents, tunnels, MCP and downloads: the same closed-policy
reasoning as #49's load options applies. Persisted invalid settings are reported
as invalid, never silently applied or discarded. `resolution` is
accepted as an optional upstream request field but cannot authorize managed
launch controls; `conflict` remains absent because those controls are rejected.

`Preview` contains normalized `settings`, `revision`, field-keyed string
`errors`, `restart`, `rebind`, and literal `launch_args`/`launch_env` arrays.
`restart` is true only when a running engine needs a different launch or server
port. Proxy-only changes do not restart the engine. Clients ask for confirmation
only when `restart` is true. Invalid applies return a single JSON-RPC error
(`-32000`) containing a validation message without submitted values. Malformed
requests/port-only requests can return `-32602`.

For oMLX, `serverPort` is read-only and `launchText` must be empty. Only the
PAIR-owned proxy port can change. Go rejects server-port, argument and
environment edits with a message directing the user to the oMLX app. A proxy
rebind never stops or restarts that app, including adopted running instances.

For llama.cpp, the same revision/recovery protocol manages server port, proxy
port and allowlisted launch text. The default server/proxy ports are 8082/1237;
the dedicated `llamacpp-proxy` uses service `lc` and the same convergence and
bounded port-write rules as the other proxies. The settings panel edits both
ports. `--model`/`-m` selects a contained regular cached GGUF, validated in Go;
readiness uses `/props` router identity without a model, or the exact canonical
`model_path` with one. Load profiles remain LM Studio-only. See the
[b12171 launch audit and installation limits](../nvpair-engine-manager/LLAMACPP.md).

## Per-model LM Studio load options

The same node-owned settings surface layers model load profiles over the engine
launch configuration. `engine:get-load-profile`, `engine:preview-load-profile`
and `engine:apply-load-profile` take `{nodeId?, engine:"lmstudio", model}`;
preview/apply additionally take `loadText`, `expectedRevision`, optional `format`
(`pair-arguments-v1`), and apply requires `requestId`. Get/apply return
`{nodeId,engine,model,revision,loadText,format,editable,reason?,loadState?}`.
`loadState` is advisory: `unloaded`, `loaded` (last submitted tuning matches),
`reload-required` (different or unverified tuning), or `unknown` (listing failed
or lifecycle observation superseded). `reason` supplies a value-free row message.
It never establishes instance ownership or permits automatic unload. Preview returns
`{revision,loadText,format,load_args,errors}`. A stale revision or a reused request
ID with different input is refused. Apply persists options for the next load;
it does not interrupt a running model. Clear the text to use vendor defaults.
The desktop previews before Apply; validation and persistence remain in Go.

Load profiles use a short **allowlist**, derived from `lms load --help` in
LM Studio CLI **0.4.1 (43d4b26)**, bundled with **llmster 0.0.27-1** from the
manifest's rolling installer (not a pinned vendor version):

| Option | Accepted value |
| --- | --- |
| `--gpu` | `off`, `max`, or a decimal ratio from 0 through 1 |
| `--context-length`, `--parallel`, `--ttl` | decimal integer 1–2147483647 (TTL in seconds) |
| `--auto`, `--speculative-draft-mtp` | explicit `true` or `false` |
| `--speculative-draft-max-tokens` | decimal integer 1–2147483647 |
| `--speculative-draft-min-tokens` | decimal integer 0–2147483647, no greater than an explicit maximum |
| `--speculative-draft-min-continue-probability` | decimal ratio from 0 through 1 |

Both `--flag value` and `--flag=value` are accepted. Booleans require values
in PAIR text; the CLI adapter emits `--auto` only for true and maps false MTP
to `--no-speculative-draft-mtp`. Auto=true conflicts with explicit GPU/context
options. Speculative token/probability settings require MTP=true. Draft-model
selection is not allowed. The CLI still checks model/runtime support at load time.

Unlike opaque engine launch arguments, load options are per-model and run on
every load: this narrower surface makes a short allowlist practical, and a leaked
control would be repeated on every load. Unknown options (including
`--engine-cwd` and `--no-engine-cwd`), abbreviations, short flags, repeated
options, a bare `--`, positional arguments, non-ASCII text, and invalid typed
values are rejected. One error identifies the offending option, never its value.
PAIR owns model identity; server, resource/file/directory and execution controls
are unavailable. Previously saved options that no longer validate are reported
as invalid, never silently applied, discarded or replaced with defaults.
Neither submitted text, argv, nor CLI output is copied into standard logs.

The engine manager atomically saves private `lmstudio-load-profiles.json` beside
`engine-state.json` (file `0600`, newly created parent `0700`). Corrupt or unreadable
profiles refuse the load rather than trying defaults. A failed profiled CLI load
returns one value-free error and never falls back. All local and authenticated
remote model loads share this path. Before every load or restart restoration,
PAIR queries `lms ps --json` with a ten-second deadline and a 1 MiB output limit.
Failed, oversized or malformed listings report a value-free error and prevent
blind loading. Linked-device entries are not local resident instances.

LM Studio's HTTP server stop leaves models in memory. PAIR pins the model key as
its CLI identifier, reuses an already resident matching identifier, and **never
unloads a model automatically**, even after a profile change. Identifiers are
reusable: a TTL expiry or external unload followed by a user load can replace
PAIR's instance between polls. No remembered identifier proves ownership.

Read-only evidence for the targeted CLI **0.4.1 (43d4b26)**:
- [`src/subcommands/list.ts`, JSON branch of `ps`](https://github.com/lmstudio-ai/lms/blob/43d4b26/src/subcommands/list.ts#L473-L520)
  explicitly destructures away `instanceReference` for every model type. The
  bundled llmster 0.0.27-1 executable has the same code.
- [`src/subcommands/load.ts`, `loadModel`](https://github.com/lmstudio-ai/lms/blob/43d4b26/src/subcommands/load.ts#L724-L761)
  prints only the user-selectable identifier, not the immutable reference.
- The [REST models list](https://lmstudio.ai/docs/developer/rest/list) exposes
  `loaded_instances[].id`; its example is the model identifier, not an immutable
  generation token. The [REST load response](https://lmstudio.ai/docs/developer/rest/load)
  similarly calls that reusable model identifier `instance_id`.
The SDK internally has an immutable `instanceReference`, but these CLI/REST
surfaces do not expose it. PAIR does not infer one from an identifier, TTL, config
or timestamps, and does not add a private SDK protocol dependency.

After a PAIR-managed engine restart (also after deleting a different model),
resident instances are kept without duplicate loads; missing models in the
session-local restoration set load using current profiles. That set is intent,
not ownership. Explicit unload/delete removes that intent. Successful loads
record submitted tuning only for advisory comparison, cleared when an
authoritative residency query sees disappearance, on explicit unload/delete,
or engine stop/exit. Passive observations are lifecycle-revision fenced.
Unobserved replacement cannot grant unload permission because no automatic
unload path exists. Profiles persist across PAIR/machine restarts; a fresh
manager session still does not automatically load models.

Desktop displays **Loaded with different options — reload to apply** next to the
model after a differing save; unverified residency says **Loaded options are
unverified — reload to apply**. Failed listing is reported as `unknown`, not as
unloaded. Use existing **Eject**, then **Load**, to apply saved options explicitly.
The collapsed row reads advisory state when loaded, after lifecycle activity,
and after editor reads/saves; it does not introduce another polling loop.

Successful deletion removes its profile before restarting. Orphan policy: prune
profiles only after a successful authoritative LM Studio model-list query, never
when the engine is stopped, unavailable or returns malformed inventory. Edits
newer than an in-flight inventory's captured generation are retained until the
next successful inventory, fencing stale pruning. Profile reads/writes release
the store mutex before worker I/O, engine calls or notifications.

The authenticated channel serves POST `/v1/engine-settings/{get,preview,apply}-load-profile`.
Only currently verified peers may edit; manual/unverified devices are refused,
and the target never forwards another hop. Persistence calls have a **5-second**
manager budget, inside the **10-second** peer request, **15-second** broker relay,
and **20-second** desktop envelope. Canceled lock waits and expired writes are
fenced before execution/atomic rename; late responses cannot update a replacement
worker or a newer editor request. Captured-worker identity is checked again
before returning a profile response. CLI output goes directly to the null device,
so a descendant retaining an output descriptor cannot prolong the CLI wait.
Model mutation shares a six-minute manager
budget (including a bounded lifecycle-lock wait), inside seven-minute remote and
eight-minute broker budgets. Desktop's awaited LM Studio deletion has nine minutes;
other engines' loading and timeouts are unchanged. Each CLI load has at most four
minutes (including its ten-second listing); a restart's restoration batch shares
five minutes, within its caller's
remaining budget. Each CLI wait has a one-second descendant-pipe cleanup cap,
strictly within the next outer budget. Cancellation is checked after listing,
before commands, and before recording submitted tuning, fencing late completions.
Profile get/apply residency reads share the five-second profile budget, release
the store mutex before listing, and report `unknown` without undoing a saved edit.
These budgets assume functioning local storage.

## Apply deadline

`services/shared/enginesettings/timeouts.go` defines the broker `ApplyBudget`:
**12 minutes (720 seconds)** starting before admission, not after validation.
Admission/validation have at most **40 seconds**, leaving the existing **11-minute**
execution allowance (including worker rollback) and **20 seconds** for the callback
join (at most 10 seconds) and final fenced convergence (at most 5 seconds for the
write plus 5 seconds for its cancellation join). All stages use the original
absolute deadline; acceptance detaches caller cancellation, not the deadline.
Concurrent journal reads/preview worker calls inherit the active Apply's work
deadline so they cannot hold the journal lock into its reserved cleanup time.
The cross-engine Apply mutex remains owned through final convergence.
Busy admission expires without accepting a change. Unconfirmed callback joins or
convergence fail closed rather than advertising an unverified listener.
`RelayBudget = ApplyBudget + 1 minute` is **13 minutes (780 seconds)**.
For a paired device, the requesting engine manager waits up to `RelayBudget` for
the peer's settings response headers, and bounds the whole call by it. The peer's
broker answers within `ApplyBudget`, so the requester gets a definite result rather
than a timeout while the accepted change continues.
Desktop `MODULAR_ENGINE_SETTINGS_APPLY_TIMEOUT_MS` adds another minute:
**14 minutes (840 seconds)**, strictly outside relay and broker deadlines.
These operation budgets assume schedulable processes and functioning local storage;
transport-wide stdout backpressure remains a separate concern.

## State, progress and recovery

`Snapshot` contains node/engine identity, `revision`, `appliedRevision`,
`epoch`, `sequence`, desired `settings`, `effectiveServerPort`,
`effectiveProxyPort`, `running`, `adopted`, `editable`, `reason`, `format`,
`phase`, `error` and `requestId`. Phase is `idle`, `applying`, `succeeded` or
`failed`. Notifications `engine:settings-changed` carry snapshots; remote
stream loss emits `engine:settings-disconnected` with `{nodeId}`. Sequence and
epoch here belong to the settings domain, independently of relay envelopes.

Saved `settings.proxyPort` is desired configuration, not the proxy's observed
listener. Refreshes retain it even for records the user has never edited; a
temporary startup fallback appears only in `effectiveProxyPort` and does not
advance the configuration revision. First-time records use the proxy component's
saved port or the broker's default, never an observed fallback. The existing
startup port selection retries the saved component choice when it becomes free.
Configured server ports and launch text still reconcile from the engine manager's
component configuration; `effectiveServerPort` remains observation-only.

Show Apply progress from `applying`; use the snapshot's single failure message
instead of opening a duplicate global lifecycle failure dialog. A failed apply
restores the previous persisted configuration, proxy port and running state under
the engine operation lock. Its receipt stays `failed`; snapshot `settings` returns
to the previous configuration and the existing `error` field says that previous
settings were restored. `revision` remains the failed attempt's revision and
`appliedRevision` remains the last successful revision. No wire fields are added.

If compensation fails, the snapshot error explicitly reports restoration failure
and the engine is not restarted. Observed ports/running state remain authoritative;
shutdown that cannot be confirmed is reported rather than claimed successful.
oMLX's app is never stopped or restarted by proxy recovery. Recovery uses a
separate bounded 20-second context and cannot be canceled by the failed apply.
Restarts retain the previous effective bind address (unknown adopted binds narrow
to loopback); proxy rebinds change only the port, not their listening address.
The journal retains previous choices after failure so startup never replays the
failed candidate. Startup reconciles failed component stores to those previous
choices before automatic engine restoration, without changing the failed receipt;
if reconciliation fails, that engine is excluded from automatic restoration and
its discovery advertisement and healthy proxy destination are withdrawn. Other
engines whose reconciliation succeeded still restore normally. Both interrupted
`applying` operations and failed compensation must reconcile successfully,
including saving the result, before restoration is allowed. A stopped engine is
not resumed during reconciliation; saved ON/OFF intent remains authoritative.
A value-free error is reported through the existing `errors:update` channel.
The next broker startup or engine-manager worker restart retries reconciliation.
Every engine launch or adoption passes engine-manager's `Executor.doStart`
authorization gate. Ordinary lifecycle operations retry broker-owned recovery
before taking the engine operation lock (including rereading a repaired unreadable
journal); failed recovery refuses both local and paired-device remote starts with
the same value-free error. Successful recovery issues an engine-scoped generation
grant, clears the recovery error and allows normal advertisement again. Accepting a
configure operation or failing recovery revokes ordinary grants, so a start queued
behind an apply cannot use stale reconciliation. No broker journal or proxy
reconciliation logic is duplicated in engine-manager.

The gate covers local start/restart, saved-ON startup restoration, remote start,
install autostart (including remote install), action-triggered restart, server-port
restart and persistence-failure compensation, and Apply's candidate and rollback
restart. Apply and rollback use the broker's active operation ID rather than
recursively retrying recovery while holding the engine lock. Both are authorized
at the same `doStart` chokepoint, even though the journal is still `applying`.
Missing broker authority or a missing, revoked or wrong-engine grant fails closed;
adding a direct `doStart` caller cannot bypass reconciliation.
An unreadable journal blocks all four settings-managed engines, since none of
their accepted settings can be established safely; it does not change saved intent.
Reusing a request ID with identical input returns its receipt without another
restart; reusing it for different input or applying a stale revision is refused.

The broker atomically records accepted intent in private
`engine-settings-operations.json` (mode `0600`) before runtime mutation, then
records its outcome. Interrupted accepted operations are replayed before enabled
engine restoration. Saved explicit choices suppress automatic facade moves.
Engine overrides and the four existing proxy port stores remain the runtime
component stores. Port validation reserves PAIR services, the inherited Ollama
proxy alias, every configured engine, and the other three proxies' configured
and live ports.
When a running engine's effective listening port differs from its configured
server port, moving the proxy onto that effective listener is rejected unless
the preview guarantees the engine restarts away from it. Unchanged server
ports stay valid. A valid proxy-only move does not restart the engine, so the
proxy keeps routing to the engine's observed listener, even when that differs
from the configured server port. If the proxy refuses the new port at
`set-port`, the apply fails, the proxy keeps its previous listener, the receipt
stays `failed` and the next startup reconciles only the previous settings.
A busy requested port fails; it is not silently replaced by a different choice.

Port-only `engine:set-port`, `proxy:set-port`, `lmstudio-proxy:set-port`,
`omlx-proxy:set-port` and `llamacpp-proxy:set-port` preserve their narrow request/result shapes while using
the same coordinator. Direct client `engine:configure-launch` is refused.

## Internal worker and authenticated peer surfaces

The broker-only `engine:restore-enabled` notification carries
`{excludedEngines?: string[]}`. Engine-manager skips these engines for this startup
attempt without changing persisted ON/OFF choices. The broker computes the list
from recovery results on initial startup and every manager respawn; desktop does
not send or interpret this internal notification.

Engine-manager exposes `engine:get-launch`, `engine:preview-launch`,
`engine:configured-ports`, `engine:configure-launch` and
`engine:remote-{get,preview,apply}-settings`. A configure callback requests the
selected proxy rebind using an operation ID recorded by the broker. The additive
internal `rollback` relay method restores only the broker-captured previous proxy
port, never a port nominated by the worker. Both callbacks require the same active
operation ID, engine and candidate port; an unknown operation cannot rebind a proxy.

One `engine:settings-request` / `engine:settings-reply` correlation path serves
both the live `settings/get-engine-allow-lan-bind` read and settings
`get`, `preview`, `apply`, `rebind`, `rollback`, `prepare-start`, `authorize-start`
requests. `prepare-start` takes `{engine, requestId?}` and returns an opaque
reconciliation generation string. The optional request ID identifies a pending
managed port move and must still match the broker's captured configuration and
worker generation; ordinary lifecycle preparation omits it.
`authorize-start` takes `{engine, requestId}` and returns null
only for the current generation or that engine's active configure operation ID.
These use the existing `Request` envelope; no client request or result changes.
Authorization takes only the relay-state mutex, never the journal/apply locks,
and does no worker I/O. Preparation uses short journal critical sections and never
acquires the port-operation serialiser. If recovery is needed, it submits a
separate recovery operation before the worker takes its engine lock. That executor
uses nonblocking admission: a busy port operation rejects preparation immediately
instead of waiting for its own callback. Failed/applying settings remain
fail-closed until recovery succeeds; retrying start can retry recovery. Legacy
broker lifecycle relays hold neither journal nor apply lock across worker calls;
port assignments retain port-operation ownership through their post-call refresh. Replies stay with the captured
worker, never a replacement process. `engine:settings-cancel` cancels pending
requests. `engine:settings-projection` supplies full snapshots to the worker.
The broker captures immutable full projections under the journal lock and a single
ordered sender publishes them with neither settings mutex held by the sender.
A blocked sink cannot retain `settingsApplyMu` or `engineConfigMu`. At most one
pending full projection is retained; slow sinks may coalesce intermediate states,
but delivered sequences remain increasing per engine for desktop and worker.

Managed Ollama moves and their rollback, and the LM Studio startup move, use broker-only
`internal:set-port {engine, port, operationId}`, returning the existing
`EngineStatus`. The worker registers each unique operation ID on its reader
before dispatching the move. On an RPC timeout the broker sends
`internal:cancel-set-port {operationId}` to that same worker; its null response
joins the canceled operation, including a queued engine-lock wait. The move
and its cancellation acknowledgement each have a five-second deadline; cancellation
uses a separate context so an expired caller cannot skip the join. Fallback and
rollback cannot proceed without that acknowledgement. An unconfirmed cancellation
quarantines and terminates the captured manager and leaves ownership gated. The worker rechecks
cancellation and its reconciliation grant after acquiring the engine lock and
before persistence, even for a stopped engine. Public `engine:set-port` is unchanged.
The broker holds no journal/apply lock during managed Ollama calls, including
rollback, proxy rebinds and conflict lookups. It snapshots state under the journal
lock, then revalidates after each call. Timed-out engine moves still require their
cancellation join before fallback or rollback.

### Port-operation ownership and lock order

`portoperation.go` defines **one per-engine port-operation serialiser**, stored in
`Broker.portOperations`. Apply (including compensation), port-only UI/TUI requests,
managed ready reconciliation, conflict recovery, startup planning, proxy spawning,
and settings restoration all retain it for the whole operation and worker I/O.
The lock order is **port-op → settingsApplyMu (when needed) → engineConfigMu**.
Never acquire port-op while holding `engineConfigMu` or `settingsApplyMu`.

Reverse worker callbacks (`prepare-start`, `authorize-start`, `rebind`, `rollback`)
never acquire port-op. Rebind and rollback are delegated writes under the active
parent Apply/restoration operation, validated against its operation ID. The parent
seals callback admission, cancels in-flight callbacks and joins them for at most
ten seconds before releasing ownership. Callbacks retain the captured proxy and
cannot publish startup intent after admission is sealed. The join excludes reply
notification delivery; that delivery owns no port-operation writes.
Ready/error notification readers only dispatch operations off the reader goroutine;
they never wait on port-op and can continue delivering worker replies.

The final step of every port operation compares the proxy's actual port with the
current accepted journal port (or the managed startup choice before explicit
settings exist) and corrects any mismatch, even on early/stale-result exits.
Ready observations never replace an explicit accepted proxy port in the journal.
Every proxy write carries a unique `operationId` on `set-port` and uses the
caller's context capped at five seconds. A timeout or cancellation sends
`internal:cancel-set-port {operationId}` to the same proxy, with a separate
five-second cancellation-join deadline. Each proxy registers writes on its reader
before dispatch, checks cancellation after listener-lock admission and before
binding, and acknowledges cancellation only after that operation has finished.
A late reply cannot update the broker's port. A proxy that cannot acknowledge is
quarantined and terminated; late ready notifications cannot revive it and settings
recovery stays blocked until a replacement is available. The parent callback join
has a ten-second cap (one write plus one cancellation join); an unjoined callback
also quarantines its captured proxy. Final convergence retains the same bounded,
fenced write path. Failed convergence withdraws availability rather than advertising
an unverified port. No client request or result shape changes.

The existing authenticated control channel serves POST
`/v1/engine-settings/{get,preview,apply}` and GET
`/v1/engine-settings/events` (full NDJSON snapshots). The target derives caller
identity from pinned client mTLS, forbids forwarding another hop, rechecks pins
while requests/streams are live, and gates every broker operation on current
trust. Losing the requesting UI or peer after acceptance cannot abandon the
node-owned transaction midway through a port swap.

Launch values are private configuration, not log data. Never mirror raw
settings frames into a log sink.
