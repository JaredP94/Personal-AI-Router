<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Package A: Proxy guardrails implementation plan

> **For agentic workers:** Use `superpowers:subagent-driven-development` or `superpowers:executing-plans` to implement task-by-task. Check off verified steps only.

**Goal:** Reject oversized or incomplete buffered requests before dispatch, and ensure terminal peer ingress can be configured to forward only to a local engine.

**Architecture:** Keep four supervised proxies. Put identical admission rules in `services/shared/proxyguard`; HTTP status, JSON-RPC replies and request notifications belong to the existing worker handlers. Do not introduce another worker, dependency or wire method.

**Tech stack:** Go standard library, existing Go module/test infrastructure, desktop contract generator.

**Spec:** [Selective ports, Package A](../specs/2026-12-01-upstream-1.1.1-selective-ports-design.md#a-bound-requests-and-constrain-local-engine-targets-first-patch). Packages B–E are independent follow-ups and are not in this plan.

## Global constraints

- **32 MiB = 33,554,432 bytes, inclusive** on the buffered `handleHTTP` path for every route; no new cap on streaming terminal ingress, model weights or response bodies.
- Plaintext ingress, pinned-peer admission, manual *Engine only* routes, CORS, request IDs, relay protocol v2 and oMLX credentials retain their existing semantics. No payload bytes, credentials or raw read errors in diagnostics.
- Keep `node/set-local-backend` wire spelling and success result. No DNS lookup when deciding if a host is loopback.
- All worker paths below prefixed by `P/` apply to each of `services/ollama-proxy`, `services/lmstudio-proxy`, `services/omlx-proxy` and `services/llamacpp-proxy`.

## Review focus

1. An unknown or inaccurate declared length must not bypass the byte count (Task 1).
2. A reader can return bytes and a non-EOF error together. None of those bytes may be forwarded (Task 1).
3. Non-JSON input within the limit is not itself a read failure; preserve bytes for ordinary passthrough (Task 1).
4. An invalid replacement must leave the previous target intact; a subsequent legitimate clear must still work (Task 2).
5. `localhost` must become a literal before dialing; a remote *Engine only* entry is not the same thing as a local ingress target (Task 2).

## Task 1: Bound the replay buffer and reject partial requests

**Files:** create `services/shared/proxyguard/body.go` and `body_test.go`; modify `P/proxy.go`; add `P/request_guard_test.go`. Update `P/README.md`, `docs/getting-started.mdx`, `CHANGELOG.md` (Unreleased), and `services/versions.json` with the first compiled change.

- [ ] **Red — shared policy.** In `TestReadBodyBoundaries`, use an 8-byte test limit and counting `io.ReadCloser`: 0/7/8 succeed byte-for-byte; 9 or more returns `ErrBodyTooLarge`, nil bytes and at most 9 bytes consumed. Check close on success and failure; nil body succeeds. Assert `MaxBufferedBodyBytes == 32<<20`. In `TestReadBodyInterrupted`, return bytes and a sentinel read error in the same call; assert error and nil bytes. Run `(cd services/shared && go test ./proxyguard -count=1)` and record the expected initial failure.
- [ ] **Green — shared policy.** Implement `ReadBody(body io.ReadCloser, limit int64) ([]byte, error)` for the known nonnegative limits above, using a bounded read of `limit+1` and closing the body. Export `MaxBufferedBodyBytes` and `ErrBodyTooLarge`. Test again.
- [ ] **Red — worker wiring.** For each worker, `TestBufferedRequestRejectedBeforeDispatch`: use `httptest` and an in-memory codec recorder. Exercise an interrupted read and an oversize declared request (a small reader is sufficient if the handler rejects a known oversize length up front). Assert 400/413 respectively, JSON content type and `error`, `nosniff`, existing CORS, one `proxy/request` with the request ID/status/target `rejected`, no start/workload, and zero fixture-engine calls. Pin unknown-length behavior in the shared reader; exercise it through a worker with an internal limit-taking helper and a small limit, not a production-sized upload. Also test malformed JSON within bounds still passes through a control route byte-for-byte, and small valid inference still replays unchanged on a pre-commit retry using existing fixtures (oMLX's existing opt-in usage rewrite excepted). Run each new worker test against the old handler and record the expected failure.
- [ ] **Green — worker wiring.** Change `bufferBodyAndModel` to return `([]byte, string, error)` using the shared capped reader. Known length over the limit may be rejected early, closing the body; always count actual bytes otherwise. Parse `model` only on success. For early failures in `handleHTTP`, reuse the allocated ID, call `cors.Apply`, return either `{"error":"request body exceeds 32 MiB limit"}` or `{"error":"could not read request body"}`, and notify once. Return before oMLX rewriting, tracing, reservations or forwarding. No retry on cancellation or partial input. Confirm tests pass in all four workers.
- [ ] **Document and commit.** Describe the scope and large multimodal request impact. Keep this a single Package A PR; bump all four proxy components once per PR per `services/VERSIONING.md`, noting the first externally visible limit in Unreleased. Run `git diff --check`, stage the task files, `git commit -s`.

## Task 2: Validate local targets at the receiving worker

**Files:** create `services/shared/proxyguard/host.go` and `host_test.go`; modify `P/ingress.go`, `P/proxy.go`, `P/ingress_test.go`, `P/README.md` and the Unreleased entry. Use `services/tests/secure_inference_test.go` for cross-process behavior if existing coverage only proves the success path. Do not edit the generated services API by hand.

- [ ] **Red — host identity.** `TestLoopbackHost`: `""` and ASCII case-insensitive `localhost` → `127.0.0.1`; `127.0.0.2` and `::1` → usable loopback literals. Refuse non-loopback IPs, unspecified addresses, non-local hostnames and host:port or URL input. A host field contains a literal, not a bracketed URL authority. Test with strings only; no DNS or network targets. Run `(cd services/shared && go test ./proxyguard -run TestLoopbackHost -count=1)` and confirm red.
- [ ] **Green — host identity.** Implement `LoopbackHost(host string) (string, bool)`. Normalize the default and localhost first, otherwise parse the literal using `net/netip`, unmap IPv4-mapped literals and require an unzoned loopback address. Return a literal suitable for `net.JoinHostPort`.
- [ ] **Red — receiver behavior.** `TestSetLocalBackendValidatesBeforeReplacing` in each worker: via the existing message handler, set a valid target, replace it with `localhost`, reject an invalid update (`-32602`, unchanged previous target), then clear with healthy=false and separately port=0; assert no forwarding target after each clear. Verify an invalid host is not ignored just because healthy=false. Keep existing separately configured manual-node and oMLX auth tests. Add a local stdio fixture checking the same RPC rejection across the actual process boundary without contacting the invalid destination. Run targeted tests; record the initial failure.
- [ ] **Green — receiver behavior.** Make `setLocalBackend(b localBackend) error` normalize/validate before the state lock and store only on success. `handleMessage` returns `-32602` with a static validation error, never logs the invalid update as successful, and retains the current success reply. Leave the broker producer, `handleClusterIngress`, oMLX credential handling and manual address paths unchanged. Rerun receiver and manual-node tests.
- [ ] **Document, verify and commit.** Describe host validation in each proxy method reference. Run the contract check and use `npm run service-contracts:write` only if generation is required. Run the gates below and inspect all skips. Commit with `git commit -s`; do not publish or claim two-node qualification.

## Verification gates

- Run `go test -count=1 ./...` from `services/shared` and from each of the four proxy modules. For the cross-process fixture, build the local service binaries per `services/readme.md` and run the relevant test from `services/tests`; report a missing prerequisite as untested.
- Run `node scripts/spdx-headers.mjs`, `git diff --check`, and `(cd desktop && npm run service-contracts:check)`. Confirm only the intended binary versions move and installer/product remain synchronized. Compare the final diff to Package A, not the entire roadmap.
- Record fresh, separate red/green results; existing baseline passes are not evidence of either fix. Live pairing/inference and release packaging are outside this patch's automated evidence.
