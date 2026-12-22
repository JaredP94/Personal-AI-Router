#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail
die() { echo "$*" >&2; exit 1; }
[[ ${CANDIDATE:-} =~ ^[0-9a-f]{40}$ ]] || die 'expected a full commit SHA'
[[ $(git rev-parse HEAD) == "$CANDIDATE" ]] || die 'candidate checkout mismatch'
case ${IMAGE:-} in macos-15|macos-26) ;; *) die 'unsupported runner label';; esac
[[ ${RUNNER_ARCH:-} == ARM64 && $(uname -s) == Darwin && $(uname -m) == arm64 ]] || die 'expected native macOS ARM64 runner'
version=$(sw_vers -productVersion)
[[ ${version%%.*} == "${IMAGE#macos-}" ]] || die 'macOS major does not match runner label'
[[ $(go env GOVERSION) == go1.26.7 && $(go env GOHOSTARCH) == arm64 && $(go env GOARCH) == arm64 ]] || die 'unexpected Go toolchain'
printf 'Candidate: %s\nImage: %s (%s, build %s)\nGo: %s\n' "$CANDIDATE" "$IMAGE" "$version" "$(sw_vers -buildVersion)" "$(go version)"
