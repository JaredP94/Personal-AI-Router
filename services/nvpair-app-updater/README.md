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
```

`run` starts at `prepared`; `resume` handles any unfinished step. Both exit 0
without advancing an ended record or a valid update another helper holds the
lock for. A missing or invalid record or a failure to persist a transition exits
nonzero; the helper does not take the next action. Step logs contain step names,
versions and reason codes, not settings contents.

## Handoff and retained files

`<data-dir>/app-update/record.json` is written once by PAIR, then only by the
helper. For example:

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

The ID has exactly 16 lowercase hexadecimal characters. The directory also holds
`lock`, the detached `helper` copy, the `<id>/backup/` settings snapshot and any
desktop-owned `confirmed.json`, `handoff.json` and `acknowledged.json` files.
The helper accepts confirmation only from a `confirmed.json` with both the
record's `id` and its `toVersion` (stored as `version`). The desktop verifies the
broker and the required workers before writing it. No IPC server is involved.

The owner-only snapshot is taken after the old app stops. It covers only PAIR
settings, identity, pairing data and saved engine choices, not model weights,
engine files, logs or telemetry. A confirmed update keeps its snapshot and the
old app at the staging path until the next successful update. Failed attempts
never prune those earlier copies. If the new app cannot start after an abrupt
interruption and no helper is running, the retained old copy can be recovered
manually.

## Steps and time limits

- `prepared` → `waiting-for-exit` → `backing-up` → `swapping` → `opening` →
  `confirming` → `confirmed`. The helper waits up to 90 seconds for processes
  running from the old app and checks again immediately before exchanging it.
  The old app is never signaled. Confirmation has two minutes on a monotonic
  clock; a resumed confirmation gets a new two-minute window.
- `undo-stopping` → `undo-swapping` → `undo-restoring` → `undone`. The helper
  asks only processes from the installed **new** app to terminate, waits up to
  60 seconds, then can force-stop remaining new-app processes and waits up to
  10 more seconds. The old app and settings are restored before reopening.
  During restore it only waits for running processes (up to 90 seconds).
- On resume, steps before `swapping` end `aborted` with reason `interrupted`.
  At `swapping` and `undo-swapping`, the installed version determines whether
  the exchange already occurred. An unrecognized version isn't exchanged.
- `confirmed`, `undone`, `aborted`, and `needs-attention` are terminal. A reason
  is empty or `did-not-quit`, `backup-failed`, `swap-failed`, `interrupted`,
  `not-confirmed`, `restore-failed`, or `unexpected-app`.
- Polls are 200 ms apart. When reopening the old app, the helper records the
  ending, releases the lock, and waits up to 90 seconds for the installed app to
  finish exiting. After aborting because the old app did not quit, it waits up to
  10 minutes instead. It does not open if the app is still running or a later
  record has replaced this update.
