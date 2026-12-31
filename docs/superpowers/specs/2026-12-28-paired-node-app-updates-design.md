<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Updating PAIR on paired nodes

> **Note, 30 December 2026:** the "Unknown version, update manually" text needs
> the broker's `appUnreported` signal, set only on a currently verified remote
> peer with no record. Without a record and without the signal, the line is
> blank. See [Paired Node Versions](../../architecture.mdx#paired-node-versions).

**Status:** approved by the owner on 2026-12-28. All three parts are implemented in source and unreleased; see [release readiness](../../release-readiness.mdx#unreleased-paired-app-updates) for validation limits.

## What it does

From any Mac in the cluster, the owner sees which PAIR version each paired node runs, and can update one node or all of them. A node that has turned on **Allow paired nodes to update PAIR** installs the update by itself. The setting is off by default.

This covers the PAIR app only. Engine updates have a separate design. The first version supports the desktop app on Apple Silicon Macs.

## What exists today

- The app checks the fork's GitHub releases 5 seconds after start and every 6 hours. It downloads only when asked.
- On macOS, `mac-updater.ts` downloads the disk image without comparing it to the published checksum. It then deletes the installed app before copying the new one.
- Paired nodes exchange authenticated details over `/v1/node-info`. Those details carry no app version.
- A paired node can already install, start and stop engines on another through engine-manager's pinned connection.
- Quitting PAIR stops the engines it runs.

## Part 1: safe install (built first)

This also replaces the install step behind the existing **Restart & install** button.

1. **Check first.** Refuse unless PAIR runs from a writable, non-translocated `/Applications/PAIR.app`, with enough free space for a second copy.
2. **Download and verify.** Read the release's `latest-mac.yml`, download the disk image, and compare size and SHA-512. A mismatch deletes the download and stops.
3. **Stage.** Copy the new app next to the old one, on the same disk. Check its seal, app ID, version and processor type. The running app is untouched so far.
4. **Back up settings.** Copy PAIR's own settings, pairing identity and saved engine choices to an owner-only folder. Leave out models, engine files, logs and telemetry.
5. **Swap.** Quit PAIR normally. If it hasn't fully exited in time, stop and reopen the old app; never force-kill. Then exchange old and new in one atomic step (`RENAME_SWAP`), so there is always a complete app in place.
6. **Confirm or undo.** Open the new app. It has 2 minutes to report the expected version, a working broker and its required workers. If it doesn't, exchange the apps back, restore the settings copy and open the old one.
7. **Clean up.** Keep the old app and settings copy until the next successful update.

A small Go helper, copied outside the app before it starts, does steps 5 and 6. It records each step on disk before taking it. PAIR reads that record at its next start and finishes or reports an interrupted update. If power fails after the swap and the new app cannot open at all, the old copy is still there but a person must restore it.

## Part 2: showing versions

- The desktop app tells its broker its version, the latest version it knows of, whether remote updates are allowed, and the current update step.
- The broker adds this to the details it gives other nodes, **only on verified paired connections**. It is never sent on the public copy of `/v1/node-info`.
- Each node row shows its version and one state: up to date, update available, updating, failed, or needs a manual update.
- Nodes that report nothing, including 1.3.1 and older, show "Unknown version, update manually".

## Part 3: updating another node

1. The request contains a request ID and a target version. It carries no file, link or command.
2. It arrives over engine-manager's pinned connection, which identifies the caller, and goes to that node's broker and then its desktop app.
3. The receiving node decides for itself. It accepts only if the setting is on, the target is the latest release **it** sees on GitHub, that release is newer than what it runs, and no update is under way.
4. It downloads and verifies, then waits up to 30 minutes for running jobs to finish. If it is still busy, it gives up without interrupting anything.
5. It installs using Part 1 and shows a local notice naming the Mac that asked.

If a version was undone on a node, remote requests for that version are refused until someone updates it at that Mac.

The setting can be changed only on the Mac it applies to. Turning it off stops an accepted update up until the swap.

**Update all** runs from the broker of the Mac where it was started. It updates one node at a time and does that Mac last. Success means the node reconnects with a verified connection and reports the new version within 10 minutes of starting the install. The run stops at the first failure. Nodes that can't be updated remotely are listed before it starts, and skipped. The run is not resumed if PAIR quits.

## Limits to accept

- **Trust in GitHub.** The checksum and app come from the same release. This catches damage, not a compromised GitHub account. Fixing that needs a release signing key held by the owner, which is not part of this version.
- **Any paired node can ask** once the setting is on. The worst it can do is restart that Mac's PAIR into the latest published release.
- **Engines stop during the restart.** They return according to the existing saved on/off choices. Loaded models may need loading again.
- **A job that starts in the last moments before the restart can fail.** The first version does not hold new jobs back.
- **Someone must be logged in** on the Mac being updated.

## First step: prove it can run unattended

The published app has no Apple developer signature. macOS may treat each new version as a different app and ask again about local network access, incoming connections or changing apps. If it does, an updated Mac could sit waiting for a click, unreachable from the others.

Before building Parts 2 and 3, test this in the macOS virtual machine with two differently versioned test builds: grant access, swap, reopen, and see whether anything is asked again. The result decides the feature:

- **Nothing asked:** continue as designed.
- **Asked once, when the setting is turned on:** make that part of turning it on.
- **Asked on every update:** remote installs can't be unattended without Apple signing. Stop and return to the owner with that choice.

## Tests

- **Safe install:** wrong checksum, wrong version, wrong app ID, full disk, unwritable folder, app that won't quit, new app that won't start, and a kill before and after every recorded step. Each must leave a working app or a clearly reported state.
- **Requests:** unpaired caller, removed node, setting off, older or same version, unknown version, repeated request, second request while busy, and jobs running past the limit.
- **Update all:** order, stop at first failure, a node that never returns, and mixed old and new versions.
- **Privacy:** the app version is absent from the unverified `/v1/node-info` response.

All of this uses test builds and a local release fixture in virtual machines. A test between two real Macs needs separate permission, and until it passes the release notes will say remote updates are not tested on real hardware.

## Order of work

1. Unattended test in the virtual machine.
2. Safe install, released even if the rest stops.
3. Version display.
4. Update one node, then update all.

Because older nodes can't take part, the first release containing this must be installed by hand on every Mac. Remote updates work from the release after it.
