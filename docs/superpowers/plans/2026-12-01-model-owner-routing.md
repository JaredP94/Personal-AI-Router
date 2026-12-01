<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Model-owner routing implementation plan

> Execute natively, test-first, with independent Claude review of the complete diff.

**Goal:** Make Responses creation and Ollama model inspection reach the right owner. **Spec:** [Package C](../specs/2026-12-01-upstream-1.1.1-selective-ports-design.md#c-model-owner-routing-and-client-readable-errors).

**Architecture:** Keep selection, retry, commitment, workload identity and optional payload consent in the existing Go proxies. Separate “needs a model owner” from “is inference.” No new wire methods, engine capability claims, response translation, model downloads or affinity formats.

**Review focus:** method/path lookalikes remain passthrough; a model-less request does not create a job; an oMLX Responses request stays byte-identical; digest-qualified Ollama IDs remain distinct; local JSON errors do not replace engine errors or preflights.

- [x] **Responses and JSON errors.** Run a shared in-process HTTP conformance test from all four proxy modules: non-owner skipped, stale owner retried, JSON/SSE unchanged, one workload identity and terminal, model-less no workload, 502 JSON/no-sniff with CORS. Test disconnect after commitment. Watch failure; register POST creation, exclude Responses from oMLX body rewriting, and correct the local no-node branch. Preserve existing error strings and rejection totals. Leave existing affinity metrics definitions alone unless their documented contract requires a change.
- [x] **Ollama inspection.** Add tests for named/legacy/unnamed lookup, stale-owner 404, exact digest references and canonical tag identities in eligibility and model lists. Watch failures. Parse the `name` fallback only on `POST /api/show`, reuse candidate filtering and 404 retry but never inference reservation or workloads. Preserve wire IDs and the first advertised record in candidate order.
- [x] **Delivery.** Update the four proxy references and client docs, Unreleased changelog, and per-proxy MINOR versions (new inference API behavior). Keep product/installer at 3.1.2 pending release prep. Run the four proxy suites, shared tests, focused race checks, contracts and SPDX. Use only test engines; record live-engine qualification separately. Commit signed off and dispatch the requested read-only review.
