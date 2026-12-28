# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Run bounded native Go cases and require exactly one run and pass per case."""

import json
import os
from pathlib import Path
import platform
import re
import subprocess
from collections import Counter

SUITES = {
    "broker": (
        "services/tests",
        (
            "isolation",
            (
                "TestProcessHelpersRequireIsolation",
                "TestCommandEnvironmentIsPerTest",
                "TestCommandEnvironmentIsPerTest/first",
                "TestCommandEnvironmentIsPerTest/second",
            ),
        ),
        (
            "worker-restart",
            (
                "TestBrokerCrashSurfacingAndRestart",
                "TestManualPairIntentSurvivesWorkerRestartWithoutPairEndpoint",
            ),
        ),
    ),
    "engine": (
        "services/nvpair-engine-manager",
        (
            "engine-lifecycle",
            (
                "TestRunStopsDownloaderProcessGroup",
                "TestCancelStopsDownloaderChildAfterLauncherExit",
                "TestWindowsE2EStdinCloseAfterRefusedStart",
                "TestLMSCommandCancellationRequiresConfirmation",
                "TestLMSCommandCancellationRequiresConfirmation/confirmed",
                "TestLMSCommandCancellationRequiresConfirmation/unconfirmed",
                "TestWindowsEngineLifecycleRefusesChanges",
                "TestWindowsCommandLauncherJobOwnership",
                "TestWindowsCommandLauncherJobOwnership/default-launch",
                "TestWindowsCommandLauncherJobOwnership/private-launch",
                "TestWindowsCommandChildOwnership",
                "TestWindowsCommandChildOwnership/owned-child-exits-on-job-close",
                "TestWindowsCommandChildOwnership/command-daemon-survives-job-close",
            ),
        ),
    ),
}


def check_results(lines, expected):
    """Reject omitted, skipped, failed, duplicate, or unintended test cases."""
    actual = {}
    package_terminals = Counter()
    for line in lines:
        event = json.loads(line)
        action = event["Action"]
        if "Test" in event and action in {"run", "pass", "skip", "fail"}:
            actual.setdefault(event["Test"], Counter())[action] += 1
        elif "Test" not in event and action in {"pass", "skip", "fail", "build-fail"}:
            package_terminals[action] += 1
        if action in {"output", "build-output"}:
            print(event["Output"], end="", flush=True)

    errors = []
    for name in expected:
        events = actual.get(name, {})
        if events != {"run": 1, "pass": 1}:
            errors.append(f"{name}: expected one run and pass, got {dict(events)}")
    for name in sorted(actual.keys() - set(expected)):
        errors.append(f"{name}: unexpected test, got {dict(actual[name])}")
    if package_terminals != {"pass": 1}:
        errors.append(f"expected one package pass, got {dict(package_terminals)}")
    return errors


def run_group(directory, artifacts, name, tests):
    top_level = [re.escape(test) for test in tests if "/" not in test]
    result_file = artifacts / f"{name}.jsonl"
    stderr_file = artifacts / f"{name}.stderr.txt"
    command = ["go", "test", "-json", "-count=1", "-timeout=5m", "-run",
               "^(" + "|".join(top_level) + ")$", "."]
    print(f"Running {command} in {directory}", flush=True)
    with result_file.open("wb") as output, stderr_file.open("wb") as stderr:
        exit_code = subprocess.run(command, cwd=directory, stdout=output, stderr=stderr).returncode
    print(stderr_file.read_text(encoding="utf-8", errors="replace"), end="")
    with result_file.open(encoding="utf-8") as events:
        errors = check_results(events, tests)
    if exit_code != 0:
        errors.insert(0, f"go test exited {exit_code}")
    if errors:
        raise SystemExit("\n".join(errors))
    print(f"Confirmed run and pass for all {len(tests)} expected test cases.")


def main():
    suite = os.environ["PAIR_SUITE"]
    artifacts = Path(os.environ["RUNNER_TEMP"]) / f"pair-windows-{suite}"
    artifacts.mkdir()
    metadata = {
        "tested_sha": subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip(),
        "event_sha": os.environ["GITHUB_SHA"],
        "pr_head_sha": os.getenv("PAIR_PR_HEAD_SHA") or None,
        "runner_os": os.environ["RUNNER_OS"],
        "runner_arch": os.environ["RUNNER_ARCH"],
        "runner_environment": os.environ["RUNNER_ENVIRONMENT"],
        "runner_image": os.getenv("ImageVersion"),
        "os_version": platform.platform(),
        "go_version": subprocess.check_output(["go", "version"], text=True).strip(),
        **json.loads(subprocess.check_output(
            ["go", "env", "-json", "GOOS", "GOARCH", "GOHOSTOS", "GOHOSTARCH"], text=True
        )),
        "suite": suite,
    }
    evidence = json.dumps(metadata, indent=2) + "\n"
    (artifacts / "environment.json").write_text(evidence, encoding="utf-8")
    print(evidence, flush=True)
    if metadata["tested_sha"] != metadata["event_sha"]:
        raise SystemExit("checkout does not match the event SHA")
    if (platform.system(), metadata["runner_os"], metadata["runner_arch"],
        metadata["runner_environment"], metadata["GOOS"], metadata["GOARCH"],
        metadata["GOHOSTOS"], metadata["GOHOSTARCH"]) != (
        "Windows", "Windows", "X64", "github-hosted", "windows", "amd64", "windows", "amd64"
    ):
        raise SystemExit("validation requires a GitHub-hosted native Windows x64 runner")

    directory, *groups = SUITES[suite]
    for name, tests in groups:
        run_group(directory, artifacts, name, tests)


if __name__ == "__main__":
    main()
