<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Safe App Install Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** **Restart & install** on macOS replaces PAIR without ever leaving the Mac without a complete app, and returns to the old version if the new one doesn't work.

**Architecture:** The Electron app checks, downloads, verifies and stages the new app beside the old one. A small Go helper, `nvpair-app-updater`, runs from a copy outside the app: it waits for PAIR to exit, backs up settings, exchanges the two apps atomically, opens the new one and waits for it to confirm. Every step is written to disk first, so an interrupted update can be finished or reversed at the next start.

**Tech Stack:** TypeScript, Electron 42, electron-updater 6.8, vitest; Go 1.25+, `golang.org/x/sys v0.47.0`.

**Spec:** `docs/superpowers/specs/2026-12-28-paired-node-app-updates-design.md`, Part 1 and the "Safe install" tests. Parts 2 and 3 get their own plans.

## Global Constraints

- macOS on Apple Silicon only. The Windows and Linux update paths don't change.
- The app must be exactly `/Applications/PAIR.app`, writable and not translocated. App ID `com.nvidia.nvpair`.
- Compare size and SHA-512 with the release's `latest-mac.yml`. A mismatch deletes the download and stops.
- Never force-kill the PAIR being replaced. Never exchange apps while anything runs from the installed app.
- Exchange with `RENAME_SWAP` only. Never delete the installed app first.
- The new app has 2 minutes to confirm its version, a working broker and its required workers.
- The settings copy is owner-only (folders 0700, files 0600). It leaves out models, engine files, logs and telemetry.
- Keep the old app and settings copy until the next successful update.
- Never log settings contents, pairing files or key material. Log step names, versions and reason codes.
- Repository rules: no type casts, `@/` imports across directories, static imports, two-line SPDX headers, `git commit -s`, no legacy fallback left behind.
- **Go tests and anything that starts PAIR run only in the test guests,** never on the owner's Mac. Desktop unit tests may run on the host with Node 25.5.0 from `~/.local/share/pair-node/v25.5.0/bin`.
- No push, release or real-Mac test is part of this plan.

## Decisions this plan adds to the spec

1. **The settings copy is taken by the helper after PAIR has exited, just before the exchange.** The spec lists it before quitting. Copying while PAIR runs could save half-written or outdated settings.
2. **Required workers** are `scanner`, `proxy`, `node-info` and `settings`, plus every other worker that was `running` just before the update. A worker that was already broken can't cause an undo. A worker missing from the new version's list is accepted, except those four.
3. **An unconfirmed new app is asked to quit, then force-stopped after 60 seconds.** The spec bans force-killing the old app. Without this, a new app that hangs could never be undone.
4. **A pairing change made in the 2 minutes before an undo is undone too.** A healthy app normally confirms within seconds. The notice after an undo tells the owner to check paired nodes.

## Review Focus

1. **`nvpair` is open in Terminal,** so it runs from the installed app and PAIR can never fully exit. Expect a clear message before anything quits. (Task 4)
2. **The user clicks PAIR in the Dock during the restart.** Expect that click neither to block the update nor to run an app that is being replaced. (Task 5)
3. **The helper itself can't run or keeps failing.** Expect PAIR to start normally after one attempt, never a loop. (Task 5)
4. **The cached download was damaged after it was verified,** or was left by 1.3.1, which never verified it. Expect it to be checked again and deleted. (Task 3)
5. **Another failed attempt follows a successful update.** Expect the kept old app and settings copy from the earlier success to survive. (Task 2)

## File structure

| File | Responsibility |
| --- | --- |
| `services/nvpair-app-updater/record.go` | Record type, atomic durable write, lock |
| `services/nvpair-app-updater/backup.go` | Settings copy and restore |
| `services/nvpair-app-updater/update.go` | Steps, undo and resume, against a `system` interface |
| `services/nvpair-app-updater/system_darwin.go`, `system_other.go` | Real process list, exchange, open; refusal elsewhere |
| `services/nvpair-app-updater/main.go` | `run` and `resume` commands |
| `desktop/src/electron/updater/mac-download.ts` | Verified download and cache check |
| `desktop/src/electron/updater/mac-stage.ts` | First checks and staging |
| `desktop/src/electron/updater/mac-install.ts` | Writes the record, starts the helper, quits |
| `desktop/src/electron/updater/mac-recovery.ts` | Startup handling, confirmation, outcome notice |
| `desktop/src/electron/updater/mac-updater.ts` | Deleted in Task 5 |

Shared on-disk layout, under PAIR's data folder:

```text
app-update/                 0700
  record.json               written by the app once (step "prepared"), then only by the helper
  lock                      held by a live helper
  confirmed.json            written by the new app: {"id","version"}
  handoff.json              written by the app: {"id"}, one startup handoff used
  acknowledged.json         written by the app: {"id"}, outcome already shown
  helper                    copy of nvpair-app-updater, 0700
  <id>/backup/              settings copy
/Applications/.PAIR-update-<id>.app    staged new app; holds the old app after the exchange
```

`<id>` is 16 lowercase hex characters. `record.json`:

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

Steps in order: `prepared`, `waiting-for-exit`, `backing-up`, `swapping`, `opening`, `confirming`, `confirmed`. Undo: `undo-stopping`, `undo-swapping`, `undo-restoring`, `undone`. Other endings: `aborted` (nothing was exchanged), `needs-attention`. The four endings are `confirmed`, `undone`, `aborted` and `needs-attention`. `reason` is empty or one of `did-not-quit`, `backup-failed`, `swap-failed`, `interrupted`, `not-confirmed`, `restore-failed`, `unexpected-app`.

---

### Task 1: Helper records and settings copy

**Files:**
- Create: `services/nvpair-app-updater/{go.mod,go.sum,record.go,backup.go}`
- Test: `services/nvpair-app-updater/{record_test.go,backup_test.go}`

**Interfaces:**
- Produces:
  - `type Record struct` with the JSON fields above; `func (r Record) Ended() bool`
  - `func loadRecord(dir string) (Record, error)`; `func saveRecord(dir string, r Record) error`
  - `func acquireLock(dir string) (release func(), held bool, err error)`; `held` is true when another helper has it
  - `func backupSettings(dataDir, backupDir string) error`; `func restoreSettings(dataDir, backupDir string) error`

- [ ] **Step 1: Write failing record tests**

  - `TestSaveRecordReplacesAtomically`: save twice; the directory holds only `record.json`, mode 0600, with the second step.
  - `TestLoadRecordRefusesUnsafeValues`: each of these errors: schema 2, unknown step, unknown reason, id `../x`, `toVersion` `1.4`, `stagedApp` outside `installedApp`'s folder, `stagedApp` whose name doesn't contain the id, relative `installedApp`.
  - `TestLockIsExclusive`: a second `acquireLock` returns `held == true`; after release it returns `held == false`.

- [ ] **Step 2: Write failing backup tests**

```go
// The complete list, relative to PAIR's data folder.
var settingsPaths = []string{
	"settings.json", "node-id.json", "engine-settings-operations.json",
	"proxy-port.json", "lmstudio-proxy-port.json", "omlx-proxy-port.json", "llamacpp-proxy-port.json",
	"cluster", "configs", "engines", "engine-bin/engine-state.json",
}
```

  - `TestBackupCopiesOnlySettings`: a data folder with every listed path plus `engine-bin/ollama/bin`, `logs/a.log`, `session/x`, `updates/x.dmg`, `workloads-history.json`; the backup holds exactly the listed ones, folders 0700 and files 0600.
  - `TestRestoreReturnsExactSettings`: change one file, delete one, add `cluster/new.json` and a listed file that didn't exist before; after restore, the listed paths equal the originals (contents, modes, absences) and unlisted files are untouched.
  - `TestRestoreCanRepeatAfterInterruption`: stop after each listed path via an injected hook, restore again; same final result every time.
  - `TestIncompleteBackupIsNotRestored`: a backup without its final `complete` marker makes `restoreSettings` error and change nothing.
  - `TestSymlinksAreLeftAlone`: a listed path that is a symlink is neither followed, copied, nor removed on restore.

- [ ] **Step 3: Run in the Linux guest.** `cd services/nvpair-app-updater && go test ./...` Expected: build failure, undefined functions.

- [ ] **Step 4: Implement the functions above.** `saveRecord` writes a temporary file in the same folder, syncs it, renames it and syncs the folder. The lock uses `flock`; `record.go` stays portable by putting it in `lock_unix.go` and a refusing `lock_other.go`. The backup writes a manifest of present, absent and skipped paths, then `complete` last. Restore copies each path to a temporary sibling and renames it into place.

- [ ] **Step 5: Run again,** plus `go vet ./...` and `GOOS=windows go build ./...`. Expected: PASS.

- [ ] **Step 6: Commit** `Add update records and settings copy for app installs`

### Task 2: Helper steps, undo and resume

**Files:**
- Create: `services/nvpair-app-updater/{update.go,system_darwin.go,system_other.go,main.go,README.md}`
- Test: `services/nvpair-app-updater/{update_test.go,system_darwin_test.go}`
- Modify: `services/versions.json` (`"nvpair-app-updater": "1.0.0"`), `services/build.sh`, `services/build.bat`, `services/readme.md`, `services/bom.md`, `desktop/src/shared/constants/modular-binaries.ts`, `desktop/scripts/build/macos/uninstall.sh`, `scripts/wipe-app-data.sh`, `scripts/wipe-app-data.ps1`, `AGENTS.md`, `desktop/README.md`

**Interfaces:**
- Consumes: Task 1.
- Produces: `nvpair-app-updater run --data-dir <dir>` and `nvpair-app-updater resume --data-dir <dir>`. Both read `<dir>/app-update/record.json`. Both exit 0 without doing anything if another helper holds the lock or the record has ended. `--version` prints the version.

```go
type system interface {
	RunningFrom(bundle string) ([]int, error) // processes whose executable is inside bundle
	Swap(a, b string) error                   // atomic exchange, then sync the parent folder
	BundleVersion(bundle string) (string, error)
	Open(bundle string) error
	Terminate(pid int) error
	Kill(pid int) error
	Now() time.Time
	Sleep(time.Duration)
}

func (u *updater) run() error    // from "prepared"
func (u *updater) resume() error // from any step
```

Time limits: old app exit 90 s; confirmation 2 min; new app exit during undo 60 s before `Kill`; check every 200 ms. Use Go's monotonic clock, so a sleeping Mac doesn't use up the 2 minutes. A resumed confirmation gets a fresh 2 minutes.

- [ ] **Step 1: Write failing step tests** with a fake `system` that records calls

  - `TestUpdateConfirms`: the call order is wait, backup, swap, open; the ending is `confirmed`; the staged path now holds the old version and still exists.
  - `TestAppThatWillNotQuitIsNotReplaced`: a process stays for 90 s. No `Swap`, `Terminate` or `Kill`; ending `aborted` / `did-not-quit`; the staged app is deleted. The helper then waits up to 10 more minutes for the exit and calls `Open` once.
  - `TestProcessAppearingAfterBackupBlocksSwap`: `RunningFrom` is empty, then not empty after the backup; waiting resumes and `Swap` isn't called until it is empty again, inside the same 90 s.
  - `TestBackupFailureReopensOldApp`: ending `aborted` / `backup-failed`, then `Open`.
  - `TestSwapFailureReopensOldApp`: ending `aborted` / `swap-failed`, then `Open`.
  - `TestUnconfirmedAppIsUndone`: no `confirmed.json` for 2 min. The order is terminate, swap, restore, record `undone` / `not-confirmed`, open; settings equal the originals; the new app is deleted.
  - `TestWrongConfirmationIsIgnored`: a `confirmed.json` with another id or version doesn't confirm.
  - `TestHungNewAppIsKilledOnlyDuringUndo`: `Kill` happens only after 60 s in `undo-stopping`.
  - `TestRestoreFailureIsReported`: ending `needs-attention` / `restore-failed`; the settings copy is kept; the old app is installed and opened.
  - `TestCleanupHappensOnlyOnSuccess`: files from an earlier success (`.PAIR-update-<old>.app`, `<old>/backup`) survive `aborted` and `undone`, and are deleted on `confirmed`. A `.PAIR-update-notes.txt` in the same folder is never deleted.

- [ ] **Step 2: Write the failing interruption test**

  `TestInterruptedAtEveryPoint`: for each scenario (confirms, never confirms), run once to count the points before and after every record write and every `system` action. Then for each point, stop there, build a new updater on the same folders and call `resume`. After each:

```go
if v := installedVersion(t); v != "1.4.0" && v != "1.4.1" { t.Fatalf("no complete app: %q", v) }
if !rec.Ended() { t.Fatalf("stuck at %s", rec.Step) }
if rec.Step == "confirmed" && installedVersion(t) != "1.4.1" { t.Fatal("confirmed the wrong app") }
if rec.Step == "undone" || rec.Step == "aborted" { requireOldAppAndOriginalSettings(t) }
```

  Resume rules it proves: before `swapping`, the update ends `aborted` / `interrupted`. At `swapping` and `undo-swapping`, the installed app's version decides whether the exchange happened. If it is neither version, the ending is `needs-attention` / `unexpected-app` and no app is moved. Endings are written before the final `Open`, so an opened app never sees an unfinished undo.

- [ ] **Step 3: Write failing macOS tests** in `system_darwin_test.go`: exchange two small folders on APFS; `Swap` with a missing side errors and changes nothing; `RunningFrom` finds a copied `/bin/sleep` started from inside a fake bundle and ignores one outside whose path only shares a prefix (`PAIR.app.old`).

- [ ] **Step 4: Run in the guests.** Linux: `go test ./...`; macOS: the same. Expected: FAIL, undefined `updater` and `system`.

- [ ] **Step 5: Implement.** `Swap` is `unix.RenamexNp(a, b, unix.RENAME_SWAP)`. `RunningFrom` reads `/bin/ps -axwwo pid=,comm=` and covers all users. `BundleVersion` is `/usr/bin/plutil -extract CFBundleShortVersionString raw`. `Open` is `/usr/bin/open <bundle>`. On other systems `main` prints `app updates are supported on macOS only` and exits 1.

- [ ] **Step 6: Add the component to the build.** Add it to `versions.json`, both build scripts (16 components) and `MODULAR_BUNDLED_BINARIES`. Add the process name to the uninstall and wipe scripts, and make `uninstall.sh` remove `/Applications/.PAIR-update-*.app`. Change "15 executables" to 16; the broker still supervises 13 workers. The README states the commands, record format, steps, reasons and time limits.

- [ ] **Step 7: Run** the guest tests on both systems with `-race`, `make verify` and `cd desktop && npm run service-contracts:check`. Expected: PASS.

- [ ] **Step 8: Commit** `Add a helper that exchanges app versions and can undo it`

### Task 3: Verified download

**Files:**
- Create: `desktop/src/electron/updater/mac-download.ts`
- Modify: `desktop/src/electron/updater/index.ts`, `desktop/src/electron/updater/mac-updater.ts` (remove its download code), `desktop/electron.vite.config.ts`
- Test: `desktop/tests/modular/mac-update-download.test.ts`

**Interfaces:**
- Produces:

```ts
export interface MacRelease { version: string; url: string; size: number; sha512: string }
export type MacUpdateReason =
    | 'bad-release' | 'download-failed' | 'checksum' | 'location' | 'disk-space'
    | 'terminal-open' | 'other-process' | 'bad-app' | 'helper-failed'
export class MacUpdateError extends Error { readonly reason: MacUpdateReason }
export function macReleaseFrom(info: UpdateInfo, currentVersion: string, baseUrl: string): MacRelease
export function downloadMacRelease(release: MacRelease, dir: string, onProgress: (percent: number) => void): Promise<string>
export function verifiedCachedDmg(release: MacRelease, dir: string): Promise<string | null>
```

`electron-updater` already reads `latest-mac.yml`, so `info.files` supplies the size and SHA-512. No second parser is needed.

- [ ] **Step 1: Write failing tests** with a loopback server
  - `accepts only the expected disk image`: takes `NVPAIR-Setup-1.4.1-arm64.dmg` from a list that also has the zip. Reason `bad-release` for: no such file, missing size, missing sha512, version `1.4.1-beta`, version `../1`, same version, older version.
  - `keeps a download that matches`: resolves with the final path, and no `.downloading` file is left.
  - `deletes a download that does not match`: one changed byte, one byte short, one byte long. Each rejects with `checksum` and leaves no file.
  - `stops reading past the published size`: an endless response is closed after `size` bytes plus at most one chunk.
  - `gives up on a stalled download`: no data for 60 s (fake timers) rejects with `download-failed` and leaves no file.
  - `refuses redirects to http`: rejects with `download-failed`.
  - `rechecks a cached file`: a changed cached file returns `null` and is deleted. This covers damaged files and files left by 1.3.1.
- [ ] **Step 2: Run** `cd desktop && npx vitest run --project unit tests/modular/mac-update-download.test.ts`. Expected: FAIL, module not found.
- [ ] **Step 3: Implement.** Hash while streaming. Allow `http:` only when the base URL itself is a loopback `http:` address.
- [ ] **Step 4: Add the test-feed constant.** Vite `define` sets `__PAIR_UPDATE_BASE_URL__` from `PAIR_UPDATE_BASE_URL` at build time. The default is `https://github.com/JaredP94/Personal-AI-Router/releases/download`. With an override, `setFeedURL` uses the `generic` provider at that address. The packaged app reads no environment variable. Test: the config rejects any override that isn't loopback, so a release can't point at another server.
- [ ] **Step 5: Connect it in `index.ts`.** Keep the `MacRelease` from the last `update-available` event. Offer **Restart & install** from cache only when `verifiedCachedDmg` returns a path.
- [ ] **Step 6: Run** the test file, `npm run typecheck`, `npm run lint`. Expected: PASS.
- [ ] **Step 7: Commit** `Verify macOS updates against the published checksum`

### Task 4: First checks and staging

**Files:**
- Create: `desktop/src/electron/updater/mac-stage.ts`
- Test: `desktop/tests/modular/mac-update-stage.test.ts`

**Interfaces:**
- Consumes: `MacRelease`, `MacUpdateError`.
- Produces:

```ts
export interface StageHost {
    execPath: string; arch: string; uid: number; applicationsDir: string
    run(command: string, args: string[]): Promise<string> // rejects on non-zero exit
    freeBytes(dir: string): Promise<number>
}
export function checkMacInstall(host: StageHost, release: MacRelease): Promise<void>
export function stageMacApp(host: StageHost, release: MacRelease, dmgPath: string, id: string): Promise<string>
```

- [ ] **Step 1: Write failing check tests**
  - `accepts only the installed app`: reason `location` for `/Volumes/PAIR/PAIR.app`, `~/Applications/PAIR.app`, `/Applications/PAIR 2.app`, an `/AppTranslocation/` path, a symlinked `/Applications/PAIR.app`, an unwritable Applications folder, an app owned by another user, and `arch` `x64`.
  - `needs room for a second copy`: `disk-space` when free space is below the installed app's size × 1.5 + 1 GiB.
  - `names an open terminal`: `ps` lists `/Applications/PAIR.app/Contents/Resources/cli-bin/nvpair-tui`; reason `terminal-open`, and nothing has been quit or copied.
  - `refuses when another user runs PAIR`: a process from the installed app owned by another uid; reason `other-process`.
- [ ] **Step 2: Write failing staging tests** with a fake `run`
  - `stages a good app`: returns `<applicationsDir>/.PAIR-update-<id>.app`; the disk image is mounted read-only with `-nobrowse`, copied with `ditto` and unmounted.
  - `rejects a bad app`: reason `bad-app` for a failed seal check, another app ID, another version, a non-arm64 main executable, and a missing `Contents/Resources/cli-bin/nvpair-ui-broker`. Each time, the staged copy is gone, the image is unmounted and the installed app is unchanged.
  - `reports a disk that fills during the copy`: `ditto` fails; reason `disk-space` when free space is under 100 MiB, otherwise `bad-app`; the partial copy is gone.
  - `removes copies left by a crash`: `.PAIR-update-<id>.app` folders not named in `record.json` are deleted; the one it names is kept.
- [ ] **Step 3: Run** the file. Expected: FAIL, module not found.
- [ ] **Step 4: Implement.** The seal check is `/usr/bin/codesign --verify --deep --strict`. Read ID and version with `/usr/bin/plutil`, and the processor type from the Mach-O header (no `lipo`, which needs developer tools). Don't change extended attributes.
- [ ] **Step 5: Run** the file, typecheck and lint. Expected: PASS.
- [ ] **Step 6: Commit** `Check and stage a new app beside the installed one`

### Task 5: Install, confirm and recover

**Files:**
- Create: `desktop/src/electron/updater/{mac-install.ts,mac-recovery.ts}`
- Delete: `desktop/src/electron/updater/mac-updater.ts`
- Modify: `desktop/src/electron/updater/{index.ts,update-error-message.ts,dev-mock.ts}`, `desktop/src/electron/main.ts`, `desktop/src/shared/types/update.ts` (add phase `'installing'`), `desktop/src/ui/components/ServiceSettings/UpdatesSettings.tsx`
- Test: `desktop/tests/modular/{mac-update-install.test.ts,mac-update-recovery.test.ts}`

**Interfaces:**
- Consumes: Tasks 2 to 4; `readWorkersSnapshot()` from `modular-supervisor.ts`.
- Produces:

```ts
export function installMacUpdate(release: MacRelease): Promise<void>
export type StartupAction = 'continue' | 'exit'
export function handleUnfinishedUpdate(dataDir: string, runningVersion: string): StartupAction
export function confirmUpdateWhenHealthy(readWorkers: () => Promise<WorkerStatus[]>): Promise<void>
export function requiredWorkers(running: WorkerStatus[]): string[]
export function workersReady(required: string[], current: WorkerStatus[]): boolean
export function reportUpdateOutcome(): void
```

- [ ] **Step 1: Write failing install tests**
  - `prepares in order`: check, verify cache, stage, copy helper (0700), write record (0600), start helper detached, `app.quit()`. A failure at any point before the helper starts leaves PAIR running, deletes the staged copy and writes no record.
  - `does not quit if the helper cannot start`: reason `helper-failed`; the record and staged copy are removed. Wait for the child's `spawn` event before quitting.
  - `ignores a second click`: two calls produce one record.
  - `keeps a finished record's files`: preparing again doesn't touch the previous `<id>/backup`.
- [ ] **Step 2: Write failing recovery tests**
  - `continues normally` with no record, an unreadable record, or an ended record.
  - `starts the new app during confirmation`: steps `opening` and `confirming` return `continue` and start `resume` once.
  - `hands over any other unfinished step`: returns `exit`, starts `resume` and writes `handoff.json`. This is also the Dock click during the restart: the live helper holds the lock, so `resume` does nothing and this copy leaves.
  - `never loops`: with `handoff.json` for the same id, returns `continue`, and the outcome shown is `needs-attention`. The same applies if `resume` can't be started.
  - `requires the right workers`: `requiredWorkers` returns the four fixed names plus others that were `running`. `workersReady` is false if a required one is `degraded` or `restarting`, or if one of the four is missing; true if another required one is missing from the list.
  - `confirms once healthy`: checks every 2 s; writes `confirmed.json` only when the running version equals `toVersion` and `workersReady` is true; never writes it when `initializeConnector` failed.
  - `shows each outcome once`: uses `showOverviewMessage`, then writes `acknowledged.json`.
- [ ] **Step 3: Run** both files. Expected: FAIL, modules not found.
- [ ] **Step 4: Implement.** In `main.ts`, call `handleUnfinishedUpdate` right after the single-instance lock, before `migrateAppData()`; on `exit`, call `app.exit(0)`. Start `confirmUpdateWhenHealthy` after `initializeConnector()` succeeds. Follow an unfinished record once a second until it ends, for at most 5 minutes. The normal `before-quit` path does the shutdown; remove the forced 5-second exit.
- [ ] **Step 5: Use this exact copy** (`{v}` is the version)

| Case | Text |
| --- | --- |
| `bad-release` | The update's release information is incomplete. Try again later. |
| `download-failed` | The update couldn't be downloaded. Check your connection and try again. |
| `checksum` | The download didn't match the published checksum and was deleted. Try again. |
| `location` | PAIR can only update itself on Apple Silicon Macs, from the Applications folder, for the user who installed it. |
| `disk-space` | There isn't enough free disk space to update safely. |
| `terminal-open` | Quit `nvpair` in Terminal, then try again. |
| `other-process` | Another user on this Mac is running PAIR. Quit it there, then try again. |
| `bad-app` | The downloaded app failed its checks and wasn't installed. |
| `helper-failed` | The installer couldn't start. PAIR wasn't changed. |
| `confirmed` | PAIR was updated to {v}. |
| `undone` | PAIR {v} didn't start correctly, so the previous version and its settings were restored. If you just changed paired nodes, check them. |
| `aborted` / `did-not-quit` | PAIR didn't quit in time, so it wasn't updated. |
| `aborted`, other | The update was interrupted. PAIR wasn't changed. |
| `needs-attention` | An update didn't finish. The previous app and settings are still on this Mac. See Known issues. |
| phase `installing` | Preparing {v}… |

- [ ] **Step 6: Delete `mac-updater.ts`** and move `cleanOldMacDmgs` into `mac-download.ts`. `rg "xattr -cr|kill -9|hdiutil" desktop/src` should match only `mac-stage.ts`.
- [ ] **Step 7: Run** `npm run test:unit`, `typecheck`, `lint`, `dead-code:check` and `service-contracts:check`. Expected: PASS.
- [ ] **Step 8: Commit** `Install macOS updates through the helper and confirm them`

### Task 6: Prove it in the macOS virtual machine, and document it

**Files:**
- Create: `scripts/test-app-update-mac.sh` (refuses to run unless `sysctl -n kern.hv_vmm_present` is 1)
- Modify: `docs/architecture.mdx`, `docs/known-issues.mdx`, `docs/building.mdx`, `docs/release-readiness.mdx`, `CHANGELOG.md` (Unreleased), `services/VERSIONING.md` if it lists components

**Interfaces:**
- Consumes: two packaged arm64 test builds, versions 1.4.0 and 1.4.1, made with `PAIR_UPDATE_BASE_URL=http://127.0.0.1:18080`, served inside the VM with a generated `latest-mac.yml`. Versions are changed only in a temporary copy of the tree.

- [ ] **Step 1: Write the script.** Each case starts from a fresh 1.4.0 with known settings, and prints `PASS` or `FAIL`, the case name, the ending and the installed version.

| Case | Expected |
| --- | --- |
| Normal update | `confirmed`, 1.4.1, broker answers, settings unchanged, old app kept |
| Changed byte in the disk image | 1.4.0 still running, download gone |
| 1.4.1 re-signed with another app ID; 1.4.1 image containing 1.4.0 | 1.4.0 still running, no staged copy |
| Applications on a small, full test volume | `disk-space` or a clean staging failure |
| Unwritable Applications folder | `location` |
| `nvpair` open in Terminal | `terminal-open`, PAIR still running |
| Old app paused with `SIGSTOP`, resumed after 100 s | `aborted` / `did-not-quit`, 1.4.0 reopens |
| 1.4.1 whose broker exits at once | `undone`, 1.4.0 running, settings restored |
| 1.4.1 that ignores `SIGTERM` | `undone` |
| Helper killed with `SIGKILL` at each recorded step, then PAIR opened | an ending, a running app, no second handoff |
| VM powered off hard in `swapping` and in `confirming` | after boot and opening PAIR, an ending and a running app |
| Second update after a successful one | the first old app is removed only after the second is confirmed |

- [ ] **Step 2: Check macOS prompts.** After a normal update using the real helper, no local network, firewall or app-change prompt appears, and ports answer from the host. Repeat with 1.4.0 first installed from a quarantined disk image, and once more after restarting the VM. The earlier test covered neither.
- [ ] **Step 3: Run it in the VM and save the log** at `.superpowers/sdd/next-release/safe-install-vm.log`. Expected: every case `PASS`. If a prompt appears on update, stop and go back to the owner, as the spec says.
- [ ] **Step 4: Write the docs.** Architecture: the steps and who writes each file. Known issues: how to restore by hand from `/Applications/.PAIR-update-<id>.app` and `app-update/<id>/backup`, the pairing-change limit, and that both files come from the same GitHub release. Building: the test-feed build setting. Release readiness: what was tested, and that no real Mac was. Changelog: 1.3.1 still installs this release with the old method, so the safe install protects updates after it.
- [ ] **Step 5: Run** `make check`, `npm run dead-code:check`, the full Go suites in both guests. Expected: PASS, apart from listed known failures.
- [ ] **Step 6: Commit** `Test safe app installs in a macOS virtual machine`
