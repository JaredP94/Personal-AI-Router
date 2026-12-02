<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# macOS release fallback implementation plan

**Goal:** When hosted Apple Silicon capacity is exhausted, let a maintainer qualify a reviewed release SHA in a disposable guest without giving PRs access to a personal Mac. Routine PR CI stays hosted. No tagging, publishing or branch-protection overrides.

- [x] Extract the module and cross-process commands from `ci.yml` into a shared shell entry point. Preserve module/race deadlines, pipe failure and required routing coverage.
- [x] Test a read-only host eligibility check against simulated GitHub attempts. Require a retry, exact SHA and workflow, named unassigned jobs and acquisition annotations. Reject any attempt with an actual job failure.
- [x] Provide a guest-only entry point that runs both suites, records provenance, logs, skips and exit codes, and refuses stale evidence or a dirty/mismatched checkout. Provide an explicit transition for the pre-extraction 1.1.0 SHA.
- [x] Document the disposable VM lifecycle, offline inputs, network and credential boundaries, evidence handoff and teardown. Validate with unit tests, shell checks and a read-only check of the actual candidate run. Real guest execution requires an approved clean VM image.

**Validation boundary:** Packaging, publication, the first real disposable-guest run and hosted macOS acceptance are not claimed by this tooling change.
