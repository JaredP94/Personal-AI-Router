#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Run from the repository root. Shared by hosted CI and release guests.
set -euo pipefail
case ${1:-} in
    modules)
        unformatted=$(gofmt -l services)
        if [[ -n "$unformatted" ]]; then printf '%s\n' "$unformatted"; exit 1; fi
        failed=0
        for mod in services/*/go.mod; do
            dir=${mod%/go.mod}
            [[ "$dir" != services/tests ]] || continue
            echo "==> $dir"
            (cd "$dir" && go vet ./... && go test -count=1 -timeout=5m -v ./...) || failed=1
        done
        [[ $failed == 0 ]] || exit 1
        cd services/nvpair-engine-manager
        go test -race -count=1 -timeout=5m ./...
        go test -race -count=10 -timeout=3m -run '^(TestDownloadExitNotificationKeepsLauncherUnreaped|TestDownloadCleanupDoesNotSignalAfterReap|TestLMSCompletionStopsDownloaderChildAfterLauncherExit|TestRunStopsDownloaderBeforeReturning|TestRunBoundsDownloaderIgnoringSIGTERM|TestRunAcceleratesAlreadyCancelingDownloader|TestRunStopsDownloaderProcessGroup|TestRunStopsDownloaderChildAfterLauncherExit|TestCancelStopsDownloaderChildAfterLauncherExit)$' .
        ;;
    cross-process)
        : "${RUNNER_TEMP:?absolute evidence directory required}"
        cd services/tests
        go test -count=1 -run '^Test(ProcessHelpersRequireIsolation|CommandEnvironmentIsPerTest)$' .
        go vet ./...
        go test -v -count=1 -timeout=15m -json ./... | tee "$RUNNER_TEMP/cross-process.jsonl" | jq --unbuffered -j 'select(.Output != null) | .Output'
        jq -ne 'any(inputs; .Action == "pass" and .Test == "TestBrokerLlamaCPPProxyRoutesOpenAI")' "$RUNNER_TEMP/cross-process.jsonl"
        ;;
    *) echo 'usage: bash scripts/ci/go-checks.sh modules|cross-process' >&2; exit 2 ;;
esac
