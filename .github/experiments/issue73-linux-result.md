<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Issue 73: Linux x64 standalone llmster evidence

The [2026-11-30 hosted Ubuntu 22.04 x64 run](https://github.com/JaredP94/Personal-AI-Router/actions/runs/46400052847/job/141783862092) stopped **before executing vendor or PAIR code**. AVX and AVX2, glibc 2.35, `libatomic.so.1` and `libgomp.so.1` were present. The fixture used a fresh non-root account and no secrets, remote-access step, or artifact uploads.

- The runner built engine-manager 1.5.0 with Go 1.26.11 from clean `v0.10.0` commit `3a0d67892ffe0f4890c1701767c6b3f788d3c179`. Linux x64 build SHA-256: `1a197a11f4c3ce81b5eec24339d71c6b7619992b2cec2311fcb7d14c2e7ee03f`. This is a tagged-source build, not a published asset. The fork's v0.10.0 release publishes only macOS arm64 binaries, not Linux, Windows, or Intel macOS binaries.
- The official HTTPS sidecar and all 1,311,245,055 archive bytes of `0.1.2-1-linux-x64.full` matched the pinned SHA-512. Safe extraction then raised `LinkOutsideDestinationError`: an archive link resolved outside the extraction directory. No claim is made about malicious content or transport tampering. Obtain a supported, contained extraction method or replacement archive from the vendor before any new attempt; do not bypass the guard.
- No additional terms were accepted, no bootstrap/CLI/daemon or manager ran, and no model transfer was attempted. `isDaemon:true`, daemon-owned TCP receive growth, cancellation, the 30-second window, downloaded inventory, and partial-cache behavior all remain unverified.

The earlier macOS `isDaemon:false` desktop pass is separate. The macOS standalone preflight stopped at Gatekeeper and was not retried. This workflow is fork/branch-only, is not a required check, and cannot rerun the recorded push. This draft is for evidence review, not a proposed merge or issue closure.
