<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# nvpair-cluster-manager

> This README is the **integrator's guide**: how a parent process drives
> cluster membership and node pairing over this component's JSON-RPC
> protocol. The binary is built by `build.sh` / `build.bat` alongside the
> other twelve components and is spawned by `nvpair-ui-broker` at startup,
> as an optional worker — a missing binary leaves the broker running without
> cluster pairing.

## Worker control health

An id-bearing `worker/health` request (no params) returns `{"ok":true}` with
that same id, inline on the stdin dispatch loop. Notifications receive no
response. This checks control-loop responsiveness, not engine, HTTP listener,
or domain readiness; it does not wait for engine operations.

## Purpose

`nvpair-cluster-manager` owns, for one node: its **cluster membership** (who
its peers are), its **cryptographic identity** (a stable UUID + keypair +
self-signed cert), and the **trusted-node store** (the pinned peer certs
that back mTLS on every inter-node interface). You drive it to *found* a
cluster, *invite* other nodes, *respond* to invites, and *remove* nodes.
Trust between nodes is bootstrapped by an **EAP-NOOB pairing authenticated
by a six-digit PIN** the user carries out of band.

You talk to it over **local JSON-RPC** (this README). It talks to other
nodes' cluster managers over **HTTP/mTLS** on TCP `14321` — that part is
internal; you only need to make sure the port is reachable (see
[Networking](#inter-node-networking)).

## Communication

Newline-delimited **JSON-RPC 2.0**, one object per `\n`. Stdio by default
(`stdin` = requests in, `stdout` = results + notifications out); `--ipc
<path>` switches to a Unix domain socket or Windows named pipe. The local
interface is **request/response** plus a few manager → caller
notifications. The manager never sends you a *request*, so you do not need
an inbound-request handler — only a notification handler.

## CLI Flags

| Flag | Default | Description |
|---|---|---|
| `--ipc <path>` | _(stdio)_ | IPC endpoint: Unix socket or Windows named pipe instead of stdio |
| `--config-dir <path>` | shared per-user config dir | Where the `cluster/` identity + trusted-store subtree lives (§7.4) |
| `--port <n>` | `14321` | Inter-node HTTP listener port |
| `--log-level <level>` | `info` | One of `error`/`warn`/`info`/`debug`; mutable at runtime via `log/set-level` |
| `--version` | | Print version and exit |

No flag carries the node identity (self-generated) or the cluster identity
(supplied via `cluster:set-identity`) — the binary is self-bootstrapping
under any supervisor.

## Lifecycle

1. **Spawn** the binary as a child, wired to its stdio (or `--ipc`). On
   Windows, hide the console window the same way the other subprocesses are
   spawned (`syscall.SysProcAttr{HideWindow: true, CreationFlags:
   0x08000000}`).
2. **Readiness:** there is no `ready` banner. The node identity is minted
   at startup, so a first successful `cluster:get-node-id` is the natural
   readiness probe.
3. **Hand it the cluster identity:** right after spawn, call
   `cluster:set-identity` with the `cluster_id` / `cluster_friendly_name`
   you hold in `nvpair-node-settings` (empty strings if none). Call it again
   whenever node-settings reports a change.
4. **Shutdown:** the manager exits cleanly on `stdin` EOF (close its pipe)
   or `SIGINT`/`SIGTERM`. There is no reconnect or buffering — a fresh
   manager is a fresh spawn.

## Your responsibilities (the integration contract)

The manager owns membership and trust; **you own the human and the
settings store**. Concretely, the parent must:

- **Persist cluster identity.** When you receive `cluster:identity-changed`
  (after a `cluster:create` or a successful join), write the new
  `cluster_id` / `cluster_friendly_name` to `nvpair-node-settings`. On the
  next startup, feed it back via `cluster:set-identity`. The manager
  *reports* the value; it never writes node-settings itself.
- **Display and collect the PIN.** On `cluster:invite-node` you get back a
  six-digit `pin` — show it to the inviting user. On the joining node you
  get `cluster:invite-received` (no PIN) — prompt that user to type the PIN
  shown on the inviting node, then send `cluster:respond-to-invite`. The
  PIN never crosses the network; the human carries it. If the same node
  sends a newer invite before the first is answered, the manager emits
  `cluster:invite-canceled` for the old ID before `cluster:invite-received`
  for the replacement; dismiss the old prompt and keep the newest one.
  Newer means set up later on this node, not delivered later: a setup that
  began earlier and whose messages arrive late, after a newer invitation
  from the same node is shown, is refused and replaces nothing.
- **Resolve invite targets to an address.** `cluster:invite-node` takes a
  reachable `address` (and optional `port`/`nodeId`). You pick the target
  (from `nvpair-node-scanner`, manual nodes, etc.) and pass a resolved
  address; the manager does not do UUID→address resolution for you.
- **Don't re-invite an already-clustered node.** If the target is already
  in a cluster it **rejects** the pairing: `cluster:invite-node` returns
  `state:"rejected"` (`reason:"already-clustered"`) with no PIN. Skip the
  invite up front when discovery already shows the target as clustered
  (its `cluster-uuid=`/`trusted`) — surface it as "Connected" / "Already
  paired" — and only allow a re-pair after the existing relationship is
  removed (`nodes:remove` / `cluster:leave`).
- **Drive the join/leave UI** off `nodes:get-initial` (seed) plus
  `nodes:changed` (live updates, if enabled) — see the [flows](#typical-flows).

## Methods (caller → manager)

`worker/health` (no params) returns `{"ok":true}` for an id-bearing request;
see [Worker control health](#worker-control-health) for its limited meaning.

All requests carry a JSON-RPC `id` and get exactly one `result` or `error`
back. Negative *outcomes* (failed pairing, wrong PIN, non-member removal)
come back as a **successful `result`** with a `state`/flag — not
as a JSON-RPC `error`. See [Errors](#errors).

```jsonc
// --- identity ---
{"jsonrpc":"2.0","id":1,"method":"cluster:get-node-id"}
//   -> {"nodeUuid":"b3d4...","nodeId":"NODE-A","name":"Lab desk A","certFingerprint":"sha256:...","clusterId":""}

{"jsonrpc":"2.0","id":2,"method":"cluster:set-identity","params":{"clusterId":"cluster-xyz","clusterFriendlyName":"Lab 3 desks"}}
//   -> {"clusterId":"cluster-xyz","clusterFriendlyName":"Lab 3 desks"}   (reflects node-settings; no identity-changed push)

// --- found a cluster (only when clusterId == "") ---
{"jsonrpc":"2.0","id":3,"method":"cluster:create","params":{"clusterFriendlyName":"Lab 3 desks"}}
//   -> {"clusterId":"<new-uuid-v4>","clusterFriendlyName":"Lab 3 desks"}  (also emits cluster:identity-changed)
//   The manager ALWAYS mints a fresh, globally-unique clusterId (UUID v4) — you only pass a friendly name.
//   An explicit create is intentional and is never auto-dissolved by a declined invite.
//   To replay a previously-known id (restore/startup) use cluster:set-identity instead, not create.
//   Called while already clustered -> error -32004 {reason:"already-clustered"}.
//   OPTIONAL: you only need create to name the cluster up front. Inviting while
//   unclustered auto-founds a cluster of one for you (see cluster:invite-node).

// --- membership ---
{"jsonrpc":"2.0","id":4,"method":"nodes:get-initial"}
//   -> {"nodes":[ <ClusterNode>, ... ]}   (members + pending invites; empty list is normal)

{"jsonrpc":"2.0","id":5,"method":"nodes:remove","params":{"nodeId":"NODE-B"}}   // nodeUuid also accepted
//   -> {"nodeId":"NODE-B","removed":true}   (removed:false if it wasn't a member)
//   removing self -> error -32602 {field:"nodeUuid"} — use cluster:leave instead.

{"jsonrpc":"2.0","id":10,"method":"cluster:leave"}   // this node unjoins its own cluster
//   -> {"left":true}   (left:false if already unclustered)
//   announces departure to all members, drops every pin/member, resets to unclustered
//   (emits cluster:identity-changed with clusterId:"" and an empty nodes:changed).

// --- pairing (inviter side) ---
{"jsonrpc":"2.0","id":6,"method":"cluster:invite-node","params":{"address":"192.168.1.22","port":14321,"nodeId":"NODE-B"}}
//   -> {"inviteId":"inv-9f3a1c","state":"pending","pin":"402199"}   (show the PIN; "failed" + no pin if unreachable)
//   -> {"inviteId":"inv-9f3a1c","state":"rejected","reason":"already-clustered"}   (no pin; target is already in a cluster - remove/leave first)
//   if this node is unclustered, it auto-founds a cluster of one first (same as
//   cluster:create, emitting cluster:identity-changed) — no separate create needed.

{"jsonrpc":"2.0","id":7,"method":"cluster:invite-status","params":{"inviteId":"inv-9f3a1c"}}
//   -> <Invite>   (poll the inviter's invite until state flips to "paired"/"failed"/"expired")

// --- pairing (joiner side) ---
{"jsonrpc":"2.0","id":8,"method":"cluster:respond-to-invite","params":{"inviteId":"inv-9f3a1c","accept":true,"pin":"402199"}}
//   -> <Invite with state:"paired">   (state:"declined" if accept:false)
//   -> <Invite with state:"pending", attemptsRemaining:2 or 1> on a retryable mistake
//   On decline the joiner also best-effort notifies the inviter (pairing phase "decline"),
//   so the inviter's invite-status flips to "declined" and it pushes cluster:invite-declined.
//   On exhaustion the inviter records state:"failed", reason:"pin-attempts-exhausted"
//   locally and pushes cluster:invite-failed once. Without retry confirmation,
//   the first wrong PIN closes the invitation with reason:"incorrect-pin".
//   If the user never responds, the invite times out on both sides after the invite TTL
//   (default 5m): the receiver expires it, clears the PIN prompt, and notifies the inviter
//   (pairing phase "expire"); both push cluster:invite-expired (see below).

// --- logging ---
{"jsonrpc":"2.0","id":9,"method":"log/set-level","params":{"level":"debug"}}
```

`cluster:invite-node` and `cluster:respond-to-invite` block on multi-round
network I/O for up to the pairing timeout. The manager handles local
requests one at a time, in arrival order: while one of these two runs, every
later request, including `cluster:cancel-invite`, `cluster:leave` and
`worker/health`, waits behind it. Match responses by `id`, and set your
per-request timeout above the pairing timeout for these two and for requests
you send while one of them runs.

## Notifications (manager → caller)

No `id`; never carry an error; handle them off your read loop.

`cluster:pairing-completed` is broker-internal: after the inviter commits the
authenticated peer pin/member, and before publishing paired invite state, it
emits `{ address, peerUuid, clusterId, admissionEpoch }` inside the same
`rosterMu` transaction as the pin/member commit, ordering it before removal. This
is a fire-and-forget notification: it never waits for a broker reply. The broker's
independent read pump consumes it without a worker round trip or mutation-lock
wait, even while the request caller awaits removal. `address` is the original
dial name, not the
observed numeric source recorded in the roster. The broker persists its manual
PAIR aliases' cleanup-only association, allowing unpair to forget hostname
entries before any node-info inventory proof. Desktop and TUI never receive this
event; it grants no identity verification, inventory, telemetry or routing
authority. Failed/abandoned pairings emit no completion association.

```jsonc
// A pairing arrived and this node was invited. Prompt the user for the PIN, then respond-to-invite.
{"jsonrpc":"2.0","method":"cluster:invite-received","params": <Invite with state:"pending", pin:null> }

// Inviter-side: the joiner declined. Clear the PIN prompt. If this cluster was
// auto-created by invite-node and no sibling
// pending outbound invite remains, the manager also leaves (cluster:identity-changed
// with empty id) so both sides end standalone. An intentional solo cluster is kept.
{"jsonrpc":"2.0","method":"cluster:invite-declined","params": <Invite with state:"declined", pin:null> }

// Inviter-side: the Completion Exchange failed. Distinguish exhausted attempts
// from a single incorrect PIN without retries and other failures. A terminal
// failure closes this invitation and its session; a late duplicate has no effect.
// Same cleanup as decline: preserve intentional clusters, admitted peers, and
// sibling pending invitations.
{"jsonrpc":"2.0","method":"cluster:invite-failed","params": <Invite with state:"failed", reason:"incorrect-pin", pin:null> }

// A pending invite hit its TTL without accept/decline. Emitted on the INVITER
// (outbound: lost decline / abandoned PIN / offline joiner; same provenance-safe
// cleanup as decline; a purely local fallback that does not signal the joiner)
// and on the RECEIVER (inbound: the local user never entered the PIN — clears the
// PIN prompt and drops the tentative pending-inbound member). The receiver
// signals the inviter (pairing phase "expire") for immediate teardown; each
// side's own TTL is the fallback if the signal is lost.
{"jsonrpc":"2.0","method":"cluster:invite-expired","params": <Invite with state:"expired", pin:null> }

// Joiner-side: the inviter canceled this invite, its TTL expired, or a newer
// invite from the same sender superseded it. Dismiss this invite's PIN prompt.
{"jsonrpc":"2.0","method":"cluster:invite-canceled","params": <Invite with state:"canceled", pin:null> }

// The local clusterId originated here — i.e. after cluster:create, or after this node joined on accept.
// Persist {clusterId, clusterFriendlyName} to nvpair-node-settings. NOT emitted for changes you drove via set-identity.
{"jsonrpc":"2.0","method":"cluster:identity-changed","params":{"clusterId":"...","clusterFriendlyName":"..."}}

// (PROPOSED, spec §4) Full membership snapshot on every change, so you can avoid polling nodes:get-initial.
{"jsonrpc":"2.0","method":"nodes:changed","params":{"nodes":[ <ClusterNode>, ... ]}}
```

## Data shapes

`ClusterNode` (a member or pending invitee, from `nodes:get-initial` /
`nodes:changed`):

```jsonc
{
  "id":        "NODE-B",            // logical id (hostname); the membership key, display only
  "nodeUuid":  "7a1c...",           // stable cryptographic id; the trust principal
  "name":      "Lab desk B",        // display name
  "ipAddress": "192.168.1.22",
  "port":      14321,
  "clusterId": "cluster-xyz",
  "state":     "member",            // "member" | "pending-outbound" | "pending-inbound"
  "joinedAt":  1716998460000,       // epoch ms; null while pending
  "lastSeen":  1716998500000        // epoch ms; null if never contacted
}
```

`Invite` (the pairing session, from invite-node/-status/-received/respond):

```jsonc
{
  "inviteId":  "inv-9f3a1c",        // correlation / dedup key
  "fromNodeId":   "NODE-A",
  "fromNodeUuid": "b3d4...",
  "fromNodeName": "Lab desk A",
  "toNodeId":  "NODE-B",            // null if unknown to the inviter
  "clusterId": "cluster-xyz",
  "clusterFriendlyName": "Lab 3 desks",
  "pin":       "402199",            // present only in the inviter's invite-node RESULT; null everywhere else, never logged
  "state":     "pending",           // "pending" | "paired" | "declined" | "canceled" | "expired" | "failed" | "rejected"
  "createdAt": 1716998400000,
  "respondedAt": null
}
```

## Typical flows

**Found a new cluster (first node).** `cluster:get-node-id` → `clusterId:
""` → `cluster:create` (the manager mints a unique UUID v4 `clusterId`) →
persist the `cluster:identity-changed` payload to node-settings. The node is
now a cluster of one and can invite. This explicit step is **optional** — its
only value over the auto-found below is naming the cluster (`clusterFriendlyName`)
before the first invite.

**Invite a node (inviter).** `cluster:invite-node {address}` → show the
returned `pin` → tell the user to read it to the other node's operator →
watch for `state:"paired"` via `nodes:changed` (or poll
`cluster:invite-status`). If this node isn't clustered yet the invite
auto-founds a cluster of one first (same mint-and-record as `cluster:create`,
emitting `cluster:identity-changed`), so a UI need not orchestrate a separate
create step.

**Receive & accept an invite (joiner).** Handle `cluster:invite-received` →
prompt "enter the PIN shown on `fromNodeName`" → `cluster:respond-to-invite
{inviteId, accept:true, pin}`. A `result` with `state:"paired"` means
joined (the manager also pinned the peer and emitted
`cluster:identity-changed` with the adopted cluster — persist it). Decline
with `accept:false`. On a pending result, clear the input and show the returned
`attemptsRemaining` (2, then 1). Wait for a new submission; never resubmit
automatically or overlap submissions. Refresh a known invitation on remount
using `cluster:invite-status`. Initial and terminal invitations omit the count;
absence does not imply any particular number. A replacement invite from the same `fromNodeUuid`
automatically cancels the older ID; handle its `cluster:invite-canceled`
notification before presenting the replacement.

**Remove a node.** `nodes:remove {nodeId}` → `{removed:true}`. The manager
drops the peer locally, deletes its pin, and best-effort notifies the peer;
removal is authoritative locally even if the peer is offline.

## Errors

`result` vs `error` is the "did it apply?" vs "could I even process this?"
signal. Use the standard JSON-RPC `error` object `{code, message, data?}`.

| Code | Meaning |
|---|---|
| `-32700` / `-32600` / `-32601` / `-32602` | parse error / invalid request / method not found / invalid params |
| `-32603` | internal error — the change did **not** take effect |
| `-32001` | unknown `inviteId` (`invite-status`, `respond-to-invite`) |
| `-32002` | invalid invite state — e.g. `respond-to-invite` on an outbound or already-terminal invite (`data:{inviteId,state}`) |
| `-32004` | precondition not met — `create` while clustered (`{reason:"already-clustered"}`). `invite-node` while unclustered no longer errors: it auto-founds a cluster of one instead. |

Note the deliberate splits: a **malformed** PIN (not six digits) is
`-32602` (no attempt spent), but a **well-formed-but-wrong** PIN is a
`result`: pending with a confirmed count, or failed with `pin-attempts-exhausted`
on the third mistake (`incorrect-pin` on the first with an older peer).
A transport failure ends the flow without an incorrect-PIN reason.
A target that refuses because it is **already clustered** is a `result` with
`state:"rejected"` (`reason:"already-clustered"`), also not an error. Full table
and per-method surface in spec §7.6.

## Identity, certificates & storage

Generated on first run and reused forever after, under
`<config-dir>/cluster/` (dirs `0700`, key/pin files `0600`):

```
<config-dir>/cluster/
  identity.json            # { "node_uuid": "...", "created_at": <epoch ms> }
  node.key                 # this node's private key (PEM) — never leaves the host
  node.crt                 # this node's self-signed leaf (PEM)
  trusted/                 # the trusted-node store: ONE <peerUuid>.json per pinned peer
```

The **node UUID is the trust principal** (cert subject `CN`/URI SAN), not
the hostname — hostnames are mutable, non-unique, and spoofable. Removing a
node deletes its `trusted/<uuid>.json`, which is the only revocation
mechanism (no CRL/OCSP). This keypair + `trusted/` store is the shared
trust fabric other inter-node services (`nvpair-workload-manager`,
`nvpair-errors` peer-sync) are intended to reuse. Full format in spec §7.4.

A peer's UUID reaches the store from the network (pairing, endorsed roster
entries), so the store treats it as an opaque identifier, never a path. It
refuses to load, pin, or remove an identifier that is not a single local
filename component — empty, `.`/`..`, either platform's separators, Windows
drive or stream syntax, NUL bytes, or a reserved device name — without
cleaning or renaming it, and without touching disk or announcing a change.

## Inter-node networking

- One HTTP listener on TCP **`14321`** serves both the plain-HTTP **pairing
  channel** (`POST /v1/cluster/pairing`, used only during a pairing, before
  any pin exists, authenticated by the PIN) and the **mTLS trusted
  endpoints** (`POST /v1/cluster/members/remove` and `POST /v1/cluster/roster`,
  reachable only by already-paired peers). Open `14321/tcp` in the firewall
  / installer rules.
- Pairing phases are ordered per invitation. The inviter answers a
  Completion request with HTTP `409` until that invitation's Initial Exchange
  and PIN setup have finished, without advancing the exchange; a retried
  final Completion after success still receives the cached success response.
  When an invite tries several addresses, only the attempt that finished
  setup publishes the PIN and can complete. Once the joiner has shown an
  invitation (`cluster:invite-received`), a later Initial Exchange message
  for it, invalid or repeated, is answered by the protocol (a protocol error
  when it is invalid; a repeated message need not be one) without ending the
  invitation or showing it again. A new Initial Exchange for an invite ID that already has
  a recorded outcome receives HTTP `409` and changes nothing.
- Completion retries: a supporting joiner sends a fresh UUID in `completionId`
  for each explicit submission, starting with the empty kickoff. The inviter
  echoes it and includes `attemptsRemaining` on a verification rejection
  (2, 1, then 0). The budget belongs to the invitation; the original five-minute
  deadline does not move. A repeated final message in the same pending exchange
  gets the cached rejection without another check. Only the final Type 6 message
  has automatic transport retries (up to three sends of the same message).
  A stale exchange cannot advance the next one. A lost session needs a new
  invitation. No protocol change to durable admission or authenticated ack.
- Inviter budget and address fallback: one invitation's network work, from
  resolving its candidate addresses and ordering them by reachability (one
  probe, ending at most 1 second after it starts, that puts first the
  best-ranked address to accept a connection by then) to any dismissal, is
  bounded by one 24-second budget. Setup gets the first 22 seconds, each
  request at most 10 of them (connecting at most 3), and the last 2 are
  reserved for dismissal. A host name is resolved once, before any pairing
  traffic, to its first address; a name that does not resolve in time is not
  used, and a name for an address already in the list is not tried twice.
  Every setup and cancel request then goes directly to that numeric address
  (with its port and IPv6 zone): no proxy from the environment, no redirect
  followed, no later lookup. A completed pairing still reports the address as
  it was given. The same invite ID moves on to the next address only when the
  attempt's first request never connected (refused, or the connect timed out)
  or was answered directly, and read completely, with `400`, `429`, `500` or
  a `409` that is one line of plain text; no cancel is sent then. Any other
  failure ends the invitation `failed` (only a complete JSON refusal before
  the invitation is shown ends it `rejected`): a redirect, a gateway error, a
  `409` that is neither plain text nor a complete refusal, an unreadable or
  oversize reply, a setup reply whose members repeat, appear in another case
  or are null, a timeout, a reply lost after the joiner may have shown the
  invitation, or a final setup reply other than `200` with a JSON object whose
  `msg` is present and empty. Send a fresh invitation then. A setup whose
  budget runs out before its PIN is published, even while publication waits
  for local locks, or that a cancel or teardown overtakes, publishes no PIN.
  The joiner's Completion and the inviter's cancel read their replies as
  before.
- Dismissal: when a setup may have reached a joiner, the inviter records its
  own outcome first and then, before answering the invite request, sends one
  best-effort cancel to the address it tried. If the joiner may already show
  the invitation, it also sends one to the first address it had not tried,
  where the same joiner may still be reachable; candidate addresses are not
  authenticated, so that may be another node, where a cancel for an unknown
  invite ID changes nothing. Both are sent at once, never retried, bounded by
  2 seconds and the rest of the budget, and their replies are not
  interpreted. Nothing proves a joiner received one: a joiner that no address
  reaches keeps its prompt until its own expiry, and setup traffic delayed in
  the network can leave an unshown setup on a joiner until its expiry,
  holding one of its 64 pending-setup slots meanwhile.
- The budget bounds network work, not how long a caller waits: queued
  requests, lock waits and disk writes come on top. It also exceeds the
  broker's 5-second worker health deadline, so a long invitation can fail a
  health probe, and several in a row can get this worker restarted.
- A cancel, a joiner's terminal signal or a teardown applied while the
  inviter's Initial Exchange runs stops it before its next round trip. Local
  requests wait their turn (see above), so a `cluster:cancel-invite` or
  `cluster:leave` sent while `cluster:invite-node` runs is applied only after
  that request answers; a joiner's signal or a removal by a peer arrives
  over the network and can be applied in between. On the joiner, a delivered
  cancel for an invitation whose Initial Exchange is still in flight drops
  that setup and records its invite ID as canceled, so it is never shown and a
  later exchange for that ID receives `409`; nothing is notified because
  nothing was shown. A cancel for an ID the joiner has no session for changes
  nothing. Older and newer follow the order in which this joiner registered
  the setups (on their first setup request), not when later messages arrive,
  the invite IDs, clocks or anything the inviter sends; this says nothing
  about which invitation the inviter intended last. A joiner supersedes a
  sender's older pending invitations only when the newer one can be
  published (no teardown pending, not already clustered, none of the older
  ones being answered at that moment), and sends `cluster:invite-received`
  before a cancel delivered for that invitation is applied and notified. A
  setup registered before an invitation from the same sender that is already
  shown and still pending is not published, however late its key-exchange
  request arrives, so it never replaces that invitation. The joiner shows an invitation while answering the
  key-exchange request, and only then sends its protocol reply. Otherwise it
  answers HTTP `400` when the inviter's pairing information cannot be read,
  the rejected `409` (`already-clustered`) when it is already clustered, and a
  plain `409` when a teardown is pending, the invite ID has a recorded
  outcome, the setup was replaced, an older invitation from the same sender
  is being answered, or a newer one from the same sender is already shown;
  it releases only that unshown setup and records nothing for its invite ID,
  and every shown invitation keeps its prompt, session and expiry. The final
  setup message for a shown invitation receives `200` with an empty message.
  A decline, failure or expiry signal that arrives while an invite moves to
  its next address ends the invitation.
- Logs of the outbound pairing requests (the inviter's setup and cancel, the
  joiner's Completion and terminal signals) use fixed failure categories and
  numeric HTTP status codes, not response text or target URLs. Inbound
  handlers are outside this statement.
  A joiner that cannot read the inviter's pairing information logs a fixed
  message without the invite ID or the peer-supplied cause.
- The manager no longer runs its own `_nvpair-cluster-manager` mDNS
  advertise/browse. Its `cl` port is registered with the
  `nvpair-node-scanner` discovery daemon (carried on this node's one
  `_nvpair-node` record), and it resolves peer addresses from the
  daemon's `discovery:node-*` events (relayed by the broker); a
  Broker-supplied address always wins, so manual-only nodes are still
  invitable and discovery-less networks still work.

## Peer address roaming

`POST /v1/cluster/roster` adds optional `selfAddresses: string[]`: numeric
`host:port` endpoints for the **authenticated sender itself**, including routed
overlay addresses from the local interface publisher. Older peers may omit it.
The receiver learns only from that pinned connection's source host (keeping the
known listening port), the sender's self-report, or a successful pinned response.
Relayed roster addresses, names, mDNS and public previews never update this set.
Identity always comes from the exact certificate pin, not an address.

Local-only `pairingAddress`, `addressCandidates` (endpoint, first learned time,
last authenticated success, last attempt), and `nextAddressProbe` are persisted
atomically inside `cluster/members.json` with mode **0600**. These fields are not
added to the JSON-RPC member projection. The existing `ipAddress` is the most
recent authenticated reached host; the manual-node worker follows it for
cluster-derived entries, so existing node detail shows the reached address.
User-saved entries retain their address, name, kind and precedence.

At most **8** distinct endpoints are retained per member, most recent successful
first, with the pairing-time endpoint retained as a fallback. Learned endpoints
expire after **30 days** without authenticated success (untried claims age from
first receipt; repeating a claim does not renew it). Only numeric unicast IPs
and ports 1–65535 are accepted; unspecified, multicast, broadcast, IPv4 link-local
and self-reported loopback addresses are rejected. IPv6 link-local hints use the
receiving/dialing connection's **local** zone, never the sender's interface name.

The existing reachability chooser orders attempts within the whole-request
budget; TCP acceptance alone never proves identity. At most **one unproven
candidate per member per 30 seconds** is admitted to a dial walk, across
concurrent reconciles and restarts, rotating fairly across untried hints.
Redirects are not followed. Every application connection still verifies the
member's exact current pin. A hostile address can fail, not impersonate a peer.
Removal/rejoin is serialized with learning and clears all hints; a request or
response already in flight cannot restore removed state.

At least one authenticated rendezvous path must remain: for example a peer
reaches the other's saved overlay address and teaches its own current addresses.
If both machines lose every known path, re-establish reachability explicitly;
this is not an unauthenticated discovery or naming service. Endorsements still
fan out certificate trust, but a third party's relayed address grants no
address-learning authority.

## Cluster trust fan-out

Pairing is point-to-point, but trust is **not** left point-to-point: every
member transitively trusts every other member, so pairing A↔B then A↔C also
leaves B and C able to mTLS each other — no manual B↔C pairing needed. On
each pairing both sides sign an **endorsement** of the peer's cert (Ed25519,
stored with the pin); members then exchange **rosters** over the mTLS
`POST /v1/cluster/roster` endpoint and pin any peer endorsed by a node they
already trust, iterating to a fixpoint.

Pairing also assigns each node a durable, monotonic **admission epoch**. A
removal is an admission-targeted proof containing the original remover's
signature/cert plus endorsements from relays. This lets a machine that was
offline verify its removal through an older trusted member even if it never
pinned the remover. Proof is persisted before de-pinning, survives restart,
has no time-based expiry, and is deleted only after a strictly newer
authenticated admission of that machine is pinned. A unanimous `403` without
such proof is not enough to make a machine leave—another member may simply
have left and dropped its pins. A bare authenticated rejector is instead
de-pinned as a departed peer after the local cluster generation is rechecked,
so the surviving machine converges to the correct solo roster.

Proofs are accepted only for a target admission this machine has actually
authenticated; a signer cannot invent a very large epoch to block future
readmission. Endorsements must also name the endorser's current admission, and
legacy timestamp-only tombstones never revoke admission-aware membership.
Pre-v2 pins are deterministically migrated to their first admission so an
offline machine from an older install remains removable, including older files
whose cluster id was absent. Pairing grants a peer's mTLS pin only after its
membership is durable, and create/join activates admission only after the
provisional self/member/pin set is durable; startup rolls back a crash-left
provisional set. Local teardown is journaled and completed on restart before
stale settings can be applied; while that journal is pending, old pins cannot
authenticate and no new admission can activate. Startup fails closed if removal
replay or cleanup cannot be persisted. Unauthenticated pre-invite sessions must
begin with a valid Type-1 EAP message, are capped at 64, and expire on the invite
TTL when they never reach a user-visible invite.

Reconciles fire on pair success and removal, with a ~30 s heartbeat backstop.
The human PIN stays the only root of trust — nothing is pinned without an
endorsement chain leading back to a real pairing. Full model in spec §7.7.

## Security note

The six-digit pairing PIN is **temporary, low-entropy security debt**: it
protects against passive eavesdroppers and accidental joins but **not an
active man-in-the-middle** on the LAN, and must be replaced by a
high-entropy pairing code before cluster trust is relied on in production.
The repository [`SECURITY.md`](../../SECURITY.md) records the same boundary.

Trust is also **transitive** now (see fan-out above): a compromised member
can endorse certs the whole cluster will pin, widening the blast radius of
one bad node. This deliberate trade-off is why pairing should occur only on
a controlled network.

## See also

- [`../../SECURITY.md`](../../SECURITY.md) — pairing, trust, and mTLS
  boundaries as documented for the product.
- [`../VERSIONING.md`](../VERSIONING.md) — SemVer bump rules and
  version-stamp workflow.
- [`../readme.md`](../readme.md) — product overview and repository layout.
