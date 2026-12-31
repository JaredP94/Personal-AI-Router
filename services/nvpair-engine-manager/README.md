<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# nvpair-engine-manager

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


A config-driven control plane for Ollama, LM Studio, oMLX, and llama.cpp.
Engines with other names are refused. It handles detection, user-mode install,
start/stop/restart, health, and manifest-declared actions, not inference serving.
Keep each engine's overrides in `engines/<engine>.json`. If another valid
`*.json` file there names the same engine, PAIR processes do not check for each
other's saved port changes.

[llama.cpp](LLAMACPP.md) is supported on macOS arm64, pinned to b12171. Its
macOS build is not notarized, like PAIR itself. The dedicated `llamacpp-proxy`
serves it on port 1237. Select a cached GGUF with the allowlisted `--model`/`-m`;
`list_models` reads its OpenAI inventory. `engine:model-catalog` accepts
`{query?: string}` and returns `{models: [{id, file, size?, sha256?}]}` from
public, ungated, text-generation GGUF repositories. IDs are `owner/repo:Q4_K_M`;
only one unsplit Q4_K_M file is admitted. Empty query reads ggml-org, bartowski
and unsloth (50 repositories each). Public search is capped at 50 repositories,
100 query characters, 20 cached queries and a six-hour TTL. Requests have a
20-second aggregate timeout (broker: 25 seconds); metadata bodies are bounded
to 4 MiB. Existing `engine:action` supports llama.cpp `pull_model`,
`list_downloaded` and `delete_model`, including existing operation-ID progress,
asynchronous cancel and verified-peer remote management. See [the owned-cache
contract](LLAMACPP.md#go-model-hub-and-owned-cache) for checks, inventory and
cleanup. Desktop/TUI catalog and local/verified-peer installed-cache controls are
documented in the [engine guide](../../docs/engine-lifecycle.mdx#llamacpp-preview).
Peer cache inventory travels in `downloadedByEngine` on the existing model
inventory and discovery path; deletion uses the existing authenticated remote
operation, not a separate cache-control endpoint.

The bundled manifests under `manifests/` are the working reference for manifest
authoring. [Pinned archive installs](MANIFEST.md#pinned-macos-archive-installs)
use bounded extraction, signature/quarantine verification and atomic replacement;
repeating `engine:install` updates a stopped, PAIR-owned archive installation when
the manifest's pinned artifact changes, preserving its sibling model cache.

## Worker control health

An id-bearing `worker/health` request (no params) returns `{"ok":true}` with
that same id, inline on the stdin dispatch loop. Notifications receive no
response. This checks control-loop responsiveness, not engine, HTTP listener,
or domain readiness; it does not wait for engine operations.

## Communication

Bidirectional newline-delimited JSON-RPC 2.0 — the same conventions as
every other NVPAIR subprocess. Stdio by default; `--ipc <path>` dials a Unix
domain socket or Windows named pipe instead. The service is
**parent-agnostic**: it speaks to whatever owns its pipe (in practice
`nvpair-ui-broker`) and carries no front-end dependency, so the
same binary runs under any supervisor with zero code change. The `engine:*`
namespace is the surface the orchestrator/broker forwards from the UI.

## Local bundled-engine inspection (internal worker IPC)

`engine:inspect-updates` takes exactly an empty params object (`{}`); any
other params return `-32602`. A check that cannot complete or loses its
observation generation returns `-32000` (inspection unavailable). The result
and `engine:updates-changed` notification are full snapshots:

```json
{
  "instanceId": "e6f09cec-7aff-405a-8089-cc24b5e31a33",
  "revision": 1,
  "entries": [
    {"engine":"ollama","state":"unknown","reason":"no-proof","bundleVersion":"v0.40.15"},
    {"engine":"llamacpp","state":"blocked","reason":"unsupported"},
    {"engine":"lmstudio","state":"blocked","reason":"guidance-only"},
    {"engine":"omlx","state":"blocked","reason":"unsupported"}
  ]
}
```

The four engine IDs are in that order. `instanceId` is random per worker start;
`revision` increases within that instance and is a positive JS-safe integer,
not a relay sequence number. Only notifications use the relay-v2 epoch/seq
fields. This is a local worker contract for the broker, not an HTTP, peer or
installation endpoint. It carries fixed state/reason codes and optional
reviewed `installedVersion` / `bundleVersion` labels only.

Inspection uses the supported shipped descriptors and the effective local
manifest. Port changes are allowed, including saved empty launch arrays when
proven equivalent to the shipped process command. Changes to the command
or environment are not allowed. A bundled label describes an exact shipping
recipe, not a fresh vendor lookup or a claim about installed
bytes. Ordinary Ollama markers cannot prove an artifact, even if a digest is
present. A matching llama.cpp archive marker and contained layout still require
signature verification (`blocked/archive-verification-required`); inspection
never runs `codesign` or the engine. LM Studio and oMLX use vendor guidance. No
production upgrade pairs are enabled. Inspection does not probe listeners,
download, install, uninstall, change files, or grant permission to do so.

There is no sampling before the first check and no polling. Concurrent checks
share one filesystem sample with a five-second budget. A generation change
invalidates the old sample; operation starts and changes in installed/adopted
selection (including silent passive observations) invalidate the last result.
Once observed, affected entries are replaced with `blocked/unstable`; terminal
and passive commits can coalesce one replacement check. While an operation is
active, a check returns `blocked/busy` rather than waiting on its lifecycle
lock. Changed and invalidation frames are serialized, not emitted per read.
No filesystem I/O happens under the engine state or publication mutexes.

Metadata is sampled before and after bounded, root-contained reads; marker
reads are limited to 16 KiB and reject malformed or duplicate fields. Results
are point-in-time observations, not an exclusion lock, tamper detection or
content verification. External writers may change evidence without triggering
an event; refresh to observe it again. Manual lifecycle RPCs are unchanged.

## One-shot executable resolution

For normal CLI use, prefer [`nvpair engine <engine> [args...]`](../../docs/getting-started.mdx#using-an-engines-own-command-line),
which consumes these modes and launches the resolved executable. If the `nvpair`
wrapper is unavailable, invoke the bundled `nvpair-tui` by its full path with
`engine`; keep this binary beside it. No engine directory is added to PATH.

These read-only modes may run alongside the desktop application's engine-manager:

```sh
nvpair-engine-manager --list-engines
nvpair-engine-manager --resolve ollama
```

`--list-engines` prints a JSON array and exits 0. Each entry has exactly
`engine` (string), `display_name` (string), `installed` (boolean), and
`supported` (boolean), including engines unsupported on this OS/architecture.
Entries are sorted by engine name. Installed means the service's filesystem
detection succeeded or its service-only adoption criterion succeeded. For command
mode, detection requires the same CLI used by lifecycle operations, actions and
`--resolve`; a GUI app alone does not count as a CLI installation.

`--resolve <engine>` prints one JSON object and exits 0:

```json
{"engine":"ollama","path":"/effective/manifest/path/to/ollama","env":{"OLLAMA_HOST":"127.0.0.1:11435"}}
```

The path must exist and not be a directory. For process-mode engines it is the
same first matching detect path used by the service, not a PATH lookup or a
fallback to `runtime.bin`. For command-mode engines, an explicit `runtime.cli`
is the sole CLI candidate; otherwise `detect` declares the ordered CLI candidates
and the first existing non-directory path wins. A missing explicit CLI does not
fall back to `detect`. Per-user CLI overrides remain authoritative. Environment
variables, `~`, and `{install_dir}` are expanded before checking candidates.
`env` contains only the platform's
declared runtime environment (an empty object if none); callers should overlay
it onto the child process's inherited environment. Placeholders use the same
resolver as service operations, with `{host}` always `127.0.0.1`, `{port}` the
effective configured engine port (persisted override or manifest default), and
`{install_dir}` the engine's managed installation directory. Thus Ollama's CLI
targets the engine port rather than the proxy; Linux library paths are retained.

Both modes load the same embedded manifests and deep-merged per-user overrides
under the service's normal config root. They accept **only `--log-level`** in
addition to the selected mode. They never connect to stdio/IPC, bind listeners,
open cluster identity, start watchers, execute engine commands, change PATH, or
write settings. Like the service, they skip malformed user overrides and keep
the remaining effective manifests. Diagnostics are suppressed unless
`--log-level=debug` is explicitly supplied (`NVPAIR_LOG_LEVEL=debug` alone does
not enable them); debug diagnostics go to stderr. An empty or invalid explicit
`--log-level` value is a one-line usage error (exit 2), never an environment
fallback. Stdout contains only the JSON result. Failures exit 2 with a one-line
reason on stderr and no JSON: unknown engine, unsupported platform, or engine
not installed. Explicit debug logging
may add diagnostic lines before that reason.

When a process-mode engine has no detected executable, a single read-only
readiness probe checks for an externally adopted service on its configured fixed
port. It reuses the service's readiness check, is loopback-only, ignores HTTP
proxies, refuses redirects, and has a 500 ms total deadline rather than the
manifest's startup timeout. No port or readiness definition means no probe;
command-mode engines still require a filesystem installation. A successful probe
without an executable returns
`<engine> is running as an external service; PAIR has no executable for it`.
An unresponsive, unhealthy, non-loopback, or otherwise unidentified service is
reported as not installed, not guessed to be an installation. Listing applies
the same criterion and may spend up to 500 ms sequentially per missing supported
process-mode engine.

### oMLX CLI candidates

On macOS arm64, the bundled manifest checks these CLI paths in order:

1. `~/.omlx/bin/omlx`
2. `/opt/homebrew/bin/omlx`
3. `/usr/local/bin/omlx`

The manifest also requires `/Applications/oMLX.app/Contents/MacOS/omlx-cli`,
the target of the app's launcher (`detect_requires`). A stale launcher without
that target reports **not installed**; saved ON intent is retained but skipped
at launch without an error. In desktop, use **Install oMLX**; in TUI Engines,
select oMLX and press **i** to reinstall the app. PAIR does not delete or alter
`~/.omlx` to repair detection.

The Homebrew and `/usr/local` candidates are assumed to provide the same `omlx`
CLI and `start`/`stop` semantics as the app's launcher. This change does
not verify vendor CLI behavior. No app-bundle executable is a candidate:
`oMLX.app/Contents/MacOS/oMLX` is the GUI executable (also matched by lowercase
`omlx` on case-insensitive macOS filesystems), and `omlx-cli` and other bundle
helpers have unverified command-line and lifecycle semantics. A GUI-only install
is therefore not installed from PAIR's perspective; install the standalone CLI
or explicitly configure a verified CLI through a manifest override. LM Studio
retains its existing per-platform `runtime.cli` (`~/.lmstudio/bin/lms` on Unix).

### Uninstall never removes models or user data

Each manifest declares `models_dir`, its engine's model store (`~/.ollama`,
`~/.lmstudio/models`, `~/.omlx/models`). It must be a literal path, never derived
from `{install_dir}`. Engine removal is declarative: `uninstall.run` is for work
only a command can do (stopping a daemon), and `uninstall.remove` lists the trees
the engine manager deletes itself. Removal unlinks a symlink rather than
following it, refuses a target that is or sits inside the model store, and when a
target contains the store, removes everything except the store. The store
checks run before anything is unlinked, so a file reached through a link into
the store is refused too. Validation
rejects a manifest whose `remove` reaches the store, or that declares `remove`
without `models_dir`.

The bundled uninstalls remove only what an install put down: Ollama's app or
install directory, and LM Studio's `~/.lmstudio/bin` and `llmster` runtime. LM
Studio's conversations, credentials and settings are left where they are.

### Unsupported-target build fallbacks

FreeBSD can compile the engine manager, but is not a supported platform and has
no bundled engine manifests. Its fallbacks refuse app install-identity claims
and use ordinary process waiting rather than detached-downloader exit watching.
This does not extend the supported platform list.

### Fake-engine test cleanup

Each fake-engine executable (including test copies) has a per-test owner under
the run's `nvpair-em-test-*` directory. Before doing any work, the fake records
its PID and executable identity there; detached children inherit registration.
A `t.Cleanup` sweep force-kills owned process groups on Unix (individually
pinned, identity-checked processes on Windows) and fails the test if any remain. `TestMain` also checks registered
children and processes whose executables are under this run's directory, sweeps
survivors, and fails the run if a per-test cleanup was missed. Sweeps verify
executable identity before signaling PIDs and never target other test runs.
`TestFakeEngineCleanupOnFailedTest` exercises cleanup after a fatal assertion.

### Ollama: pinned initial download

Fresh installs use Ollama **v0.40.15** from
[its GitHub release](https://github.com/ollama/ollama/releases/tag/v0.40.15),
not a floating latest URL. Each SHA-256 comes from that release's
[`sha256sum.txt`](https://github.com/ollama/ollama/releases/download/v0.40.15/sha256sum.txt):
`Ollama-darwin.zip` (both Mac architectures),
`ollama-windows-amd64.zip`, `ollama-windows-arm64.zip`,
`ollama-linux-amd64.tar.zst`, and `ollama-linux-arm64.tar.zst`.
All five artifacts were independently downloaded into a fresh temporary directory
and hashed without executing or installing them. v0.40.15 exceeds the 0.14.0
minimum needed for `/v1/messages`. Ollama's own updates continue as before;
the pin only selects the initial install, not a permanent runtime version.

### oMLX: the release disk image

Fresh installs use [oMLX v0.8.4](https://github.com/jundot/omlx/releases/tag/v0.8.4)
on macOS arm64. PAIR downloads the official `.dmg` and copies the app to
`/Applications`. The manifest pins each image to its release SHA-256 and
selects by macOS major version: the macOS 26–27 image from 26 onward and the
Sequoia image for 15. An older macOS reports that no build fits. The MLX library
in the 26–27 image targets macOS 26.2, as it did in v0.7.3; this major-version
selector does not distinguish macOS 26.0 and 26.1. The manifest's
`disk_image` step, which the engine manager runs itself rather than through a
shell, mounts the image read-only, copies `oMLX.app` into a hidden staging bundle
beside `/Applications/oMLX.app` and renames it into place once complete (unless an
app is already there), detaches the image on every path — failure and
cancellation included — and opens the app. Opening it is what
writes `~/.omlx/bin/omlx`, the CLI shim PAIR detects and runs.

If oMLX asks **Enable `omlx` in Terminal?**, choose **Dismiss Now** to continue
without changing shell startup files. PAIR uses the shim's path directly and
does not need it on `PATH`. oMLX waits for a response before starting its
control socket, so PAIR can report it installed before it can start the server.
This vendor prompt can appear on a fresh account or on a later app launch while
the shim is still off `PATH`. It is separate from macOS first-open confirmation
and from oMLX's setup wizard. In the wizard, keep the server on loopback and
choose port **1235** instead of oMLX's default **8000** to match the bundled
PAIR configuration. The app updates itself afterwards, so the pin only affects
fresh installs.

`install.creates` names `/Applications/oMLX.app`: an install that finds an app
already there opens it but does not record it as PAIR's (and drops any earlier
claim), so it is never offered for uninstall. A claim records the created app's
file identity and covers that exact bundle only. On macOS this includes birth
time (stable across the install's rename); on Linux it includes ctime so a reused
inode cannot inherit the claim. Linux metadata changes also invalidate the claim.
Older device/inode-only claims no longer authorize removal; reinstall through
PAIR to establish a new claim. A copy put there later is a
different file, and so is a bundle oMLX's own updater swaps in: after an in-app
update PAIR no longer offers uninstall, and the app is removed from the Finder. Uninstalling an oMLX PAIR installed quits the app and removes
`/Applications/oMLX.app` and the two shims it writes (`omlx`,
`omlx-cluster-python`). The rest of `~/.omlx` — models, settings, model
settings, the API key, and anything else in `~/.omlx/bin` — stays.

### Command-mode engines: only what PAIR installed

A completed install writes `installed-by-pair.json` into the engine's install
directory. A command-mode engine's CLI sits in a vendor location — the LM Studio
and oMLX apps put theirs exactly where a PAIR install would — so only this marker
tells PAIR's install from the user's. Without it, `uninstall: false` is reported
and an uninstall request is rejected before stopping the engine or running any
command. Engines PAIR installed before the marker existed have no marker either:
remove those with the vendor's own uninstaller. The marker is cleared after a
successful uninstall, and when the engine is found already gone.

The command must also be covered: `uninstall.cli_roots` declares the directory
roots whose CLI files the uninstall removes, for example
`"cli_roots": ["~/.lmstudio/bin"]`. Homebrew and `/usr/local` oMLX installations are
not covered and report `uninstall: false`. Roots expand `~`, OS environment
variables and `{install_dir}`, must be absolute after expansion, and match whole
path components (not sibling prefixes). Missing or unresolvable roots cover
nothing; an absent CLI reports `uninstall: false`. Coverage is lexical: deleting
a root removes CLI symlinks within it, not external targets. Process-mode
engines retain the separate managed-install-directory request guard.

## JSON-RPC surface

Requests (caller → service):

| Method | Params | Result |
|---|---|---|
| `worker/health` | — | `{"ok":true}` — control-loop responsiveness only |
| `engine:get-installed` | — | `{ engines: [EngineStatus] }` |
| `engine:inspect-updates` | `{}` | [local inspection snapshot](#local-bundled-engine-inspection-internal-worker-ipc) (internal) |
| `engine:describe` | `{ engine }` | the engine's manifest |
| `engine:status` | `{ engine }` | `EngineStatus` |
| `engine:install` | `{ engine, start?, port?, bind? }` | `EngineStatus` (after install; also starts it if `start:true`) |
| `engine:install-tool` | `{ tool }` | `{ tool, installed: true }`, or a typed error (see Tool installs) |
| `engine:uninstall` | `{ engine }` | `EngineStatus` (after removal) |
| `engine:start` | `{ engine, port?, bind? }` | `EngineStatus` (after readiness) |
| `engine:stop` | `{ engine }` | `EngineStatus` |
| `engine:restart` | `{ engine }` | `EngineStatus` |
| `engine:repair` | `{ engine }` | `{ engine, outcome, restart_first?, message, status: EngineStatus }` |
| `engine:intent-status` | `{}` | `{ state, can_reset, message? }` |
| `engine:reset-intent` | `{}` | `{ reset, message }` |
| `engine:set-port` | `{ engine, port }` | `EngineStatus` (after rebind); oMLX server settings stay in its app |
| `internal:set-port` | `{ engine, port, operationId }` | `EngineStatus` (broker-only managed move, fenced by captured configuration) |
| `internal:cancel-set-port` | `{ operationId }` | `null` after canceling and joining that managed move |
| `engine:get-launch` | `{ engine }` | `LaunchState` (internal broker read) |
| `engine:preview-launch` | settings `Request` | normalized `Preview` with field errors (internal) |
| `engine:configured-ports` | — | `{ engines: [{ engine, port }] }`, including stopped engines |
| `engine:configure-launch` | `{ engine, settings, operationId, resume? }` | `LaunchState` after validation/persistence/rebind/restart (internal) |
| `engine:remote-get-settings`, `engine:remote-preview-settings`, `engine:remote-apply-settings` | settings `Request` including `nodeId` | target-owned snapshot, preview or receipt via verified pinned peer |
| `engine:get-load-profile` | `{engine:"lmstudio",model}` | revisioned per-model load options snapshot |
| `engine:preview-load-profile` | `{engine:"lmstudio",model,loadText,expectedRevision,format?}` | normalized literal argv (`load_args`) and value-free field errors, no mutation |
| `engine:apply-load-profile` | `{engine:"lmstudio",model,loadText,expectedRevision,requestId,format?}` | atomically persisted snapshot; affects the next load, not the current resident model |
| `engine:remote-get-load-profile`, `engine:remote-preview-load-profile`, `engine:remote-apply-load-profile` | same request plus remote `nodeId` | verified-peer settings transport; no manual/unverified targets |
| `engine:cancel-pull` | `{ engine, model, opId }` | `{ accepted: bool }` immediately; confirmation via the pull's terminal state update |
| `engine:action` | `{ engine, action, params, opId? }` | the engine's raw response. `action:"pull_model"` is streamed: it emits live `engine:pull-progress` notifications and returns the pull's terminal result (see below). An action whose manifest declares `restart_after` (LM Studio's `delete_model`) restarts a running engine before replying, so the response also means the engine is back and healthy. An HTTP action waits 30 s for the engine's response headers unless its manifest declares `timeout_s` (seconds); Ollama's `run_model`, oMLX's `load_model` and `chat`, and LM Studio's `chat` declare 600, because a cold model load or a long prefill sends nothing until it finishes |
| `engine:logs` | `{ engine }` | `{ lines: [LogLine] }` |
| `engine:errors` | — | `{ errors: [ServiceError] }` |
| `engine:models` | — | `{ models: [string], modelsByEngine: { <engine>: [string] }, loadedByEngine: { <engine>: [string] } }` — the flat de-duplicated union of every running engine's models, the per-engine breakdown keyed by engine name, and the per-engine set of models currently **loaded in memory** (all normalized from each engine's `list_models` / `loaded_models` action `result` spec). `modelsByEngine` carries a key for every running engine whose inventory was successfully queried, including an empty list = "running, no models available"; a missing key means not running / not queryable / invalid response. `loadedByEngine` uses the same known-empty distinction for residency and also omits engines with no loaded endpoint. The `/v1/models` HTTP surface returns the same shape. |
| `engine:remote-get-installed` | `{ node }` | `{ engines: [EngineStatus] }` fetched from the remote node over `ec` mTLS |
| `engine:remote-install` | `{ node, engine, start? }` | `{ opId, status: EngineStatus }` after the remote install (live progress via `engine:remote-progress`) |
| `engine:remote-install-tool` | `{ node, tool }` | `{ opId, result: { tool, installed: true } }`, or the remote tool's typed error |
| `engine:remote-cancel-pull` | `{ node, engine, model, opId }` | peer's `{ accepted: bool }`; requires verified inventory and pinned mTLS |
| `engine:remote-pull-model` | `{ node, engine, model?, params?, opId? }` | `{ opId, result }` after a successful remote pull (live progress via `engine:remote-progress`); engine-level failures, including HTTP 200 streams containing `error`, return a JSON-RPC error |
| `engine:remote-start` | `{ node, engine, port? }` | `EngineStatus` from the remote node (always loopback `127.0.0.1`; no per-call bind override on the remote path) |
| `engine:remote-stop` | `{ node, engine }` | `EngineStatus` from the remote node |
| `engine:get-activity` | — | `{ busy }`: an install, uninstall, tool install, model download or model delete is running here, whether this app or a paired node asked for it |
| `engine:remote-update-app` | `{ node, requestId, version }` | `{ accepted, reason? }` from the node; see [App update requests](#app-update-requests) |
| `shutdown` | — | `null` |
| `log/set-level` | `{ level }` | `{ level }` |

### App update requests

`engine:remote-update-app` resolves a verified peer and sends
`POST /v1/app-update` on its paired control connection. The HTTP body accepts exactly
`requestId` and `version`. The receiving engine-manager derives the caller from
its certificate, relays the question to its broker, and rechecks the pin and
active admission before releasing the answer. No endpoint installs an app in
engine-manager. An unanswered question is a relay error; a refusal by the
receiver is a normal response with `accepted: false`. See the
[broker update protocol](../nvpair-ui-broker/README.md#appupdate-requested).

### Per-model LM Studio load options

The [load-profile protocol](../nvpair-ui-broker/ENGINE_SETTINGS.md#per-model-lm-studio-load-options)
layers literal per-model options on the existing engine settings flow. Profiles
are private node-local `0600` configuration beside `engine-state.json`. Every
PAIR-initiated LM Studio load, including verified-peer loads and restoration of
this session's PAIR-loaded models after restart, uses the saved argv. Each load
first checks the daemon's resident identifiers with bounded `lms ps --json`.
HTTP-server restart does not unload models: resident identifiers are reused
without duplicate loads, even when saved tuning changed. **PAIR never unloads a
model automatically:** CLI 0.4.1 removes the immutable `instanceReference` from
its JSON listing; the remaining identifiers are reusable and cannot prove
ownership. See the linked protocol for the read-only vendor evidence. Explicit
**Eject**, then **Load**, applies saved options. Profile snapshots add advisory
`loadState` (`unloaded`, `loaded`, `reload-required`, `unknown`) and a value-free
`reason`. Desktop shows "Loaded with different options — reload to apply" beside
the model when submitted tuning differs; unverified or unreadable residency has
its own visible message. These states never grant unload permission. Load
observations are cleared on authoritative disappearance and engine stop; separate
session-local restoration intent can restore a missing model after restart.
Failed or malformed listings stop restoration rather than loading blindly. A failure is reported
once without values or a fallback to defaults. Successful deletion
removes its profile. Orphans are pruned only after successful authoritative
inventory, retaining edits newer than the inventory's captured generation.
Unknown/stopped/malformed inventories never prune. Apply changes only the next
load. Only the documented typed load-tuning allowlist is accepted, in long
`--flag value` or `--flag=value` form. Unknown options (including engine working
directories) and previously saved invalid options fail visibly without changing
the saved file. This intentionally differs from opaque engine launch arguments:
per-model options run on every load and have a narrower practical catalogue.
No load behavior changes for other engines.

### Editable launch settings

Use the [broker settings API](../nvpair-ui-broker/ENGINE_SETTINGS.md) for client
edits, not the internal configure method. Ollama and LM Studio support server
port, proxy port, arguments and leading environment assignments. oMLX keeps its
`omlx start` app launch unchanged; only its PAIR proxy port is editable.
[Launch notation](LAUNCH_TEXT.md) and [manifest bindings](MANIFEST.md) describe
literal pass-through, managed-networking rejection, private persistence and
secret-safe diagnostics. Remote settings require verified pinned peers; bare
manual engines and discovery previews are never settings targets. Peer settings
streams forward live snapshots for Ollama, LM Studio, oMLX and llama.cpp, stamped
with the verified peer's node identity, including later effective-port changes.

A failed apply compensates under the same engine operation lock: the exact
previous override (or its absence), proxy port and running state are restored.
Override writes use a private temporary file, sync and rename, including during
restoration. Recovery has a separate bounded 20-second context, so canceling the
apply cannot cancel compensation. A failed compensation reports restoration
failure and does not restart the engine; a shutdown that cannot be confirmed is
reported explicitly. Restarts preserve the previous effective bind address;
unknown adopted binds narrow to loopback, never a wider manifest default. oMLX
remains app-managed: proxy recovery never stops or restarts the app.

A running engine's effective listening port can differ from its configured
server port. An apply that does not restart the engine, such as a proxy-only
edit, keeps reporting the port the engine actually listens on, in its result and
on later reads. Only a stopped or restarted engine takes the configured server
port as its next listener.

### Tool installs

`engine:install-tool` installs only the fixed allowlist below.
`engine:remote-install-tool` installs from that same allowlist on a pinned
cluster peer over `ec`, preserving the typed tool error codes below. Tools are
not engines: macmon never appears in engine lists, engine cards, or manifests.

| Tool | Platforms | Detect (first executable regular file) | Install |
|---|---|---|---|
| `macmon` | `darwin/arm64` | `/opt/homebrew/bin/macmon`, `/usr/local/bin/macmon` | `<brew> install macmon` |

Homebrew is found only at `/opt/homebrew/bin/brew`, then
`/usr/local/bin/brew` (first executable regular file). PATH is never searched.
The command runs as the engine-manager user, without `sudo` or
`HOMEBREW_*` environment overrides. An already detected tool is a no-op;
a successful command must leave the tool detectable.

| JSON-RPC code | Meaning |
|---|---|
| `-32602` | Invalid params: missing or empty tool; also an unknown tool on the local method. |
| `-32010` | `homebrew-missing`: no executable Homebrew candidate was found. Install Homebrew, then run `brew install macmon`. |
| `-32011` | `unsupported-platform`: the node is not `darwin/arm64`. |
| `-32012` | `install-failed`: the install command failed or macmon was not detected afterwards. Command failures include only the last 20 stderr lines, capped to the last 4096 bytes; stdout is discarded. |

### Engine coordination and recovery

PAIR takes a per-engine OS lock for lifecycle changes in a shared data folder.
A second process attempting a conflicting change gets a busy error. Install and
uninstall record unfinished work durably with the OS boot identity, so a process
exit releases the lock but cannot make partial engine files look installed.
There is no automatic retry of the interrupted operation or force-unlock. Stop
persists OFF before attempting to stop the engine; even a failed stop can leave
it saved OFF. Startup restoration only considers engines explicitly saved ON.

`EngineStatus` can include `blocked` (boolean), `block_reason` (display text),
and `recovery_action` (`repair`, `restart_computer`, `reinstall`, `fix_folder`,
or `unsupported`). Interrupted install/uninstall blocks the affected engine,
not other engines. `engine:repair` is local and does not inspect or change any
running listener. Its outcomes are `done`, `restart_needed`, `reinstall`, and
`not_needed`. Repair saves OFF before clearing an interrupted-change block;
it starts or stops nothing. Follow the reply if a restart or reinstall is
required first.

`engine:intent-status` reports `ok`, `damaged`, `unsafe`, `unsupported`, or
`unreadable`; only proven damage sets `can_reset`. `engine:reset-intent` checks
again before forgetting all four engines' saved ON/OFF choices. It does not
start or stop engines, require a restart, or delete models or settings. It does
not reset unsafe or unreadable files.

The shared lock and stores require private folders without symlinks in their
paths (including linked home or config folders). PAIR sets mode `0700` on its
own data and `engine-bin` folders when owned by the current user, not on the
home folder or other ancestors. Access control lists (ACLs) are not checked.
Engine changes require Apple Silicon macOS on local APFS with ownership enabled,
or Linux on an EXT filesystem. Windows, Intel Macs and other filesystems refuse
engine changes with an explanatory reason. The `engine-bin` lock does not cover
external vendor install paths. Keep each engine's overrides in
`engines/<engine>.json`. If another valid `*.json` file there names the same
engine, PAIR processes do not check for each other's saved port changes.
PAIR manages only Ollama, LM Studio, oMLX, and llama.cpp; engines with other
names are refused. Uninstall does not automatically drain in-flight model pulls.

### Enabled-engine startup gate

The broker-internal `engine:restore-enabled` notification accepts
`{excludedEngines?: string[]}`. Engines excluded because their settings recovery
failed are not started by this restoration attempt. Other saved-ON engines still
restore, and exclusions never change persisted ON/OFF intent. Invalid gate params
skip the entire attempt. The broker retries reconciliation on its next startup,
manager worker restart, or an explicit engine start/restart; see
[settings recovery](../nvpair-ui-broker/ENGINE_SETTINGS.md#state-progress-and-recovery).
Desktop does not consume or send this internal notification.

Restoration exclusions are not the launch safety boundary: every launch/adoption
passes `Executor.doStart`, which requires broker authorization. Ordinary starts
retry recovery via the internal `prepare-start` relay before acquiring the engine
operation lock, then check the grant via `authorize-start` at `doStart`. Local and
remote starts fail closed with the same value-free error when recovery fails or
the broker cannot authorize them. Apply/rollback restarts use their active broker
operation ID, avoiding recursive recovery while holding that engine lock. See
[the protocol](../nvpair-ui-broker/ENGINE_SETTINGS.md#internal-worker-and-authenticated-peer-surfaces).

### Startup cancellation

A command-mode control CLI can launch its daemon before the CLI exits. Failed
or canceled starts run the bounded official stop command if a CLI actually ran,
including nonzero exits, before releasing the lifecycle lock. A command that
could not spawn does not authorize cleanup. Shutdown cancellation therefore
cannot skip cleanup merely because readiness had not begun.

### Shutdown sweep

`engine:prepare-shutdown` and the EOF/transport-exit path join one concurrent
engine sweep per executor. Every caller waits for it to finish. Later calls
retry only process-handle or command-stop failures that can still be resolved;
a declined foreign listener is not repeatedly probed. Shutdown rejects new starts
and never changes saved ON/OFF intent. Engines still stop concurrently.

### Local bind permission

A local `bind` override must be an IP address on loopback unless the operator
explicitly enables the persisted node setting `engine_allow_lan_bind` (default
false). Engine-manager reads it live through the broker on each non-loopback
override; absent settings workers, read errors, invalid replies and a two-second
timeout all deny permission. Revoking it affects subsequent starts, not listeners
already running. Remote starts always use `127.0.0.1`, regardless of this setting.
This opt-in does not add authentication to third-party engine APIs. It governs
per-call overrides, not user-authored manifest launch commands.

Internal notifications `engine:settings-request{id, method}` (only
`settings/get-engine-allow-lan-bind`) and
`engine:settings-reply{id, result, error?}` carry the correlated read between
worker and broker; neither is a client subscription event.

### Passive status and model deadlines

Status and get-installed share bounded presence probes without holding the
lifecycle lock. A normal status read during an operation returns its current
snapshot; explicit port checks and model sweeps wait within their caller's
budget. Observations are discarded if a lifecycle operation or a newer state
change intervened, so a delayed readiness reply cannot undo stop or set-port.

Two bundled manifests may name the same backend port: LM Studio and oMLX both
default to `1235`. While one engine runs there, every passive status read of the
other would put its readiness request to the wrong engine, which refuses and logs
it when it requires an API key. A refusal is therefore remembered, and the
listener is not asked again on that engine's behalf while all of this holds:

- this manager does not consider the engine running (a running engine is always
  asked, because the request is its health check);
- the engine's own state has not changed since the refusal, which any lifecycle
  operation on it does;
- another engine of this manager is running and healthy on the same address (the
  address its readiness probe resolves to, not just the port number), it is the
  engine that was there at the refusal, and its state has not changed since;
- the refusal is less than five minutes old;
- the caller did not name the port (`engine:status` with a `port` always asks).

Only a refusal is remembered: an HTTP answer that is not the engine's. A request
that got no answer is asked again on the next read. The refusal is stored with
the rest of the passive observation, so a probe that was in flight across a
lifecycle operation leaves nothing behind. A listener that answers for an engine
is adopted as before, whichever other engine it also answers for, so an
OpenAI-compatible engine with authentication off can still be reported under
both names; neither answer is proof of identity, and neither hides the other.

A complete inventory is reused for up to 30 seconds. Engine lifecycle and model
mutations invalidate it, as does a change to the llama.cpp cache directory's
identity or modification time. The loaded-model watcher still checks live
resident sets at its configured interval, reusing unchanged downloaded-model
rows without extending their original 30-second lifetime. A successful disk scan
can be reused even if a live engine query failed; the partial aggregate is
returned for that request only.

The five-second model sweep budget includes status probes and operation waits.
`GET /v1/models` returns HTTP 503 if the sweep cannot complete in time, rather
than a successful partial or empty list; peers retain their last-good inventory.
The local `engine:models` result remains best-effort with the same payload.

### Effective capabilities

`EngineStatus` = `{ engine, display_name, installed, running, healthy, port?, capabilities }`.
Every status snapshot, lifecycle result, and `engine:state-changed` notification
includes all seven boolean capability flags, derived by Go from the effective
manifest (including user overrides), the host OS/architecture, adoption state,
and command-mode CLI coverage:

| `capabilities` field | True when |
|---|---|
| `list_models`, `pull_model`, `delete_model` | The effective manifest declares that action and has a platform block for this host. |
| `delete_restarts_engine` | `delete_model` is declared with `restart_after: true` on a supported platform. |
| `set_port` | The platform's start argv, CLI args, or environment reference `{port}` — a probe or stop template alone moves nothing — and `engine:set-port` would not refuse the engine as externally adopted, which is the same adoption check it makes (a command-mode engine with an official stop command can be moved). |
| `install` | The effective manifest has a platform block for this host OS/architecture. |
| `uninstall` | `install` is true, an uninstall `run` or `remove` is declared, and the install is not externally adopted. Command mode additionally requires PAIR's install marker and the resolved CLI to be within a declared `uninstall.cli_roots` directory. |

Unsupported platforms report all flags false. Bundled oMLX supports model listing
but never pull/delete; its start command has no `{port}` input, so `set_port` is
false. LM Studio deletion reports `delete_restarts_engine: true`.
Capabilities describe support, not readiness or guaranteed success: normal action
validation, port conflicts, ownership checks, and operation errors still apply.
`engine:remote-get-installed` and other remote status results carry the **peer's**
capabilities unchanged, not capabilities inferred from the caller's manifests.
Clients must treat an absent `capabilities` object from an older peer as all-false.

Notifications (service → caller): `engine:ready{version}`,
`engine:state-changed{EngineStatus}`, `engine:updates-changed{instanceId,revision,entries}` (internal),
`engine:models-changed{engine, models}` — pushed when an engine's set of
loaded (in-memory) models changes (explicit load/unload, JIT auto-load, or
TTL/idle eviction); `models` is the full `engine:models` shape (incl.
`loadedByEngine`) so a consumer swaps its whole snapshot,
`engine:install-progress{engine, stage, percent?, error?}`,
`engine:pull-progress{engine, model, opId, canCancel, op, stage, percent?, message}` (live progress for a
local model pull driven via `engine:action{action:"pull_model"}` — the local
counterpart of `engine:remote-progress`; frames are coalesced to changes in
stage/percent; terminal states are `done`, `cancelled`, `interrupted`, or `error`, and
a failed pull emits a terminal `stage:"error", percent:-1, message` frame so a
UI converges even if its synchronous call already timed out),
`engine:remote-progress{opId, node, engine, model?, canCancel?, op, stage, percent?, message}`
(relayed live progress for a remote install/pull), and — for the error
pipeline — `errors:report` / `errors:clear` (consumed by `nvpair-errors`
via the broker; see below).

Progress `percent` is optional: unmeasured stages omit it (zero internally),
positive values report measured download progress or terminal completion, and
negative values are failure sentinels. Verification, vendor install commands,
and disk-image copies report stages without invented percentages. Clients must
replace the previous install percentage with an indeterminate stage when absent.

For `engine:action` with `action: "pull_model"`, a streaming engine-level
failure (including an HTTP 200 NDJSON `{"error":"…"}` frame) returns a
JSON-RPC error, not a successful result containing an error body. The peer's
pull endpoint emits a terminal error frame for the same failure, which the
initiating `engine:remote-pull-model` call propagates as a JSON-RPC error.
For Ollama, only a `{"status":"success"}` record confirms installation. PAIR
returns that record immediately, without waiting for the connection to close.
An empty stream or EOF after progress but before success is an error on both paths.

The `engine:remote-*` methods are the client half of remote engine
management: engine-manager resolves the target `node` in an `ec` peer
directory (fed by its own `discovery:subscribe{services:[ec]}` to the broker
relay). That directory uses the broker's canonical record key: verified peers
use their host UUID, while previews retain separate opaque record keys and
cannot shadow a verified target by claiming the same host UUID. The manager dials that peer's `ec` surface over pin-based cluster mTLS, and — for
`remote-install` / `remote-install-tool` / `remote-pull-model` — uses a caller-supplied pull `opId` or mints one,
relays each streamed progress frame up as `engine:remote-progress`, and settles
the request with the terminal result. Each NDJSON progress or terminal frame is
limited to 1 MiB; the limit applies per frame so a long operation can report
progress throughout its lifetime. They fail if this node isn't clustered or the target isn't a
verified, pinned cluster peer. Previews and manually added bare engines are refused. See "Remote engine management" below.

`engine:install`, `engine:start`, `engine:stop`, `engine:restart`,
`engine:set-port`, and `engine:action` run in their own goroutine on the
service side, so the read loop never blocks and their responses arrive when
the op finishes.

`engine:set-port` is the **persistent** port setter (distinct from the
one-shot `engine:start {port}` override, which reverts on the next restart).
Canceled or revoked operations queued on the engine lock cannot persist a port,
including when the engine is stopped. Managed broker moves additionally use the
internal correlated set/cancel pair above: cancellation is acknowledged only
when that operation has finished, so a timeout cannot leave a late write behind
fallback or rollback. See [broker protocol](../nvpair-ui-broker/ENGINE_SETTINGS.md).
It validates `1-65535` and atomically merges `runtime.port` into the existing
manifest override in the per-user `engines/` dir, preserving custom detection
paths, environment, and every unrelated field. If the host's matching platform
block already pins `runtime.port`, that pin is updated instead of the top-level
port; other platform blocks are untouched. With no existing override it writes
only `{ engine, runtime: { port } }`. This deep-merges onto the bundled
manifest, making `runtime.port` the single source of truth across restarts,
including one-shot CLI resolution. It applies the choice immediately, bouncing
the engine onto the new port if it was running. Setting the port back to the
bundled default removes the top-level and matching host-platform `runtime.port`
pins, pruning only objects emptied by their removal; the override file is deleted
only if no other customizations remain. Because the chosen port lives in the
effective manifest, restore is automatic: a normal `engine:start` (no explicit
port) and the adopt-on-fixed-port path both come up on the retained port.
Moving a **running, adopted process-mode** engine, or an adopted command-mode
engine without an official stop command, is **refused** with an error (nothing
is persisted). An identified command-mode engine with an official stop command
can be moved; see Adoption below.

## Engine-native surface (`em`)

The model-list surface (`--http-port`) carries two more paths besides
`GET /v1/models`. They answer with the **engine's own** view of itself:

| Path | Answer |
|---|---|
| `GET /v1/engine-stats` | `{ engine, supported, totals?, rates?, models?, error?, observedAt? }` — the engine's request and token counters, its average prefill and generation throughput, its cache efficiency, and the models it lists as active. `observedAt` is the millisecond timestamp of the snapshot. |
| `GET /v1/engine-activity` | `{ engine, supported, rows?, error? }` — the requests the engine is working on right now, one row per request, each with the phase the engine reported (`waiting`, `prefilling`, `generating`). |

Both are GET-only and answer `application/json`. Both are registered on the
same listener as `/v1/models`, but they are not the same audience:

- `GET /v1/engine-stats` is **cluster inventory** — the engine's counters for
  this node — so it is served behind the same two gates as `/v1/models`:
  plaintext for loopback only, cluster mTLS for pinned peers only. Every
  peer's scanner reads it.
- `GET /v1/engine-activity` is **this node's own business** — the requests
  the local engine is working on right now — so it is served over **loopback
  plaintext only**. The mTLS personality does not serve the path at all, so
  no peer can read another node's live engine rows. The only reader is this
  node's own oMLX proxy, which polls it while it serves a request.

The answers are **PAIR's own type**, mapped field by field from the engine's
admin API (`/admin/api/stats` and `/admin/api/activity` on the engine's own
port, the same port as its inference API). The engine's stats payload carries
its own `api_key`; PAIR's type has no field for it, so the key cannot leave
the node.

`supported` is `false` for an engine with no admin API — oMLX is the only
engine that publishes one — and for a failed fetch, which also carries a short,
sanitised `error` and never the engine's raw answer. A host that knows no oMLX
engine at all answers `supported:false` with **no** error: that is a normal
state, not a failure. A host that knows oMLX but cannot reach it — the engine
is not running, or is not answering — answers `supported:false` with the
sanitised reason. Each fetch is bounded (5 s by default), so a slow engine is
reported rather than waited on.

Every numeric field of the **stats** view is `omitempty`: a value the engine
did not report stays absent instead of becoming a zero, and for a counter a
reported zero and an absent value mean the same thing to a reader. The
**activity** rows are the exception: their numbers are per-request readings
rather than counters, so they are pointers — a reported reading is present in
the JSON even when it is zero, and an unreported one is absent, which lets a
consumer tell "the engine reported zero" from "the engine reported nothing".

The stats view carries the engine's **counters** (requests, prompt,
completion and cached tokens, cache efficiency), its **speeds** (the average
prefill and generation throughput it measured) and the models it lists as
active. It carries **no phase durations**: the engine's stats endpoint reports
none, and the durations on the engine's usage endpoint are scoped to a date
range rather than to the engine's life, so a day-scoped number would not
belong beside the lifetime counters. The per-request durations PAIR shows
come from the request's own `usage` block, not from here.

The counters are the engine's account of **all** the work it did, including
the traffic PAIR did not route. A consumer must show them beside PAIR's own
numbers and never add the two together: they count overlapping work.

## Lifecycle

```
NotInstalled --engine:install--> (HTTPS download + verify-if-pinned + user-mode run) --> Stopped
Stopped      --engine:start----> (adopt if already serving the port, else spawn) --> Running --health--> Running
Running      --engine:stop-----> (platform stop / bounded official stop CLI) --> Stopped
```

Detect uses the manifest's executable candidates (`runtime.cli` when explicitly
set in command mode, otherwise `detect`). Install is one-shot and
user-mode — an HTTPS download, verified against the manifest's `sha256`
when one is pinned (an unpinned fetch runs with a loud warning). Start
waits for the readiness probe, then runs a periodic health probe; an
unexpected exit is reported. The bundled Ollama manifest allows up to ten
minutes for startup because GPU discovery can exceed the previous 30-second
allowance on supported Windows systems. The deadline remains finite: if Ollama
never serves its readiness endpoint, engine-manager stops the owned process and
reports the failed start. Process-mode Stop preserves SIGTERM to the process
group on Unix (graceful, no SIGKILL escalation or exit timeout). On Windows it
terminates the owned job, closes its kill-on-close handle, and bounds the final
exit wait to five seconds. There is no PID-addressed tree kill.

Command-mode stop (including oMLX) gives the official stop CLI
`max(grace_s, 5s)` to return, then up to `grace_s` (default 5s) for shutdown.
It confirms three consecutive connection refusals. Only manifests opting into
`runtime.stop.wait_for_exit` (bundled oMLX) also require exit of the process
observed on the port before stop, when the host can resolve it. LM Studio stops
only its HTTP server; its persistent host need not exit for stop/restart.
See [MANIFEST.md](MANIFEST.md#command-mode-shutdown-confirmation). The state mutex is never
held across these waits; lifecycle operations remain serialized so an immediate
start cannot overtake stop. A timeout leaves the engine running, not falsely
stopped, and is returned to the caller.

### Windows process ownership

One shared kill-on-close job helper is used by downloads and all Windows
processes spawned by engine-manager:

| Launch | Job membership and lifetime |
| --- | --- |
| Process-mode engine server | Gated hidden-console launcher, server, and all descendants; no breakaway. Stop terminates the job; launcher exit also closes the job and kills leftovers. |
| Model download | Same launcher and full descendant job, preserving the existing bounded console-interrupt/retry/kill sequence. |
| Action CLIs, install/uninstall helpers, console-interrupt helper | One job per invocation, including launcher and descendants; no breakaway. Context cancellation terminates the job; completion closes it. Commands have a 15-minute safety ceiling in addition to caller deadlines, with one-second inherited-output drainage. |
| Command-mode start/stop CLIs (`lms server start/stop`, `omlx stop` where supported) | The actual CLI starts suspended and is assigned before its initial thread resumes. Its job owns **only the control CLI**; silent child breakaway deliberately preserves the command-mode contract that the vendor owns its daemon tree. These children are not reclaimed by job termination or by PID. The existing bounded official stop command and shutdown confirmation remain authoritative. |

Only command-mode lifecycle controls get that child-breakaway exception; normal
CLIs and install/uninstall helpers do not. All jobs and process handles remain
non-inheritable. The gated launcher inherits only its start event, which it
closes before launching the target. Assignment/resume failures terminate the
owned process and close the job; cancellation cannot resume an unassigned or
already-cancelled launch. No state mutex or job-handle mutex covers a process
wait. Existing lifecycle-operation serialization remains unchanged.

No `taskkill` calls remain. Legacy adopted Windows orphans have no job: reclaim
opens a query/terminate handle when identifying the listener and records its
creation time and image. That handle stays open through termination; immediately
before terminating, reclaim checks the creation time and image through the same
handle, and re-reads the TCP listener table to confirm it still owns the managed
port. Any failed check declines termination. The pinned handle prevents PID reuse
between checks. Reclaim terminates **that handle only**, then closes it exactly
once on every path. It does not enumerate or kill descendants for which ownership
cannot be proved. Foreign listeners and
vendor-managed daemon trees remain untouched.

Windows runtime behavior is untested here; cross-compilation and injected-job
unit tests do not establish runtime behavior on Windows.

### Adoption — start may attach to an engine it didn't launch

Before spawning, `engine:start` **probes the chosen port's readiness
endpoint**. If something already answers there — the engine's own desktop
app (e.g. the Ollama tray app on `11434`), or an instance left running from a
previous session — the service **adopts** that instance: it marks the engine
`running` without launching its own, rather than spawning a duplicate that
would only collide on the port. Consequences worth knowing:

- **An adopted engine has no child process the service owns**, so `engine:stop`
  (and `engine:restart`'s stop phase, and shutdown's cleanup) resolves the PID
  bound to the engine's port and terminates it **only when that process is
  running the very binary NVPAIR manages for the engine** — reclaiming an orphan
  a prior run left on our own managed port (e.g. an `ollama serve` on `11435`
  whose handle was lost after a crash). This is precise to the port, so a
  genuine third-party listener on a *different* port (Ollama's own desktop app
  on `11434` while NVPAIR manages `11435`) is never touched. A listener whose
  image is **not** our managed binary is declined with an actionable error
  naming the offending PID and image path — the user / desktop app owns that
  process, and NVPAIR won't terminate it out from under them.
- **`engine:stop` may return an error while still saving OFF.** When stop
  declines a foreign listener it returns an actionable error, but the user's
  OFF choice is persisted anyway — UI layers should treat the saved desired
  state as authoritative (the engine will not restore on restart) and surface
  the error as guidance, not as proof the OFF intent was lost. The same applies
  to cluster `POST /v1/engines/stop`, which may answer HTTP 500 even though OFF
  was recorded.
- **`engine:set-port` on a running adopted process-mode engine is refused**
  (returns an error, persists nothing); an adopted command-mode engine may move
  only with an official stop command. Moving a process-mode engine would mean
  killing the old listener and spawning a new one; since NVPAIR can't kill what
  it didn't start, it errors rather than leaving a duplicate serving the new port
  while the original keeps serving the old one. Stop the engine in its own app
  first, then set the port.
- **`engine:install` short-circuits the same way.** `detect` honors existing
  system installs (Ollama's detect paths include `/Applications/Ollama.app`,
  `%LOCALAPPDATA%\Programs\Ollama`, etc.), so "installing" an engine that's
  already present downloads nothing and reports `installed: true` — and a
  following `start:true` then adopts the running instance.
- **Liveness reconciliation uses the same probe.** A fixed-port engine found
  already serving is reported `running: true` even though NVPAIR never started it.

To get a **NVPAIR-owned, stoppable** instance, start it on a port nothing is
already serving — the probe misses, so the service spawns and owns the child
(tracked in `st.proc`), and a later `engine:stop` / `engine:restart` actually
terminates it. `engine:set-port` to a free port does exactly this; quitting the
external app first and re-starting on its usual port works too. Auto-assigned
ports (manifest `runtime.port: 0`) never adopt — there's no fixed address to
probe — so they always spawn an owned process.

## Remote engine management

When the parent passes `--control-port`, engine-manager serves the **`ec`
surface** — a cluster-scoped remote-control endpoint over **pin-based mutual
TLS** (`nvpair-shared/clustertrust`, the same identity + per-peer pins
`nvpair-cluster-manager` mints). It presents this node's cluster leaf, requires a
client cert, and rejects any caller that isn't a byte-for-byte pinned cluster
peer with a `403`. It differs from `em` (`--http-port`) only in what it permits:
`ec` performs privileged operations, while `em` is a read-only inventory. Both are
locked to pinned cluster peers on the LAN — a node's model list tells a caller
which models that machine holds, which is cluster data like any other. `em` also
keeps a plaintext personality on loopback, because this node's own scanner reads
its own inventory that way and must be able to while unclustered.

Membership is evaluated **live**, per handshake and per request, from
`--cluster-dir`. While this node is not a cluster member it presents no leaf, so
every handshake is refused and nothing privileged is reachable; the moment it
becomes a member the same listener serves pinned peers. The listener is therefore
bound for the life of the process rather than only when clustered at startup — a
node joins and leaves a cluster while engine-manager runs, and a surface chosen
at bind time would stay dark until the process was restarted.

Endpoints (all under `/v1`):

| Route | Shape | Purpose |
|---|---|---|
| `GET /v1/engines` | JSON | remote `engine:get-installed` |
| `POST /v1/engines/install` | NDJSON stream | remote install (+ optional start) with live progress |
| `POST /v1/tools/install` | NDJSON stream | `{ opId, tool }` → terminal `{ opId, op: "install-tool", result: { tool, installed: true } }` |
| `POST /v1/models/pull` | NDJSON stream | `{ engine, model?, params?, opId? }` remote pull with model-attributed progress |
| `POST /v1/models/cancel-pull` | JSON | `{ engine, model, opId }` → `{ accepted: bool }`, without waiting for transfer stop |
| `POST /v1/engines/start` | JSON | remote start → `EngineStatus` |
| `POST /v1/engines/stop` | JSON | remote stop → `EngineStatus` |
| `POST /v1/app-update` | JSON | `{ requestId, version }` → `{ accepted, reason? }` |

The streaming routes emit zero or more `{"type":"progress",...}` frames followed
by exactly one terminal `{"type":"result",...}` or `{"type":"error",...}` frame.
The initiating node's engine-manager consumes that stream, relays each progress
frame up as `engine:remote-progress`, and settles the originating
`engine:remote-*` request on the terminal frame — so a UI gets one synchronous
response plus a live progress feed keyed by `opId`.

Error frames carry `message` and an optional integer `code`, omitted when no
typed code is available. For example, a missing Homebrew install emits
`{"type":"error","op":"install-tool","code":-32010,"message":"Homebrew was not found",...}`.
`engine:remote-install-tool` preserves that code and the exact message in its
JSON-RPC error. Codeless errors continue to map to `-32000`. The tool route
requires POST (otherwise `405`, `Allow: POST`); malformed JSON or an empty or
missing `tool` returns `400`. An unknown tool produces a codeless NDJSON error
frame, so the remote JSON-RPC caller receives `-32000`.

The broker wires both directions: it passes `--control-port`/`--cluster-dir`,
registers `ec` with the discovery daemon whenever a cluster dir is configured, and
relays engine-manager's `discovery:subscribe{services:[ec]}` into the relay
directory so the peer directory stays current. It does **not** restart
engine-manager on `cluster:identity-changed` — the surface follows membership on
its own.

### App update requests

`POST /v1/app-update` asks a paired node to update the app there. It takes
exactly `requestId` (32 lowercase hex characters) and `version` (`X.Y.Z`), at
most 4 KiB, each key once, and nothing that says where to download from. The
caller is named only by its pinned certificate. A bad body is `400` and another
method `405`. A caller that is no longer pinned when the node has decided gets
`403`.

engine-manager puts the question to its broker (`engine:settings-request` with
method `update-app`) and waits at most 25 s; the broker waits 20 s for the app.
The answer is `{ "accepted": true }` or `{ "accepted": false, "reason" }`, where
`reason` is `disabled`, `already-current`, `not-latest`, `undone-before`,
`updating`, `unsupported`, `check-failed` or `unavailable`. A node that has no
current membership for the caller, though it still pins it, answers `disabled`
whatever was decided. `503` means there is no answer yet: the broker was lost or
too slow, or 4 update requests are already waiting. Ask again with the same
`requestId`. Waiting update requests don't count against the limit on ordinary
settings requests.

`engine:remote-update-app` sends that request to a verified pinned peer and opens
no connection to any other. It follows no redirect, takes at most 35 s including
finding the peer (30 s without response headers) and reads at most 4 KiB. A peer
without the route (`404`) is `unsupported`. Other failures are JSON-RPC errors,
not answers, with one of these messages: `update unavailable: device is offline
or not paired`, or `update request failed:` followed by `no answer from the
device`, `the device is busy, try again` or `unexpected response`.

`engine:get-activity` reports `busy` while engine-manager installs or uninstalls
an engine, installs a tool, downloads or deletes a model, or saves load options,
for itself or for a peer, and while an engine or tool install, model download or
delete, or engine settings or load options change that it sent to a peer is
outstanding. It does not count engine settings changes applied on this node; the
broker counts those in `app:get-update-gate`.

## Model download cancellation

Pulls are attributed by both model and operation ID, locally and remotely.
The pull accepts an optional caller-generated `opId`; cancel requires that exact
ID plus engine and model. A stale ID cannot cancel a replacement. Concurrent
different models are independent for engine-managed caches; a duplicate model
in flight is refused. llama.cpp cache mutations are conservatively serialized
by rejecting concurrent mutations, not by queuing them. No PAIR download queue
is introduced.

Cancel returns once accepted, **not** once stopped. Clients keep **Canceling**
until the original pull reports `cancelled`, `done`, `interrupted`, or `error`. A successful
cancelled pull returns `{"status":"cancelled"}` and emits `stage:"cancelled"`.
Errors or an inactive/unknown operation on a retry are not cancellation
confirmations; clients retain Canceling until the original terminal update.
Callbacks and worker calls run
outside the tracking lock. Remote pull streams filter by operation ID, and
the initiating manager publishes authoritative terminal state even if a lossy
progress subscription dropped its last frame.

- **Ollama:** progress comes from `/api/pull`; cancellation closes this pull's
  streaming request. Other clients sharing a blob may continue their own pull.
  Ollama retains partial blobs to resume on the next pull and prunes them itself.
- **LM Studio:** `lms get` percentage redraws are parsed live. An interrupt is
  followed by declining its background-download prompt. Only the CLI's
  “Download canceled.” acknowledgement **and process exit** confirm cancellation.
  Failure to obtain that acknowledgement reports an error, not a stopped transfer.
  Existing `lms get` retries resume engine-managed partials when supported; PAIR
  neither removes nor promises indefinite retention of LM Studio's partial files.
  This follows [the CLI cancellation flow](https://github.com/lmstudio-ai/lms/blob/43d4b2680e3cf679ad19753fcc7af0cb0e4a12a2/src/handleDownloadWithProgressBar.ts);
  the daemon's storage lifecycle remains the engine's responsibility.
- **oMLX:** the bundled macOS arm64 manifest has no `pull_model` action, so PAIR
  exposes no download/Cancel button. [oMLX v0.8.4 admin tasks](https://github.com/jundot/omlx/blob/v0.8.4/omlx/admin/hf_downloader.py)
  support progress and cancellation in its separate admin interface, but mark a
  task cancelled before its worker has stopped writing. That is not a confirmed
  stop contract PAIR can use. oMLX itself cleans incomplete staging files on
  cancellation while retaining completed files for retry. No admin-task/session
  integration is added here.

- **llama.cpp:** PAIR streams and verifies the download itself, and removes only
  its exclusive operation-owned temp file before reporting cancellation. A
  cleanup failure reports an error. See the [owned-cache contract](LLAMACPP.md#go-model-hub-and-owned-cache).

**PAIR never inspects or deletes shared engine cache files when cancelling.**
Ollama/LM Studio partial data is left for the engine to manage; the desktop briefly says “Partial data is kept so
the download can resume.” This intentionally diverges from
NVIDIA/Personal-AI-Router#111's snapshot/stillness cleanup: a shared engine cache
does not establish file ownership, even when a partial appears during our pull.

Timeouts increase outward and are defined once per layer: remote cancel
acceptance `pullCancelAcceptTimeout` (5 s), broker
`engineCancelRelayTimeout` (10 s), desktop/TUI cancel envelope (15 s).
These do not wait for engine stop. Transfer execution uses
`defaultEngineActionTimeout` (30 min); LM Studio stop uses interrupt/retry/reap
graces of 15/5/10 s, a 1 s inherited-stdio wait and bounded platform signal helpers.
Its prompt write is bounded at 1 s. A remote initiator adds
`remotePullReturnMargin` (50 s) for peer shutdown; broker
`enginePullRelayTimeout` is 31 min and desktop/TUI pull envelopes are 32 min.
A cancelled or superseded operation's late progress, reply or notice timer
cannot overwrite a newer row.

### Download shutdown bound

Both stdin EOF in `Manager.Run` and `engine:prepare-shutdown` close the
download-registration gate, cancel every active transfer, and join their stop
sequences concurrently with engine `StopAll` (not serially afterward).
A shutdown also accelerates a cancellation already waiting on LM Studio's
ordinary 15/5/10 s graces. Ollama's in-flight HTTP request is cancelled and joined.

LM Studio download CLIs already start in their own Unix process group; shutdown
sends SIGTERM to that group, waits up to 500 ms, then always SIGKILLs the group,
even if the launcher has exited. Linux observes exit with `waitid(WEXITED |
WNOWAIT)`; macOS uses kqueue `EVFILT_PROC/NOTE_EXIT`. Neither reaps the launcher:
the live launcher or its unreaped zombie anchors its PID and process-group ID
until the final SIGKILL. Only then does `cmd.Wait` reap it, followed by bounded
signal-0 verification of group disappearance (`ESRCH`). No further terminating
or interrupt signal is sent after that final attempt, including when shutdown
interrupts cancellation.
Normal completion also kills leftover helpers of the finished download before
reaping. The existing direct `golang.org/x/sys` dependency supplies both Unix
exit notifications and Windows job objects.
Windows retains the private-console launcher and bounded interrupt helper, but
assigns the launcher to a kill-on-close job before allowing it to spawn the CLI;
forced cleanup terminates the entire job, not a PID-based tree.
User cancellation uses the same group/job cleanup before reporting its terminal
result. Cleanup confirms Unix group disappearance or zero active job processes
and launcher exit; survivors produce an error (also logged on shutdown).
Signal/kill helpers each get at most 500 ms, and group/job verification shares
the final 2 s reap deadline: at most 3.5 s per CLI shutdown sequence.
Inherited-stdio waiting is capped at 1 s. The aggregate download join is 4 s,
regardless of transfer count. Joins abandon only after the fixed deadline;
shared engine cache data is never inspected or removed. llama.cpp removes only
its own transfer temp file.

The outward budgets are download stop sequence **3.5 s < aggregate join 4 s <
broker prepare-shutdown 5 s < engine-manager worker EOF grace 6 s** (see
`nvpair-ui-broker/stopwait.go`). Engine stopping runs alongside download
stopping, preserving the existing 6 s worker allowance, 10 s broker teardown
and 15 s desktop/TUI parent allowance. Shutdown emits `interrupted`, never
claims a pending cancel succeeded.

### Interrupted downloads

The broker owns relayed download lifetimes and tags each operation internally
with its worker instance (broker epoch plus launch counter). Worker exit or
replacement publishes `stage:"interrupted"` through the usual local/remote
progress notification, with `instanceId` identifying the retired owner.
The old worker's notifications are fenced from its replacement. Engine-manager
shutdown also reports interruption, even if cancellation was pending.
A peer stream lost before its terminal result is interrupted, not cancelled;
removing a peer from verified discovery cancels the initiating stream and emits
the same terminal state. A peer's explicit engine error remains an error.

Desktop and TUI additionally invalidate in-flight operation IDs on broker epoch
change, engine-manager restart/PID replacement in `workers:update`, and verified
peer loss. They display “Download interrupted — retry to resume” and allow retry.
This does not claim a cancellation succeeded or that engine-managed partials
are retained indefinitely. Late interruption, progress, completion and notice
expiry cannot overwrite a newer operation ID.

## CLI flags

| Flag | Default | Description |
|---|---|---|
| `--ipc <path>` | _(stdio)_ | IPC endpoint: Unix socket or Windows named pipe |
| `--http-port <port>` | `0` (off) | Serve the plain LAN model-list surface (`GET /v1/models`, the `em` service) on this port, together with the engine-native paths (`GET /v1/engine-stats`, `GET /v1/engine-activity`); the broker passes `:14322` |
| `--control-port <port>` | `0` (off) | Serve the cluster-scoped mTLS remote-control surface (the `ec` service) on this port; callers are admitted only while this node is a cluster member. The broker passes `:14323` |
| `--reserved-port <port>` | `0` (off) | Refuse local or remote engine starts and persisted port changes on a parent-owned proxy alias; the broker configures this from `OLLAMA_HOST` |
| `--cluster-dir <dir>` | _(none)_ | Cluster identity/pin directory; gates the `ec` surface on and supplies the leaf/pins used to serve it and to dial peers |
| `--loaded-poll-interval <sec>` | `5` | Seconds between loaded-model polls that drive `engine:models-changed`; `0` disables the watcher |
| `--log-level <level>` | _(env `NVPAIR_LOG_LEVEL` or `info`)_ | `debug` \| `info` \| `warn` \| `error` |
| `--version` | | Print version and exit |
| `--list-engines` | | Print engine availability as JSON and exit; only `--log-level` may accompany it |
| `--resolve <engine>` | | Print executable path and runtime environment as JSON and exit; only `--log-level` may accompany it |

Logs go to **stderr** via the shared `nvpair-shared/applog` format; stdout is
reserved for JSON-RPC frames in stdio mode (or the JSON result in one-shot mode).

## Logging & errors

Each managed engine's stdout/stderr is captured into a bounded ring
(queryable via `engine:logs`). Operational failures (install/start/health)
are recorded and surfaced as `errors:report` / `errors:clear`
notifications using the `nvpair-shared/errors` wire shape. The broker
(`nvpair-ui-broker`) forwards them to the `nvpair-errors` registry.
IDs generally follow `engine-manager:<class>:<engine>`. Sticky recovery reports:

| ID | Meaning |
|---|---|
| `engine-manager:repair-completed:<engine>` | An engine block cleared after the computer restarted; PAIR left the engine off. |
| `engine-manager:complete-repairs-failed` | Startup could not complete one or more pending repairs. |
| `engine-manager:folder-private-failed` | Startup could not make PAIR's data or engine folders private. |
| `engine-manager:intent-damaged` | The saved engine ON/OFF choices file was proven damaged. |

## Security posture

Runs **user mode only** — no admin/sudo at runtime (privilege escalation
is reserved for NVPAIR's own install time). It has two optional LAN listeners, and
**both are pin-based cluster mutual TLS with a live membership check** — every
caller is authorized against a per-peer pin, a non-member is refused with a `403`,
and while this node belongs to no cluster it presents no leaf so no handshake
completes:

- **`--http-port`** — the model-list surface (`em`, `GET /v1/models` and the
  engine-native path `GET /v1/engine-stats`; the broker passes `:14322`). A
  node's model inventory is cluster data, so LAN callers must be pinned peers.
  This port additionally serves **plaintext on loopback only**, which is how
  this node's own scanner enriches its own card — including when the node
  belongs to no cluster, so a standalone machine still shows its own models.
  The engine's live rows (`GET /v1/engine-activity`) are served over that
  loopback plaintext only, never to a peer.
- **`--control-port`** — the remote-control surface (`ec`, the `engine:remote-*`
  targets; the broker passes `:14323`). mTLS only, no plaintext personality, since
  every route performs a privileged operation.

Unlike the rest of NVPAIR, engine-manager therefore **does terminate inter-node
mTLS itself** (and dials peers' `ec` surfaces with the same pinned identity),
matching how `nvpair-errors` and `nvpair-workload-manager` handle their own
cluster traffic. Managed engines bind **loopback by default**, but a manifest's
`runtime.bind` may open an inference engine to the LAN — Ollama ships
`0.0.0.0` to serve the cluster — overridable per call via
`engine:start {bind}`; readiness/health probes always target loopback.
Downloads are **HTTPS-only** (plain `http` only from loopback) and verified
against the manifest's `sha256` when one is pinned; an unpinned fetch runs
with a loud warning.

## Cross-platform

Engine-manager builds for Windows, Linux, and macOS × amd64/arm64. Build
support does not imply support for engine changes; see
[Engine coordination and recovery](#engine-coordination-and-recovery) for the
supported platforms and filesystems.

## Shutdown

Shuts down on stdin EOF (parent closed the pipe), `SIGINT`/`SIGTERM`, or a
`shutdown` JSON-RPC request — stopping any running engines first so none
are orphaned.
