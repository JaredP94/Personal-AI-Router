#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Run from the repository root. Shared by hosted CI and release guests.
set -euo pipefail

downloader_checks() {
    go test -race -count=10 "-timeout=$1" -run '^(TestDownloadExitNotificationKeepsLauncherUnreaped|TestDownloadCleanupDoesNotSignalAfterReap|TestLMSCompletionStopsDownloaderChildAfterLauncherExit|TestRunStopsDownloaderBeforeReturning|TestRunBoundsDownloaderIgnoringSIGTERM|TestRunAcceleratesAlreadyCancelingDownloader|TestRunStopsDownloaderProcessGroup|TestRunStopsDownloaderChildAfterLauncherExit|TestCancelStopsDownloaderChildAfterLauncherExit)$' .
}

usage() {
    echo 'usage: bash scripts/ci/go-checks.sh modules|hosted-modules|cross-process|engine-manager {vet|plain|race|downloader}' >&2
    exit 2
}

case ${1:-} in
    modules|hosted-modules)
        unformatted=$(gofmt -l services)
        if [[ -n "$unformatted" ]]; then printf '%s\n' "$unformatted"; exit 1; fi
        failed=0
        for mod in services/*/go.mod; do
            dir=${mod%/go.mod}
            [[ "$dir" != services/tests ]] || continue
            [[ "$1" != hosted-modules || "$dir" != services/nvpair-engine-manager ]] || continue
            echo "==> $dir"
            (cd "$dir" && go vet ./... && go test -count=1 -timeout=5m -v ./...) || failed=1
        done
        [[ $failed == 0 ]] || exit 1
        if [[ "$1" == modules ]]; then
            cd services/nvpair-engine-manager
            go test -race -count=1 -timeout=5m ./...
            downloader_checks 3m
        fi
        ;;
    engine-manager)
        cd services/nvpair-engine-manager
        # The slower guest took about 9 min plain and 9 min with race; allow roughly twice that.
        case ${2:-} in
            vet) go vet ./... ;;
            plain) go test -count=1 -timeout=18m -v ./... ;;
            race) go test -race -count=1 -timeout=20m ./... ;;
            downloader) downloader_checks 6m ;;
            *) usage ;;
        esac
        ;;
    cross-process)
        : "${RUNNER_TEMP:?absolute evidence directory required}"
        cd services/tests
        go test -count=1 -run '^Test(ProcessHelpersRequireIsolation|CommandEnvironmentIsPerTest)$' .
        go vet ./...
        go test -v -count=1 -timeout=15m -json ./... | tee "$RUNNER_TEMP/cross-process.jsonl" | jq --unbuffered -j 'select(.Output != null) | .Output'
        jq -ne 'any(inputs; .Action == "pass" and .Test == "TestBrokerLlamaCPPProxyRoutesOpenAI")' "$RUNNER_TEMP/cross-process.jsonl"
        ;;
    *) usage ;;
esac
