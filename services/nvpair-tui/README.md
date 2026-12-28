<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# nvpair-tui

A terminal UI for running and supervising the NVPAIR fleet on a **headless
machine over SSH**, where the bundled graphical UI cannot run. That is its
purpose: it is an operations tool for hosts without a desktop, not a replacement
for the graphical UI, and it does not cover every operation the desktop does.

In dashboard mode it spawns and owns its own `nvpair-ui-broker` child over stdio;
the broker in turn supervises the worker subprocesses, so `nvpair-tui` drives one
host on its own. The separate `engine` subcommand runs an engine CLI without
starting the dashboard, broker, or worker fleet.

This file is the component reference. For task-oriented usage instructions, see
[Using the PAIR terminal interface](../../docs/terminal-interface.mdx).

## Download progress and cancellation

The Engines tab displays each local or verified peer download by model and
operation ID. `c` targets the newest cancellable download on the selected
engine/node; after it finishes, `c` can target the preceding download.
The row stays **canceling** after acceptance and through late byte progress;
only the transfer's terminal update confirms stop. A transport error allows a
retry without claiming success. Broker epoch changes, engine-manager restart or
PID replacement, peer stream loss, and loss from verified inventory retire the
old operation IDs as interrupted: “Download interrupted — retry to resume”.
Late old updates cannot retire a replacement. For Ollama and LM Studio, confirmed cancellation says partial data is kept
so the download can resume; PAIR removes no shared engine-cache files.
llama.cpp instead cleans up only its own identity-matched transfer temporary
file and does not promise resume. Ollama, LM Studio and llama.cpp have adapters; oMLX's supported manifest has no pull action.
Pulls wait up to 32 min and cancel acceptance 15 s, outside the broker's 31 min
and 10 s bounds respectively. See the
[engine-manager lifecycle](../nvpair-engine-manager/README.md#model-download-cancellation).

## What it does

`nvpair-tui` is a JSON-RPC 2.0 client of `nvpair-ui-broker` (newline-delimited
JSON over the broker's stdin/stdout). It launches the broker, consumes its
notification stream, and renders a tabbed, keyboard-driven dashboard built
with [Bubble Tea](https://github.com/charmbracelet/bubbletea).

Tabs:

| Tab | Purpose |
| --- | --- |
| **Overview** | Broker version/uptime (`ping`) and all thirteen workers from `workers:get-status` + full `workers:update` snapshots: state, attempts, last error. `R` restarts the selected worker after confirmation. |
| **Errors** | The service-error datastore (`errors:get-initial` + live `errors:update`); `c` clears the selected entry. |
| **Nodes** | mDNS-discovered Ollama nodes (`discovery:subscribe` / `discovery:nodes-changed`). |
| **Proxies** | Ollama, LM Studio and oMLX reverse proxies: status, cache-affinity selection rate, discovered upstreams, select a node (`enter`/`a`), set the listen port (`p`). |
| **Workloads** | Live cluster workloads (`workloads:subscribe` / `workloads:upsert` / `workloads:remove`), with separate origin and destination columns. |
| **Engines** | Local and paired-peer engines (`n` selects target): local install (`i`, then `s` to start), peer install and start (`i`), start (`s`), stop (`x`), models (`m`), pull (`p`), confirmed model delete (`d`), cancel newest active pull on the selected engine (`c`). Local-only: restart (`r`), confirmed uninstall (`u`), refresh bundle inspection (`U`), engine server port (`e`). Capability-gated keys appear only when supported. |
| **Cluster** | Pairing + membership: invite by address (`i`, shows the six-digit PIN — the first invite auto-founds a cluster of one), accept (`a`) / decline (`d`) an inbound invite, confirm member removal (`r`) or leave (`L`). |
| **Manual** | User-added nodes: add by address (`a`), confirm removal (`r`). |
| **Settings** | The node-settings store (force-ports, cluster auto-sync, cluster id/name). |
| **Logs** | The broker's (and workers') stderr, with live log-level control (`d`/`i`/`w`/`e`). |

Worker snapshots are refreshed on broker epoch recovery, independently of the
Errors tab. The broker owns probe/retry policy; the TUI only renders its registry
and relays `workers:restart {name}`. States are `running`, `degraded`,
`restarting`, `exhausted`, and `missing`. Engine-manager and the four proxies
never auto-restart on a hang; use `R` if manual recovery is needed. Confirmation
warns that engines may remain running or stop and inference may be interrupted.
Restart initiation is not completed recovery; follow subsequent worker updates.
See [broker supervision](../nvpair-ui-broker/README.md#supervision--recovery).

The Nodes status column labels unverified PAIR previews **Not in your cluster**
and explicit bare engines **Engine only — added by address**. A missing
verification state is unverified; a public claim alone is not a connected peer.
Local/verified peers retain their existing connected/cluster status.

Invitations started from the Cluster, Nodes and Manual tabs show their PIN only
while `cluster:invite-node` reports the invitation `pending`; a `failed`,
`canceled` or `expired` result is reported as that outcome, never as sent. Each
tab tracks its own invitation by `inviteId`. When the existing
`cluster:invite-canceled`, `-declined`, `-expired` or `-failed` notification
names that invitation, the tab replaces its PIN status with the outcome, also
when the notification arrives before the invite result; events for other
invitations, including an older one after a newer invite, leave it alone. The
Cluster tab dismisses an inbound accept prompt (and its PIN entry) the same way.
Accept and decline succeed only when `cluster:respond-to-invite` reports
`paired` or `declined`, respectively. A `pending` response keeps the same
invite open and clears the submitted PIN. When `attemptsRemaining` is present,
the prompt reports that the PIN was incorrect and shows the reported count.
Press `a` again to enter a PIN; the TUI never resubmits it automatically. Input
that is not six ASCII digits is rejected locally without changing the invite
or consuming an attempt. Both
`failed/pin-attempts-exhausted` and `failed/incorrect-pin` close the prompt.

Each tab's latest local action owns its status. Starting a newer action retires
a previous PIN and prevents delayed results from taking over the status. While
an invite request is awaiting its result, the tab keeps a bounded record of
early terminal events. If that record overflows and the result cannot be
safely matched, the tab reports failure instead of showing a PIN. A pending
result without a usable invitation ID and PIN also shows no PIN. The Manual tab
saves a PAIR address before inviting and starts the invitation only if that
save is still the current action.

The Cluster tab shows an inbound invitation prompt on a separate row from the
status. Arrival or replacement leaves the current local action, its result,
and any displayed outbound PIN alone. A replacement clears the previous PIN
entry and requires a fresh press of `a` before entering the new PIN. Only one
invite response can be in flight; a delayed response cannot restore a replaced
or ended prompt or change another invite's input. A matching inbound end
dismisses its prompt and clears its input without replacing an unrelated
action's status. Returning to the Cluster tab refreshes a known pending
invite with `cluster:invite-status` when no response for it is in flight.
The TUI does not poll or query when it has no pending invitation to refresh.

## Keys

- `tab` / `shift+tab` (or `→` / `←`, `l` / `h`) — switch tabs
- `R` on Overview — confirm a worker restart; `y` sends it, `n`/`esc`/`enter`
  cancel. Global navigation/quit keys are captured while the prompt is open.
- `?` — toggle full help
- `q` / `ctrl+c` — quit (the broker is shut down cleanly on exit)
- Per-tab keys appear in the footer; while editing a field (port, PIN,
  address, setting) all keys go to the field until you press `enter` or
  `esc`.

## Engine operations and workload attribution

Install progress shows the current stage alone when no percentage is measured
(for example verification or a disk-image copy), real download percentages when
available, and the failure reason rather than a negative percentage.

Engine-manager owns support policy. The TUI decodes all seven
[`EngineStatus.capabilities`](../nvpair-engine-manager/README.md#effective-capabilities)
flags from the target host; missing flags are false. Install, uninstall, pull,
delete and port editing require their reported capability. Start/stop are
available locally and remotely; restart, uninstall and persistent port editing
are local-only. Bundle inspection is local-only and independent of install
capabilities. oMLX supports
listing but never pull/delete, and its server port is not editable.

`n` cycles This node, trusted discovered peers, and cluster members with a host
UUID. Peer status uses `engine:remote-get-installed {node:<hostUuid>}`, refreshed
on selection and after remote actions. Transport/trust errors remain visible.
Changing targets clears pending model-list state; late replies from the previous
target cannot replace the current inventory or leave it loading.
Local `i` sends `engine:install {engine}` without `start`; press `s` after
installation to start it. Peer `i` installs and starts (`start:true`).
Only the existing `engine:remote-start`, `engine:remote-stop`,
`engine:remote-install` (`start:true`), `engine:remote-pull-model` and
`engine:remote-delete-model` methods perform peer mutations.

The selected engine shows its reported recovery block reason. Install (`i`)
requires the reported capability and is disabled for blocked engines unless the
recovery action is **Reinstall**. On **This node**, `R` confirms **Repair** when
available and `Z` confirms **Reset on/off choices** only when the saved choices
file is proven damaged. Press `y` to proceed or `n`/`esc`/`enter` to cancel.
Neither action starts or stops an engine. A failed local Stop refreshes the
selected engine's reported status without replacing the original error text.
See [Engine coordination and recovery](../nvpair-engine-manager/README.md#engine-coordination-and-recovery).

`m` toggles model inventory and moves table navigation to models. Local facts
come from `engine:models` and `engine:models-changed`; peer facts come from
cached discovery `modelsByEngine` / `loadedByEngine`, not a direct peer model
query. Loaded models are marked. An absent engine key shows
**Model list unavailable (engine stopped or unsupported)**; a present empty
list shows **No models**. Pull/delete replies trigger inventory refresh;
discovery may still lag the peer.

`d` confirms the frozen node/engine/model, adding an inference-interruption
warning when `delete_restarts_engine` is true. Local delete uses `engine:action`
with `delete_model`; peer delete uses `engine:remote-delete-model`. A deletion
followed by a failed engine restart is shown as **deleted, restart failed**.

For the selected local engine, the Engines tab adds a note for each reported
server or proxy port that differs from the configured port. It shows the running
and saved ports without inferring a cause or promising a retry. Matching
or unknown effective ports and stopped servers show no note; no runtime port is
offered for saving. The server-port editor uses the configured value, or starts
empty if its settings snapshot has not arrived; it never suggests a runtime port.
Settings pushes are accepted only for the local host UUID; peer snapshots never
replace local notes or prefill the local port editor.
Peer engine status has only a single port, so these notes are local-only in the
TUI; the desktop's paired-device settings panels receive both ports.

`e` accepts an integer server port from 1–65535, then confirms a possible running
engine restart before `engine:set-port`. It does not change the proxy port.
On **This node**, the Engines tab subscribes before requesting
`broker:inspect-engine-updates {}` on entry. After a successful subscription,
press `U` to refresh or retry unavailable inspection. If the subscription
itself failed, leave and reopen **Engines** to retry it. **Last checked** reports
the broker’s four engine states, reasons and any reviewed version labels.
The **recorded** build label describes installation evidence, not verified
executable bytes. Inspection is a point-in-time observation, not a vendor
release check.
The tab consumes full snapshot pushes and rechecks when a source becomes
ready or an active local view recovers in a new broker epoch. It does not poll
or inspect peers. Changes outside PAIR may require an explicit refresh.

The inspection key never runs lifecycle operations, including for llama.cpp.
It has no apply action; for guidance-only or vendor-managed engines, follow
vendor instructions. Manual install and confirmed uninstall are separate.
The engine list reports llama.cpp lifecycle state with a note: its macOS arm64
build is not notarized, like PAIR itself.
The Proxies view includes the dedicated llama.cpp worker on default port 1237,
and Overview includes it in the 13-worker registry.

### llama.cpp model hub

On a supported local engine, `m` lists the installed PAIR cache even while
stopped. `b` switches between installed models and the Go-owned catalog, sorted
by publisher/model ID; `/` searches (up to 100 characters, 50 results). `p`
downloads the selected catalog model, or prompts for an ID outside the catalog.
Existing progress and `c` cancellation apply; service errors remain visible.
`d` deletes a PAIR-owned model only while llama.cpp is stopped; unmanaged files
are marked and cannot be deleted.

In the installed list, `a` chooses a startup model; `0` chooses **No model
(router mode)**. Both read the current settings, preview the cache-relative
`--model` change and confirm before Apply, warning when a restart is required.
The model name is its catalog ID, never the inherited launch descriptor.
PAIR downloads llama.cpp and models at runtime, not as bundled software.
Only macOS arm64 and single-file Q4_K_M GGUF catalog downloads are supported.

On verified peers, `m` lists installed llama.cpp cache files from discovery's
`downloadedByEngine`, including catalog IDs/file names, sizes and ownership.
The additive `downloadErrorsByEngine.llamacpp: "cache_unavailable"` diagnostic
shows “Couldn't read llama.cpp's downloaded models” in llama.cpp's installed
models pane only; other engines' served models and liveness are unchanged.
A successful cache read clears the diagnostic.
Unverified previews receive no cache inventory. `d` deletes PAIR-owned files
through the existing authenticated remote method; running llama.cpp must be
stopped first and its refusal reason remains visible. Catalog downloads and
cancellation retain the existing remote methods. The startup picker remains local;
no local inventory is substituted for a peer.
The existing unreleased TUI 1.4.0 minor bump already covers these additive
features relative to v0.9.0's TUI 1.3.0.

All destructive confirmations (including `u`, cluster remove/leave and manual
remove) use the shared default-cancel prompt: only `y` dispatches; `n`, Esc and
Enter cancel. Navigation/quit stay captured and target details are frozen. A
cluster identity change cancels a pending leave rather than leaving the new
cluster.

RPC call budgets are 31 minutes for install and pull; 11 minutes for start,
stop, restart, set-port, uninstall and model delete; 7 seconds for bundle
inspection and its view-entry subscription; 35 seconds otherwise. Remote
operations wait for the RPC reply, not progress events, to complete. A client
deadline is not proof the engine operation was cancelled on the serving node.

Workloads decode `originatedFrom` and `scheduledOn`; **DESTINATION** follows
**ORIGIN**. Labels resolve friendly names from identity/discovery/membership,
fall back to an eight-character UUID prefix for unknown or departed nodes, and
show `—` for absent identifiers. Later upserts replace the destination (including
failover); assignment alone does not prove completed inference.

The TUI cannot submit inference, inspect/uninstall/change engine ports remotely,
or pull/delete oMLX models. Use an inference client against a proxy and perform
local-only engine operations on the owning host.

## Running

`nvpair-tui` resolves `nvpair-ui-broker` next to its own executable (the
installed `bin/` layout). Override with `--broker-path`:

```sh
nvpair-tui                                   # broker is a sibling binary
nvpair-tui --broker-path /opt/nvpair/bin/nvpair-ui-broker
nvpair-tui --log-level debug                 # own logging (to stderr)
nvpair-tui --version
```

Logging goes to stderr (the broker's logs are shown inside the **Logs**
tab, not on the terminal), so it never corrupts the full-screen UI.

## Managed engine CLIs

The installed `nvpair` wrapper forwards to this executable. Use `nvpair-tui`
by its full path instead if the wrapper is absent or outside PATH. Headless/source
builds and standalone service installers provide no wrapper; packaged desktop
startup is best-effort, and macOS skips it when `/usr/local/bin` is unwritable.
See [wrapper availability](../../docs/terminal-interface.mdx#nvpair-and-nvpair-tui-commands)
and the [engine full-path fallback](../../docs/getting-started.mdx#if-nvpair-is-not-on-path):

```sh
nvpair engine                         # ENGINE, NAME, INSTALLED, SUPPORTED table
nvpair engine ollama --version
nvpair engine ollama list
nvpair engine lmstudio --help
nvpair-tui engine omlx --help
```

`nvpair engine` also prints `nvpair engine <engine> [args...]`. Engine names,
installation status, and platform support come solely from the sibling
`nvpair-engine-manager --list-engines`. With an engine name, this command uses
that sibling's `--resolve <engine>` JSON result, then runs the resolved executable.
It never searches PATH or guesses vendor locations. Sibling discovery uses the
running executable's directory, not the wrapper's directory or the current
working directory, matching broker discovery.

Every argument after the engine name is passed untouched, including `--version`,
`-h`, `--`, and quoted spaces; these are not TUI flags. The engine inherits stdin,
stdout, stderr, the working directory, and the full current environment overlaid
with the resolver's additions. For example, engine-manager supplies the effective
engine endpoint in `OLLAMA_HOST` and required library paths, rather than targeting
the PAIR proxy. This does not change the calling shell's environment or PATH.

On Unix the engine replaces this process, owning its signals and exit status.
On Windows it runs in the same console with inherited stdio; Ctrl-C reaches the
engine directly, the waiting parent stays alive, and the engine's exit code is
returned. Resolver or launch failures print one `nvpair: <message>` stderr line
and exit 2 (including unavailable engines or external services without a local
executable). Windows console/Ctrl-C behavior is statically checked but remains
runtime-untested on the macOS verification host; these semantics are not release
certification.

Unlike dashboard mode, this dispatch can run alongside the desktop app: it only
invokes engine-manager's read-only one-shot resolver and the chosen CLI, without
starting a broker, workers, or the TUI or writing PAIR settings. The engine CLI
itself can still perform whatever operations you request, including mutations;
this is not a sandbox or a lifecycle operation through the broker.

## Architecture

```
nvpair-tui (this process)
├── enginecmd*.go      early engine CLI dispatch (no dashboard or broker)
├── supervisor.go      spawn/own nvpair-ui-broker over stdio, graceful teardown
├── rpc/               JSON-RPC 2.0 codec + id-matching client
└── ui/                Bubble Tea root model + one file per tab
        │ stdio (newline-delimited JSON-RPC 2.0)
        ▼
   nvpair-ui-broker ──► nvpair-node-scanner, ollama-proxy, nvpair-errors, ... (workers)
```

The supervisor sends `shutdown` and closes the broker's stdin on exit; the
broker tears its own workers down using bounded escalation. This shutdown path
is not proof of orphan-free engine teardown: engine-manager is deliberately
ineligible for automatic hang restart. Cross-process hang tests are Unix-only;
Windows hang behavior remains unproven.

## Build & test

Built by the repo's top-level `build.bat` / `build.sh` (stamped via
`-X main.Version` from `versions.json`) and staged in `build/bin/` alongside the
other binaries. Standalone:

```sh
cd nvpair-tui
go build ./...
go test ./...
```

Cache-affinity diagnostics count completed inference POST requests observed while the
TUI is subscribed, including failed requests. The denominator excludes model lists,
embeddings and notifications without an explicit `cache_affinity` boolean. The
rate describes router affinity selections, not confirmed engine KV-cache hits.
