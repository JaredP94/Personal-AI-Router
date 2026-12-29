<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# PAIR app updater

This is an unsupervised helper, not a broker worker. PAIR prepares an update on
Apple Silicon macOS, copies the helper outside its bundle, and hands off before
quitting. The helper never downloads an app or removes `/Applications/PAIR.app`.
It exchanges that bundle with a staged sibling using `RENAME_SWAP` on the same
filesystem and flushes the parent directory. Linux and Windows builds report
that installation and recovery are unsupported.

```sh
nvpair-app-updater --version
nvpair-app-updater run --data-dir <absolute-data-directory>
nvpair-app-updater resume --data-dir <absolute-data-directory>
nvpair-app-updater processes --app <absolute-bundle-path>
```

`run` starts at `prepared`; `resume` handles any unfinished step. Both exit 0
without advancing an ended record or a valid update another helper holds the
lock for. A missing or invalid record or a failure to persist a transition exits
nonzero; the helper does not take the next action. Step logs contain step names,
versions and reason codes, not settings contents.

On macOS, `processes` emits one JSON line per matching process with `pid`, `uid`
(effective user ID) and `path` (the kernel's executable path). Use the canonical
bundle path. The scan matches at a directory boundary, includes processes from
all users, excludes the helper itself and does not open the journal or lock.
A process that vanished or whose executable was deleted is skipped; other scan
errors fail the scan instead of claiming the bundle is idle.

## Handoff and retained files

`<data-dir>/app-update/record.json` is written once by PAIR, then only by the
helper. Before quitting, PAIR waits up to 10 seconds for `record.json` to show
`waiting-for-exit` for its update ID; no other step counts. Another helper can
still hold the lock even after writing an ending; an exit code of 0 alone is not
a handoff acknowledgement.
For example:

```json
{
  "schema": 1,
  "id": "0123456789abcdef",
  "step": "prepared",
  "reason": "",
  "fromVersion": "1.4.0",
  "toVersion": "1.4.1",
  "installedApp": "/Applications/PAIR.app",
  "stagedApp": "/Applications/.PAIR-update-0123456789abcdef.app",
  "requiredWorkers": ["scanner", "proxy", "node-info", "settings"]
}
```

The ID has exactly 16 lowercase hexadecimal characters. `requiredWorkers` has
at most 32 names of 1–64 characters, in lowercase letters and digits with
optional separating hyphens (such as `node-info`). Names start with a letter.
The 64 KiB record limit reserves space for future transitions. The directory
also holds `lock`, the detached `helper` copy, the `<id>/backup/` settings snapshot and any
desktop-owned `confirmed.json`, `handoff.json` and `acknowledged.json` files.
The helper accepts confirmation only from a `confirmed.json` with both the
record's `id` and its `toVersion` (stored as `version`). The desktop verifies the
broker and the required workers, and that its Overview page has loaded once, before writing it. No IPC server is involved.

Only the user who owns the installed app can update it. Before an exchange, a
missing, incomplete, wrong-version, or foreign staged app aborts the update and
reopens the verified old app instead of leaving it closed; the staged app is
deleted only when proven ours and of `toVersion`. After an exchange (including
a resumed `swapping` where `toVersion` is already installed), both the installed
and staged paths must be real directories owned by that user; otherwise the
helper records `needs-attention` / `unexpected-app` without moving either app.
Cleanup of earlier updates skips directories owned by other users.

The owner-only snapshot is taken after the old app stops. It covers only PAIR
settings, identity, pairing data, saved engine choices, LM Studio load profiles
and the two markers that say an engine store was once written, not model weights,
engine files, logs or telemetry. A confirmed update keeps its snapshot and the
old app at the staging path until the next successful update. Failed attempts
never prune those earlier copies. If the new app cannot start after an abrupt
interruption and no helper is running, the retained old copy can be recovered
manually.

From `swapping` on, the record also holds `oldApp` and `newApp`, the identity of
both app folders taken before the first exchange: `inode` and `created` (creation
time in nanoseconds), as strings. The exchange keeps both. Every later check of
version and owner also requires the recorded identity, so an app installed again
by hand, even of the same version, ends the update as `needs-attention` /
`unexpected-app` with nothing moved, restored, stopped or deleted. An identity
that cannot be read is "could not tell", not a mismatch. The endings keep the
two fields when they were recorded.

## Steps and time limits

- `prepared` → `waiting-for-exit` → `backing-up` → `swapping` → `opening` →
  `confirming` → `confirmed`. The helper waits up to 90 seconds for processes
  running from the old app and checks again immediately before exchanging it.
  The old app is never signaled. At `opening`, the helper asks LaunchServices to
  launch the installed app even if a process is already running from it. An
  `open` error or timeout still leads to `confirming`. Starting five seconds
  after the first launch request returns, the helper can retry once if no
  process is running from the installed app; if the retry's version or ownership
  check cannot be completed, the optional retry is skipped instead of ending the
  update. Confirmation has two minutes on a monotonic clock; the retry does not
  extend it. After the two-minute cutoff, the helper checks for `confirmed.json`
  one final time before starting undo. Verifying a confirmation that arrived in
  time gets a fresh 30-second budget (at most 10 seconds per `plutil` try).
  Resuming `confirming` starts a new two-minute window and waits at least five
  seconds before a retry.
- `undo-stopping` → `undo-swapping` → `undo-restoring` → `undone`. The helper
  asks only processes from the installed **new** app to terminate, waits up to
  60 seconds, then can force-stop remaining new-app processes and waits up to
  10 more seconds. The old app and settings are restored before reopening.
  Before restoring settings it waits up to 90 seconds for **both** bundles
  to be idle. The kernel path of a running process can follow a moved bundle.
  The helper never signals a process from the staging path.
- Version and ownership checks distinguish three outcomes: matches, proven
  different (wrong version, missing app folder or `Contents/Info.plist`,
  non-directory, or different owner), and could not tell (timeout, start error,
  or other I/O/`plutil` error). Only proven differences on the installed app
  (or on either app after an exchange) record `needs-attention` /
  `unexpected-app`. Transient errors retry within the running phase and never
  permit an exchange, signal, restore, deletion, or launch. If a phase expires
  before any exchange, the helper stops forward work, runs a fresh 30-second
  abort check (at most 10 seconds per try) on the installed app, and records
  `aborted` only when the old app's version and owner are proven. A staged app
  problem before an exchange records `aborted` / `swap-failed` (keeping any
  abort reason already chosen) and reopens the old app; the staged copy is
  removed only if proven ours and of `toVersion`. If a resumed `swapping` or
  post-exchange check cannot be established, the record is left unchanged and an
  error is returned so the next start can resume.
- On resume, steps before `swapping` end `aborted` with reason `interrupted`.
  At `swapping` and `undo-swapping`, the installed version determines whether
  the exchange already occurred. An unrecognized version isn't exchanged.
- `confirmed`, `undone`, `aborted`, and `needs-attention` are terminal. A reason
  is empty or `did-not-quit`, `backup-failed`, `swap-failed`, `interrupted`,
  `not-confirmed`, `restore-failed`, or `unexpected-app`.
- Before cleaning up an aborted or undone stage, the helper persists the ending
  so no recovery can exchange a partially deleted stage. Cleanup is best effort,
  checks the staged version and ownership, and happens while the lock is held. A
  stop after the ending may leave a leftover stage or skip reopening; terminal
  records do not replay.
- Polls are 200 ms apart; external commands have bounded waits: `plutil` at most
  10 seconds and `open` at most 30 seconds, also capped by the phase's remaining
  time (never given an expired deadline). When reopening the old app, the helper
  releases the lock and waits up to 90 seconds for the installed app to finish
  exiting, or up to 10 minutes after aborting because the old app did not quit.
  Transient verification errors retry within that reopen window. It skips
  reopening if the app is still running, ownership or version is not proven, or
  a later record has replaced this update.

### Endings and reopening

| Ending | Reason | PAIR reopened? | Why |
| --- | --- | --- | --- |
| `confirmed` | *(empty)* | Already launched | New app confirmed before cutoff. |
| `aborted` | `did-not-quit` | Yes (after up to 10 min idle wait) | Old app stayed installed; reopen once idle and verified. |
| `aborted` | `backup-failed`, `swap-failed`, `interrupted` | Yes (after up to 90 s idle wait) | Old app stayed installed (including when the staged app was missing, incomplete, wrong version, or foreign); reopen once idle and verified. |
| `undone` | `not-confirmed` | Yes (after up to 90 s idle wait) | Old app and settings were restored. |
| `needs-attention` | `restore-failed` (restore call error) | Yes (after up to 90 s idle wait) | Old app is installed; backup copy is kept for recovery. |
| `needs-attention` | `restore-failed` (idle timeout) | No | Process may still be running at installed or staged path; starting another writer is unsafe. |
| `needs-attention` | `did-not-quit`, `swap-failed` (during undo) | No | Unconfirmed new app may still be installed; relaunching it would defeat rollback. |
| `needs-attention` | `unexpected-app` | No | Version or ownership mismatch was proven; refusing to launch or delete avoids acting on the wrong bundle. |

## Remaining races

The lock is per data directory, not machine-wide. Ownership excludes other
logins from updating this installation, but does not coordinate two data roots
used by the same owner or unrelated filesystem actions. `RENAME_SWAP` is an
atomic name exchange; the process and ownership checks, journal read, exchange,
parent flush, and settings restore are separate operations. An uncoordinated
launch can occur after the last scan, including during settings restore. PAIR's
startup must honor a pending journal; the helper cannot enforce this for other
executables. Bundle paths can also change outside the lock.

Each signal pass verifies the installed version and ownership once with its
own 30-second budget; each signal rechecks PID membership and the record, but a
PID can exit, be reused or change its executable between the scan and the signal.
The final launch happens outside the lock: a new journal can appear between
the last read and `open`. These checks narrow the windows but do not eliminate them.
