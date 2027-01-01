<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# NVIDIA Personal AI Router (PAIR)

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Security Policy](https://img.shields.io/badge/security-policy-green.svg)](SECURITY.md)

NVIDIA Personal AI Router (PAIR) is a local inference router for a group of
compatible computers on the same network. It discovers participating nodes,
manages supported inference engines, and presents Ollama-compatible and
OpenAI-compatible proxy endpoints to applications and agents. Independent
requests can be routed to eligible nodes according to engine availability,
model availability, and current workload.

PAIR is useful for concurrent local workloads such as multi-agent applications.
Prompts and responses are intended to remain on the local network when every
configured client, model source, engine, and node is local.

> PAIR routes each independent request to one node. It does **not** pool GPU
> memory, combine GPUs into a larger logical GPU, shard one model across
> machines, or split an in-flight inference request between nodes.

![Two paired machines in PAIR's Overview. Requests arrive on one and are routed
across both, with each node reporting live GPU and memory use.](assets/pair-demo.gif)

*Two paired machines: requests arrive on one, run on whichever node suits each
one, and both report live GPU and memory use throughout.
[Watch the full clip](assets/pair-demo.mp4).*

## About This Fork & Its Relationship to Upstream

This repository ([JaredP94/Personal-AI-Router](https://github.com/JaredP94/Personal-AI-Router)) is an actively maintained fork of [NVIDIA/Personal-AI-Router](https://github.com/NVIDIA/Personal-AI-Router). The two codebases last shared a commit at upstream `0.1.1` and have developed separately since. This fork reviews upstream releases and selectively ports fixes and features that fit its design, so it does not include everything in upstream.

This project exists as a forward-looking extension that introduces practical feature enhancements, network topology flexibility, and engine integrations that are valuable to have today:

### Summary of Enhancements vs. Upstream

This list compares fork `1.4.0` with upstream `1.2.0`. The two projects number their releases separately, and version numbers in the headings below are fork releases. Where upstream now has a similar feature, the entry says what differs.

1. **oMLX Engine Integration (Apple Silicon Native MLX)**
   - First-class support for [oMLX](https://github.com/jundot/omlx) as a supervised local inference engine alongside Ollama and LM Studio.
   - Includes a dedicated `omlx-proxy` service, broker supervision, mDNS discovery (`om`), OpenAI-compatible ingress, dynamic fallback port negotiation, and full desktop UI integration.

2. **Prefix Cache-Aware Routing (KV-Cache Affinity)**
   - Dynamic prompt and conversation prefix hashing across the Ollama, LM Studio, oMLX, and llama.cpp proxies.
   - Prefers nodes with observed conversation/prefix affinity when they remain eligible. This is a routing heuristic, not proof of an engine cache hit or a guaranteed TTFT improvement.
   - Shows how often affinity chose the node, per engine, under **Cache affinity selections** in **Settings → Service**.

3. **Overlay Addresses & Multi-Network Clustering**
   - Advertises and ranks physical and overlay addresses, including Tailscale CGNAT (`100.64.0.0/10`), and retries known peer addresses as connectivity changes. This is not automatic enumeration of every tailnet device.
   - Cluster trust is still required for authenticated inference/control traffic over an overlay; reachability alone does not authorize a peer.

4. **Engine & Model Discovery for Peers Added by Address**
   - Upstream reads a peer's full engine and model inventory only when it finds the peer through mDNS; for a peer added by address it checks the default Ollama and LM Studio ports.
   - This fork also asks `nvpair-engine-manager` on those peers over cluster mTLS, so their running engines, `modelsByEngine`, and `loadedByEngine` reach the local proxies over Tailscale or a static address too.

5. **macOS Installation & Updates (in-app installer: 1.4.0)**
   - Provides an installer/updater script (`scripts/install-mac.sh`) for published macOS disk images. Downloading with `curl` normally avoids browser-added quarantine, but does not provide Developer ID signing, notarization, or privileged-helper approval.
   - On Apple Silicon, the in-app installer uses a checked download, staged install, and recovery of the old app and settings if the new app does not confirm. The updates card still offers **Copy update command** and **View release**. See [Keeping PAIR Up to Date](docs/getting-started.mdx#keeping-pair-up-to-date).

6. **Arize Phoenix & OpenTelemetry Observability**
   - Built-in OpenTelemetry tracing with local Arize Phoenix Docker Compose lifecycle management (`http://127.0.0.1:6006`, OTLP gRPC `127.0.0.1:<collectorPort>`) from **Settings → Service**.
   - Broker-reconciled tracing configuration with explicit payload consent (`payload_consent_version: 1`), loopback-only export, header allowlisting (`Content-Type`, `Content-Length`), 16 KB payload truncation, on-device volume storage reporting, and confirmed trace purge (`telemetry/purge-storage`). Serving nodes record no spans for peer requests, and no trace context crosses nodes. See [Security](SECURITY.md) for details.

7. **Relay Protocol v2, Session Recovery & Live Menu Bar Activity**
   - Relay v2 JSON-RPC 2.0 notification envelopes (`epoch`, `seq`; `protocol: 2` in broker epoch/resync payloads) with automatic per-domain state resynchronization (`broker:epoch`, `broker:resync`), 15-second heartbeat liveness monitoring with 45-second frontend-owned silence reconnects, and service-authoritative routing metrics (`metrics:get-routing`, `metrics:routing-update`).
   - The broker also probes each worker's health, so it can report a worker that hangs without exiting and restart those that are safe to restart. Upstream restarts workers only when they exit.
   - Dynamic monochrome template menu bar / system tray icon displaying live active job counts and 30-second failure alerts (`!`).

8. **Idle Energy & Wakeup Optimizations (0.7.0-rc.2, 1.1.2)**
   - Lease-driven GPU sampling (`X-NVPAIR-Poll: foreground/scheduling/background`) and broker demand signaling (`stats/set-demand`) restore unattended idle backoff (10 s) while strictly preserving the scheduler's 10-second freshness budget (proven <= 8.5 s at decision point); manual nodes deliver scheduling telemetry every ~2 s separately from 10 s topology probes, and discovery requests the scheduling rate only while a workload is queued or running. Filtered macOS network events, unchanged trust-pin caching, reduced notification churn, and debug-only verbose file logging reduce background work. These changes are in `0.7.0-rc.2`; its [release-candidate profile](docs/performance-release-summary.mdx#release-candidate-profile-2026-10-20) shows CPU and memory in line with `0.7.0-rc.1` on an unclustered node, with no percentage improvement claimed.
   - Since `1.1.2`, PAIR renders and polls less when its window is unfocused or hidden, pauses `macmon` outside interactive sampling, and avoids rewriting unchanged state. Periodic discovery and safety checks still run.

9. **Prefill & Decode Metrics (0.7.0-rc.3)**
   - Each job card shows what the request actually cost: prefill and decode token counts, the duration of each phase, time to first token, and the decode rate. Each node card shows its phase rates over a rolling minute, its mean time to first token and the tokens it served, with a per-model breakdown behind a disclosure.
   - The numbers are the engine's own. PAIR reads the prefill and decode durations that oMLX and Ollama report, and the time to first token and cached-token count that only oMLX reports, and shows "not reported" for anything an engine does not report — LM Studio reports no phase split and Ollama reports no time to first token, so those fields are always absent rather than zero. Per-node totals cover the period since the broker started.
   - New broker methods `metrics:get-node-metrics`, `metrics:subscribe` and `metrics:unsubscribe`, plus a coalesced `metrics:node-metrics` push. The relay protocol stays v2 and no method was removed.

10. **Engine Self-Report and Live In-Flight Numbers (0.7.0)**
   - A node card now carries the engine's own account of itself: its requests, its prompt, completion and cached tokens, its cache efficiency, its average prefill and generation speeds, and the models it lists as loaded. It is fetched from every peer over the transport PAIR already uses, and shown as a clearly separate "engine self-report" — never merged with PAIR's own numbers, because the engine's counters include the traffic PAIR did not route. The engine's API key cannot leak through it: PAIR defines its own response type and reads the engine's payload field by field.
   - A running job shows what has arrived so far: the elapsed time, the time to the first byte, and how much has streamed — plus, for oMLX, the engine's own token count, decode rate, prefill progress and queue position. When the job ends, the card switches to the final, exact numbers.
   - Nothing here is estimated. A chunk count is never presented as a token count, and a value nobody reported reads "not reported" rather than `0`. The new broker method `workloads:progress` and the new node-record field `engineNative` are additive, and the relay protocol stays v2.
   - **Fixed: a manual peer's engine-native view was never fetched.** The engine-native view was read only by the node-scanner, and only for the nodes in its own mDNS directory, so a peer registered as a manual node — reached over Tailscale or a static address — carried its model list but no engine counters. `nvpair-manual-nodes` now reads the engine's counters over the same pinned cluster-mTLS client it already used for the model list.
   - **Fixed: a job's live frame rarely carried the engine's numbers.** The job's two live publishers shared one per-job frame limiter, and the chunk-driven one won nearly every window, so the engine's half of the frame was almost never published. Both publishers now put both halves on the frame they leave, so whichever publisher leaves a frame carries the whole view; the one-frame-per-two-seconds bound is unchanged.

11. **Apple Silicon Node Sensors (0.8.0)**
   - A thermometer button on Apple Silicon node cards opens a Sensors drawer: CPU and GPU temperature, each fan's speed against its maximum, system power with the CPU, GPU and Neural Engine split, and the memory pressure level with swap use. The collapsed card shows a "Throttling" or "Memory pressure" badge when macOS reports either above normal. Colour comes only from macOS's own pressure levels; temperatures are never coloured.
   - Temperature, fan and power readings come from [macmon](https://github.com/vladkens/macmon) (MIT), which reads Apple's sensors without `sudo`. It is an install dependency, not bundled: when it is missing, the drawer offers **Install macmon**, which runs `brew install macmon` on this machine or on a trusted cluster peer. Thermal pressure, memory pressure and swap are read directly and work without it.
   - Nothing is fabricated: an unmeasured reading shows "—", never `0`, and a fanless Mac reads "No fans". Readings are display-only and do not change scheduling. `/v1/node-info` gains an optional `sensors` object, and engine-manager gains `engine:install-tool` and `engine:remote-install-tool`; both are additive and the relay protocol stays v2.

12. **Aligned Metrics Layout (0.8.0)**
   - Node cards, job cards and the performance legend show their metrics as aligned key/value groups. Each group names its window once ("Last 60 s", "Since broker start", "This request", "Engine total", "Engine average"), the per-model breakdown is a table, values use tabular figures, and an unreported value reads as a muted dash. Legend rows are buttons, so soloing a series works from the keyboard.

13. **Verified Peers and Saved Machines (0.9.0)**
   - **Breaking:** a PAIR peer counts for routing, models, telemetry and workloads only after proving itself over its pinned cluster connection. A machine that is not in your cluster shows "Not in your cluster" with a **Pair** action. Upgrade every machine; older peers appear unverified until upgraded.
   - Add a machine by IP address or hostname (for example over Tailscale) as a **PAIR machine**, which is saved and paired, or as **Engine only**, which uses that engine directly without trusting any PAIR claims. Saved entries keep their kind across restarts.
   - Upstream now also authenticates peer inventory and keeps manually added nodes across restarts. The **PAIR machine** / **Engine only** choice is specific to this fork.

14. **Engine Settings, Load Options and Download Control (0.9.0)**
   - Each engine has a Settings panel for its ports, launch arguments and environment variables (for example `OLLAMA_*`), on this device and on verified peers. Changes that would override PAIR's bind address are rejected, and a failed apply restores the previous settings. oMLX shows only its proxy port.
   - LM Studio models can keep per-model load options (context length, GPU offload, parallelism and other allowlisted tuning options), applied every time PAIR loads them.
   - Ollama and LM Studio downloads show live progress and can be cancelled; cancelling keeps partial data so the download can resume, and an interrupted download can be retried.
   - Upstream now also has engine settings and download cancellation. This fork adds the saved LM Studio load options, and keeps partial Ollama and LM Studio downloads where upstream deletes them.

15. **Anthropic Messages API (0.9.0)**
   - `/v1/messages` routes through every proxy to engines that serve it natively (Ollama 0.14.0+, LM Studio 0.4.1+, oMLX 0.1.0+, and llama.cpp since fork `0.10.0`), so clients such as Claude Code can use PAIR. Upstream supports it for Ollama and LM Studio.

16. **llama.cpp and Verified-Peer Model Management (0.10.0)**
   - Upstream also supports llama.cpp, on more platforms and with ModelScope as a second download source. This fork's version is separate and limited to macOS arm64.
   - On Apple Silicon, browse the curated catalog, download checked single-file Q4_K_M models, and select a local startup model. Desktop and TUI can list and delete PAIR-owned downloads on a verified peer once its engine is stopped. The llama.cpp proxy defaults to port 1237.
   - Engine settings distinguish the saved port from the port in use without overwriting the saved choice.

17. **Engine Change Safety and Recovery (1.3.0)**
   - PAIR processes that share a data folder lock changes per engine. An interrupted install or uninstall blocks further changes to that engine instead of retrying on its own, and port moves are recorded before they start so they can be recovered.
   - **Repair** clears a blocked engine and leaves it off. **Reset on/off choices** is offered only when the saved choices file is damaged. Both need confirmation on the machine that owns the engine, and neither deletes models or settings.
   - Engine changes are refused on systems that don't meet the [Engine Change Limits](docs/known-issues.mdx#engine-change-limits).

18. **Versions and Updates for Paired Macs (1.4.0)**
   - **Overview** shows the PAIR version and update status of each online paired computer.
   - In the packaged Apple Silicon app, **Update** and **Update all** ask paired Macs to update PAIR itself. Each Mac must first be updated by hand to `1.4.0` or newer and have **Allow paired nodes to update PAIR** turned on; it is off by default. A Mac waits for running work to finish before it restarts.
   - This was tested with test builds, not yet from a published release. See [Update paired Macs from Overview](docs/getting-started.mdx#update-paired-macs-from-overview) and the [known limits](docs/known-issues.mdx#paired-mac-update-limits).

**Upstream features not in this fork:** vLLM, ModelScope downloads, in-app engine updates (this fork only compares installed engines with its bundled versions), launch at login, hiding the macOS Dock icon, and model-aware routing for Ollama's `/v1/systemone`.

## What is supported

See [Apple Silicon compatibility](docs/v1-support.mdx) for engine OS requirements, client interfaces, and the manual update and rollback procedure for the fork’s macOS arm64 scope.

| | |
| --- | --- |
| **Operating systems** | Windows 11; Linux; macOS |
| **Architectures** | x64 and arm64 on all three. Windows on ARM is experimental. |
| **Packaging targets** | Windows `.exe`; Linux `.deb`; macOS `.dmg`. Published assets vary by release; this fork's current release ships **macOS arm64 only**. For other targets, [build from source](docs/building.mdx). |
| **Mixing nodes** | Windows, Linux, and macOS nodes can all be paired with each other |
| **Inference engines** | Ollama, LM Studio, oMLX (Apple Silicon MLX), and llama.cpp (macOS arm64, starting with 0.10.0) |
| **Engine changes** | Starting, stopping, installing, uninstalling, and changing engine settings through PAIR requires Apple Silicon macOS on local APFS with ownership enabled, or Linux on EXT. Other systems, including Windows and Intel Macs, refuse these changes. See [Engine Change Limits](docs/known-issues.mdx#engine-change-limits). |

**PAIR running on a machine does not mean an engine will.** PAIR itself runs on
any supported Windows, Linux, or macOS machine. Each engine sets its own requirements
for the operating system, GPU, and drivers, and each model needs enough memory to
load. Whether a particular engine and model work on a particular machine is
between that engine and that machine, so check the engine's own documentation
before assuming a node can serve a model. A node only becomes a candidate for a
request once it is actually running a compatible engine, and PAIR prefers the
nodes it already knows hold the model.

## Quick start

Download a released build and use the desktop application. That is the path we
recommend and the one the rest of this guide assumes. Building from source and
the terminal interface both exist for good reasons — changing PAIR, and machines
with no desktop — but neither is the ordinary way in. Those are covered in
[Building and running PAIR from source](docs/building.mdx) and
[Terminal interface](docs/terminal-interface.mdx).

### Download a release

Download PAIR from this fork's
[GitHub releases page](https://github.com/JaredP94/Personal-AI-Router/releases).
The 1.4.0 build is an **ad hoc–sealed,
unnotarized macOS Apple Silicon release** built from `5b58c0e2`, not an
NVIDIA-certified distribution. Earlier releases and candidates remain available
on the releases page. It includes an arm64 DMG, application ZIP, service-binary
ZIP, updater metadata, and `SHA256SUMS`; it does not include Windows, Linux, or
Intel Mac installers. Its DMG is unsigned, neither app nor DMG is notarized or
stapled, and its privileged helper and automatic helper-based firewall setup
are unavailable. The [1.4.0 validation record](docs/release-readiness.mdx#pair-140-qualification)
covers packaged offline runtime smoke, engine recovery checks and opening the
app in a macOS arm64 VM. No new idle profile was run for 1.4.0. In-app and
paired updates were tested with test builds and a loopback feed, not with a
published release. It does not qualify live inference engines or a quarantined
Gatekeeper first open of this DMG. See the
[release notes and limitations](https://github.com/JaredP94/Personal-AI-Router/releases/tag/v1.4.0).

Upstream official releases are separate and available at
[NVIDIA/Personal-AI-Router](https://github.com/NVIDIA/Personal-AI-Router/releases).
Windows `.exe`, Linux `.deb`, and macOS `.dmg` are supported build targets, not a
promise that this fork publishes all of them for each release.

**Upgrade clients and services together:** Desktop `1.4.0` ships service
product and installer `4.1.0`. Relay protocol stays v2, introduced in `0.7.0-rc.1`. Do not mix
pre-v2 desktop/TUI clients or individual workers from other bundles with this
bundle. `1.4.0` adds app versions and updates for paired Macs in **Overview**, and
an in-app installer that can restore the previous app and settings. `1.3.1` fixed
two engine issues in `1.3.0`: settings that stayed locked
after another PAIR process stopped a shared engine, and a cancelled llama.cpp
download that reported a verification error. `1.3.0` replaced **Update** with
bundled engine inspection, locked engine changes per engine on Apple Silicon
macOS (local APFS with ownership) and Linux (EXT), journaled managed port moves,
and added confirmed **Repair** and **Reset on/off choices** actions on the
owning machine.

Some [live and clean-install checks](https://github.com/JaredP94/Personal-AI-Router/issues/107)
are still open. See the [1.4.0 validation record](docs/release-readiness.mdx#pair-140-qualification)
for what was tested.

**On macOS,** review the installer script before running it. It replaces
`/Applications/PAIR.app` while retaining application data. The script does not
establish publisher identity or provide privileged-helper signing:

```bash
curl -fsSL https://raw.githubusercontent.com/JaredP94/Personal-AI-Router/main/scripts/install-mac.sh | bash
```

To pin the release, pass `--version 1.4.0` using `bash -s --` after the pipe.
The installer checks the downloaded DMG against that release's `SHA256SUMS` before
installation. This detects corruption but is not a signature or independent
publisher authentication. Local `--dmg` installs require your own verification.

For a manual install, verify the DMG against the expected fork checksum before
opening it, then drag `PAIR.app` to **Applications**. Leave Gatekeeper enabled.
The [manual first-open
guide](docs/v1-support.mdx#manual-first-open-of-the-macos-dmg-100) describes
the Gatekeeper prompt observed historically with the 1.0.0 candidate
(`3eee45c5`) on macOS 27.2.1; no quarantined first-open qualification is
claimed for the `1.4.0` DMG.

**On Windows,** when an installer is available, double-click it and follow the prompts.

**On Linux,** when a Debian package is available, install it from the download directory:

```bash
sudo apt install ./NVPAIR-Setup-*.deb
```

If you have kept more than one PAIR package in that directory, install the one
you want by its full filename instead.

### Run it

- **Open PAIR** the way you would any application — the Start menu on Windows,
  Launchpad or the Applications folder on macOS, your applications list on Linux.
  On a machine with no desktop environment, drive it from the
  [terminal interface](docs/terminal-interface.mdx) instead, which starts the same
  background services and gives you a full-screen view in the terminal.

- **Let it finish starting.** **Overview** shows this machine once the services
  are up. If it stays on **Loading...**, open **Settings → Service** and read the
  status there.

- **Get an engine running.** On the node's card, open **Engine settings** and
  select **Install** next to Ollama, LM Studio, or oMLX (Apple Silicon only).
  PAIR downloads and sets the engine up for you, subject to its platform and
  installation prerequisites. If PAIR already found an engine you installed
  yourself, start that one instead.

  ![The Install engines dialog with Ollama downloading, reporting progress as it installs.](docs/assets/onboarding/engine-lifecycle/01-engine-installing.png)

- **Add a model.** For engines with download support, select **Add model** on
  the same card. The bundled oMLX manifest supports listing/loading/unloading
  existing models, not model pull/delete actions; prepare its model library
  through oMLX. `qwen4:12b` is used for the Ollama example below; replace it with
  a model available to your engine.

  ![A node card with its engine expanded, one model pulling and the Add model button beside the list.](docs/assets/onboarding/getting-started/07-add-model.png)

- **Send a request.** Two equally good options:

  - **Let PAIR generate the traffic.** Select **Test** on
    **Settings → Service** and PAIR sends a minute of inference through the same
    path, so you can watch the jobs appear without writing anything.

    ![Overview during a test run, with jobs in flight across both machines in the cluster.](docs/assets/onboarding/getting-started/12-demo-traffic.png)

  - **Send one yourself.** Use the `curl` call below. The job then appears under
    **Jobs**, naming the node that served it.

With Ollama on its default port, this runs as written:

```bash
curl http://127.0.0.1:11434/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"qwen4:12b","messages":[{"role":"user","content":"In one sentence, what does a router do?"}]}'
```

The reply is ordinary OpenAI-shaped JSON, abbreviated here:

```json
{
  "object": "chat.completion",
  "model": "qwen4:12b",
  "choices": [
    {
      "message": {
        "role": "assistant",
        "content": "A router decides where each incoming message should go and forwards it there."
      },
      "finish_reason": "stop"
    }
  ]
}
```

If you changed a port, or you are using LM Studio or oMLX rather than Ollama, copy the
URL from **Endpoints → API endpoints** instead of assuming the one above.

The proxies keep the `120s` response-header timeout, but impose **no first-body
deadline by default** after headers arrive. Long-context prefill can legitimately
be silent for several minutes. `--first-body-timeout` /
`NVPAIR_PROXY_FIRST_BODY_TIMEOUT` is a separate opt-in; see
[Troubleshooting](docs/troubleshooting.mdx#requests-are-silent-after-headers)
before enabling it.

That is a single machine working. To route across machines, pair a second one
from **Settings → Cluster** and repeat the engine and model steps there. The
inviting machine shows a six-digit PIN, and you enter that PIN on the machine you
invited.

![The six-digit pairing PIN on the inviting machine beside the Cluster invitation modal on the machine being invited.](docs/assets/onboarding/getting-started/04-pairing-pin.png)

The [Getting Started Guide](docs/getting-started.mdx) covers the same ground in
detail, plus pairing, ports, and connecting your own applications.

## Uninstalling

Removing PAIR and removing your data are separate steps, and the default is to
keep your data.

**Windows.** Uninstall from Apps & features, or the Start menu entry. The
uninstaller stops PAIR, removes its firewall rules, and asks whether to delete
your data. Decline and it stays; accept and it is removed.

**Linux.** `sudo apt remove nvpair` uninstalls the application and keeps your
data. Use `sudo apt purge nvpair` to remove the data as well. Run
`dpkg -l | grep -i pair` first if you need to confirm the installed package name.

**macOS.** Run the uninstaller that ships inside the app bundle. It stops PAIR,
removes its firewall rules, unregisters its privileged helper, and then removes
the application:

```bash
sudo "/Applications/PAIR.app/Contents/Resources/installer-tools/uninstall-macos.sh"
```

Add `--purge` to remove your data as well. Dragging PAIR to the Trash instead
leaves the privileged helper registered, so use the uninstaller.

Your data means settings, logs, cluster identity and certificates, and any engine
PAIR installed for you. **Model weights are not touched** — they live in the
engine's own storage, such as `~/.ollama`, so removing PAIR does not delete the
models you downloaded. Delete those through the engine, or by removing its
directory.

**To clear your data without uninstalling,** use **Settings → Service → Reset app
data**. It removes the same set — settings, logs, cluster identity and
certificates, and PAIR-installed engines — then restarts the application as if it
were newly installed. Model libraries are left alone here too. This is the quickest
way to start over after a broken cluster or a bad engine install.

If this machine belongs to a cluster, deal with membership too — otherwise the
other nodes keep listing it as a member. You have two options:

- **Leave from this machine** before uninstalling: **Settings → Cluster →
  Leave**, or press `L` on the terminal interface's **Cluster** tab.
- **Remove it from another node**, which any member can do from
  **Settings → Cluster** by removing that node from the list.

The second option works after the fact as well, so forgetting to leave first is
recoverable.

## Documentation

If you are new to PAIR, reading in this order will get you productive fastest.
Each entry assumes the ones before it.

1. **[Overview](docs/overview.mdx)** — what PAIR does and how its pieces fit
   together. Start here so the vocabulary in every other document makes sense.
2. **[Getting started](docs/getting-started.mdx)** — install it, pair two
   machines, prepare a model, and send a first request. This is the only document
   most users need. It also describes [updating paired Macs](docs/getting-started.mdx#update-paired-macs-from-overview).
3. **[Managing engines](docs/engine-lifecycle.mdx)** — install, start, stop,
   update, and uninstall engines; configure ports and models; what PAIR restores
   after you quit or relaunch.
4. **[Terminal interface](docs/terminal-interface.mdx)** — the same tasks from a
   terminal, for a machine with no desktop environment. Skip it if every machine
   you run has a desktop.
5. **[Troubleshooting](docs/troubleshooting.mdx)** — worth skimming once before
   you need it, so you know where the diagnostics live. Alongside it,
   **[Known issues](docs/known-issues.mdx)** lists the significant limitations we
   are already aware of, and
   **[Collecting and sanitizing logs](docs/log-collection.mdx)** covers preparing
   a log you can share.
6. **[Architecture](docs/architecture.mdx)** — the process model, how a request is
   routed, and where the trust boundaries are. Read this before changing
   anything, or if you want to know why PAIR behaves the way it does.
7. **[Prefix-aware routing specification](docs/prefix-aware-routing-spec.mdx)** —
   how passive conversation and prompt prefix affinity works across the Ollama,
   LM Studio, and oMLX proxies, along with its
   **[implementation validation](docs/cache-affinity-validation.mdx)** and the
   standalone **[Inference dispatcher](docs/inference-dispatcher.mdx)**.
8. **[Building and running](docs/building.mdx)** — prerequisites, building from
   source, running the services without the desktop application, and writing
   your own client against the JSON-RPC API.
9. **[Developer guide](docs/developing.mdx)** — read this before contributing:
   where the code lives, how a change travels through the layers, and the
   conventions the project enforces.

Component references, for when you already know what you are looking for:

- [Services](services/readme.md) — the background services, and from there each
  component's own reference
- [Desktop application](desktop/README.md) — working in the application, and from
  there its architecture, contracts, and CLI documentation

## Releases & Changelog

See [`CHANGELOG.md`](CHANGELOG.md) for published changes and the separate
**Unreleased** section, and [Next release readiness](docs/release-readiness.mdx)
for outstanding runtime, privacy, attribution, and artifact checks. The [macOS release fallback](docs/macos-release-fallback.mdx) covers hosted runner capacity outages, not test failures. Desktop release versions are independent of the service
product and per-component versions in `services/versions.json`.

Downloads and release notes are available on the
[GitHub releases page](https://github.com/JaredP94/Personal-AI-Router/releases)
(upstream official releases are hosted at [NVIDIA/Personal-AI-Router](https://github.com/NVIDIA/Personal-AI-Router/releases)).

## Roadmap

These are features we want to add to PAIR. This list is a direction for the
project, not a commitment to delivery or implementation order. Community
feedback and contributions will help shape priorities.

### Platform support

- [ ] Full support for Windows ARM64 systems.
- [ ] DGX Station support.

### Engines and integrations

- [x] llama.cpp support (managed macOS arm64 install; see [model limits](docs/known-issues.mdx#llamacpp-model-hub-limitations)).
- [ ] vLLM support.
- [ ] EXO support.
- [ ] ComfyUI integration.
- [ ] Unsloth support.
- [x] Overlay address preference/fallback, including Tailscale addresses.
- [x] oMLX support *(Implemented in this fork: Apple Silicon native MLX engine)*.
- [x] OpenTelemetry instrumentation and Phoenix container lifecycle management.
- [x] Apply persisted telemetry switches to running proxies; the collector is loopback-only and not advertised.
- [ ] Verify telemetry privacy controls end to end on the release candidate.

### Routing and clusters

- [x] Route OpenAI-compatible API requests across different inference engines *(Implemented in this fork)*.
- [ ] Inference request queuing.
- [ ] Increase number of scheduler variables for better QoS.
- [ ] A "cluster as a node" view.
- [x] KV cache-aware scheduling *(Implemented in this fork: prefix cache affinity)*.

### Usability and reliability

- [ ] Requester-only clients that send work without hosting an inference engine.
- [ ] Launch PAIR automatically on system startup.
- [x] Configure supported engine launch options and environment variables from PAIR.
- [x] Live menu bar job activity indicator and Relay Protocol v2 session recovery *(Implemented in this fork)*.
- [ ] Stability and reliability improvements informed by real-world use.

Have a feature request or a workflow you want PAIR to support? Open an
[issue](https://github.com/JaredP94/Personal-AI-Router/issues) and tell us how you
would use it.

## Development Team

NVIDIA team members working on upstream PAIR:

| Name | GitHub | Role |
| --- | --- | --- |
| Noah Tervalon (Terve) | [@Noah-Tervalon-Nvidia](https://github.com/Noah-Tervalon-Nvidia) | PAIR Developer - Community Lead |
| Chris Kelsey | [@ckelseynv](https://github.com/ckelseynv) | PAIR Developer - UI/UX Lead |
| Sherief Farouk | [@sherief-nv](https://github.com/sherief-nv) | PAIR Developer - Scheduling, Team Lead |
| Preston Goode | [@nv-pgoode](https://github.com/nv-pgoode) | PAIR Developer - Engine Management Lead |
| Kaylee Lubick | [@kjlubick](https://github.com/kjlubick) | PAIR Developer - Security Lead |
| Lucas Brodzinski | [@LB-NV](https://github.com/lb-nv) | PAIR Technical Program Manager |
| Ambrish Dantrey | [@adantrey](https://github.com/adantrey) | PAIR Engineering Manager |
| Seth Schneider | [@NV-sschneider](https://github.com/NV-sschneider) | PAIR Product Manager |

## Contributing and governance

- [Contributing](CONTRIBUTING.md)
- [Code of Conduct](CODE_OF_CONDUCT.md)
- [Governance](GOVERNANCE.md)

## Support

See [SUPPORT.md](SUPPORT.md) for public support channels and scope.

## Security

PAIR includes local HTTP endpoints, LAN discovery, a PIN-based trust bootstrap,
and cluster networking. Read [SECURITY.md](SECURITY.md) before deploying it on
an untrusted or shared network. Do not report vulnerabilities in a public issue.

## License

This project is licensed under the [Apache License 2.0](LICENSE). See
[Third-Party Software Notices](THIRD_PARTY_NOTICES.md) for bundled dependencies.
Inference engines, models, and other software used with PAIR may have separate terms.
