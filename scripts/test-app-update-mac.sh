#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
# Do not move argument parsing or any filesystem work ahead of this gate.
if [[ $(/usr/sbin/sysctl -n kern.hv_vmm_present 2>/dev/null) != 1 ]]; then
    echo 'REFUSED: expected kern.hv_vmm_present=1 (disposable macOS VM only)' >&2
    exit 2
fi
set -euo pipefail
umask 077
usage() {
    printf '%s\n' \
        'Usage inside a disposable arm64 macOS VM, from its logged-in admin desktop:' \
        '  test-app-update-mac.sh [--reuse-test-vm] BUILDS [CASE ...]' \
        '  test-app-update-mac.sh [--reuse-test-vm] BUILDS prepare CASE' \
        '  test-app-update-mac.sh --reuse-test-vm BUILDS verify CASE' \
        '  test-app-update-mac.sh --list' \
        '' \
        'BUILDS is the images folder made by task-6-build.sh. No case list means all' \
        'non-reboot cases. Use a desktop Terminal (or SSH with a TTY, with someone' \
        'watching the VM desktop). Run in an isolated disposable VM with no PAIR' \
        'app/data and no other installations or privileged setup in progress.' \
        'Keep a VM snapshot. Run sudo -v before disk-space, location or' \
        'kill-needs-attention: they temporarily reserve APFS space or change' \
        'ownership of a test bundle. Run them separately if sudo may expire.' \
        'Reuse verifies only the app, data and stage named by a saved prepare.' \
        'A failed case or verify stops the batch, releases its test resources and' \
        'keeps the app, stages and data at the printed paths for inspection.' \
        'The next run refuses until you reset the disposable VM (e.g. restore the' \
        'clean snapshot). Do not rename/remove bundles or test state to bypass it.' \
        '' \
        'For power-swapping and power-confirming: run prepare and wait for READY.' \
        'Use hard power off in the hypervisor (not macOS Shut Down/Restart). Do not' \
        'interrupt the script first. Power on, log into the same desktop user, and' \
        'run verify with the same builds/case. Do not open PAIR before verify; it' \
        'opens PAIR with no arguments and checks recovery itself.' \
        'For reboot: run prepare; after READY and command exit, restart normally,' \
        'log in, and run verify. This checks successful 1.4.1 again after reboot.' \
        '' \
        'For normal, quarantine and reboot, watch the desktop during the update' \
        'and verify the guest ports from the host when prompted. An unexpected' \
        'local network, firewall or app-change prompt: stop and report it, do not' \
        'approve it. For a quarantined FIRST launch only, use the normal macOS' \
        'Open Anyway approval if needed; never remove quarantine to pass the test.' \
        'The real preload/IPC is exercised; clicking Restart & install is not.'
}
case ${1:-} in
    -h|--help) usage; exit 0 ;;
    --list)
        printf '%s\n' normal changed-byte wrong-id wrong-version disk-space location terminal-open \
            old-resumed old-force-quit broker-exit blank-new-app hung-new-app second-update quarantine \
            kill-{prepared,waiting-for-exit,backing-up,swapping,opening,confirming,confirmed,undo-stopping,undo-swapping,undo-restoring,undone,aborted,needs-attention} \
            'prepare/verify only: power-swapping power-confirming reboot'
        exit 0 ;;
esac
[[ $(/usr/bin/uname -m) == arm64 && $EUID != 0 && $(/usr/bin/stat -f %u /dev/console) == "$EUID" ]] || {
    echo 'REFUSED: expected an ordinary arm64 user with the active desktop' >&2; exit 2;
}
reuse=no
if [[ ${1:-} == --reuse-test-vm ]]; then reuse=yes; shift; fi
[[ $# -ge 1 ]] || { usage >&2; exit 2; }
builds=$(cd -- "$1" && pwd -P)
shift
state="$HOME/.pair-app-update-vm-test"
app=/Applications/PAIR.app
data="$HOME/Library/Application Support/Nvidia Corporation/Personal AI Router"
legacy="$HOME/Library/Application Support/NVIDIA Corporation/PAIR"
if [[ -e $legacy || -L $legacy ]]; then
    echo 'REFUSED: preexisting legacy PAIR data could be migrated' >&2; exit 2
fi
if [[ -e $app || -L $app || -e $data || -L $data ]]; then
    if [[ $reuse != yes || -L $state || -L $state/active.json || ! -O $state || ! -O $state/active.json || ! -f $state/active.json || -L $app || -L $data ]]; then
        echo 'REFUSED: PAIR app or data exists and was not created by this test' >&2; exit 2
    fi
fi
[[ ! -L $state ]] || { echo 'REFUSED: test state is a symlink' >&2; exit 2; }
if [[ -e $state/reset-required || -L $state/reset-required ]]; then
    echo 'REFUSED: inspect the preserved files and reset the VM' >&2; exit 2
fi
for staged in /Applications/.PAIR-update-*; do
    [[ -e $staged || -L $staged ]] || continue
    if [[ $reuse != yes || ${1:-} != verify ]]; then
        echo 'REFUSED: preexisting stage; inspect the preserved files and reset the VM' >&2; exit 2
    fi
    # The driver checks the exact stage in the saved prepare state before using it.
done
image="$builds/NVPAIR-Setup-1.4.0-arm64.dmg"
[[ -f $image ]] || { echo 'REFUSED: missing 1.4.0 baseline image' >&2; exit 2; }
[[ -f $builds/NVPAIR-Setup-1.4.1-blank-arm64.dmg ]] || { echo 'REFUSED: missing 1.4.1-blank image' >&2; exit 2; }
scratch=$(mktemp -d "${TMPDIR:-/tmp}/pair-update-vm.XXXXXXXX")
mount="$scratch/mount"
mkdir "$mount"
driver=
cleanup() {
    if [[ $(/usr/bin/stat -f %d "$mount") != "$(/usr/bin/stat -f %d "$scratch")" ]]; then
        if ! /usr/bin/hdiutil detach "$mount" && ! /usr/bin/hdiutil detach -force "$mount"; then
            printf 'CLEANUP FAILED driver mount %s; driver scratch kept at %s\n' "$mount" "$scratch" >&2
            return 1
        fi
    fi
    /bin/rm -rf -- "$scratch" || { printf 'CLEANUP FAILED driver scratch %s\n' "$scratch" >&2; return 1; }
}
interrupt() {
    trap '' INT TERM HUP
    if [[ -n $driver ]]; then
        kill -s "$1" "$driver" 2>/dev/null || true
        # Let the driver release its resources while its process scanner still exists.
        wait "$driver" || true
    fi
    exit "$2"
}
trap 'cleanup || exit 1' EXIT
trap 'interrupt INT 130' INT
trap 'interrupt TERM 143' TERM
trap 'interrupt HUP 129' HUP
/usr/bin/hdiutil attach -quiet -readonly -nobrowse -noautoopen -mountpoint "$mount" "$image"
/usr/bin/codesign --verify --deep --strict "$mount/PAIR.app"
/usr/bin/ditto "$mount/PAIR.app" "$scratch/Driver.app"
/usr/bin/hdiutil detach -quiet "$mount"
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
# Preserve the desktop terminal as the background child's stdin for operator prompts.
exec 3<&0
ELECTRON_RUN_AS_NODE=1 "$scratch/Driver.app/Contents/MacOS/PAIR" \
    "$here/test-app-update-mac.cjs" "$builds" "$scratch" "$state" "$reuse" "$@" <&3 &
driver=$!
exec 3<&-
wait "$driver"
