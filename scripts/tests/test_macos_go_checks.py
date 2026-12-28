# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Exercise the hosted/guest entry point without starting engines or running discovery."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / 'ci/go-checks.sh'


class GoChecksTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        for module in ('tests', 'shared', 'nvpair-engine-manager'):
            directory = self.root / 'services' / module
            directory.mkdir(parents=True)
            (directory / 'go.mod').touch()
        self.env = dict(os.environ, PATH=str(self.root) + os.pathsep + os.environ['PATH'], RUNNER_TEMP=str(self.root))
        self.command('go', '''printf '%s %s\\n' "${PWD##*/}" "$*" >> "$RUNNER_TEMP/calls"
case " $* " in *' -json '*) printf '%s\\n' "$FRAME"; exit "$GO_EXIT";; esac
''')
        self.command('gofmt', 'exit 0\n')

    def command(self, name, script):
        p = self.root / name
        p.write_text('#!/bin/sh\n' + script)
        p.chmod(0o755)

    def run_job(self, *job, **env):
        return subprocess.run(['bash', SCRIPT, *job], cwd=self.root, env={**self.env, **env},
                              capture_output=True, text=True).returncode

    def test_hosted_modules_exclude_engine_manager_and_cross_process(self):
        self.assertEqual(self.run_job('hosted-modules'), 0)
        self.assertEqual((self.root / 'calls').read_text().splitlines(), [
            'shared vet ./...',
            'shared test -count=1 -timeout=5m -v ./...',
        ])

    def test_hosted_engine_manager_phases(self):
        for phase, call in (
            ('vet', 'vet ./...'),
            ('plain', 'test -count=1 -timeout=18m -v ./...'),
            ('race', 'test -race -count=1 -timeout=20m ./...'),
            ('downloader', 'test -race -count=10 -timeout=6m -run '),
        ):
            with self.subTest(phase=phase):
                calls = self.root / 'calls'
                calls.unlink(missing_ok=True)
                self.assertEqual(self.run_job('engine-manager', phase), 0)
                first, = calls.read_text().splitlines()
                self.assertTrue(first.startswith('nvpair-engine-manager ' + call), first)
                if phase == 'downloader':
                    self.assertIn('TestDownloadExitNotificationKeepsLauncherUnreaped', first)
                    self.assertIn('TestCancelStopsDownloaderChildAfterLauncherExit)$ .', first)

    def test_suite_failure_or_missing_required_coverage_not_green(self):
        for package, action, code, passed in [('tests', 'pass', '0', True), ('tests', 'skip', '0', False),
                                               ('tests', 'pass', '1', False), ('tests/other', 'pass', '0', False)]:
            with self.subTest(package=package, action=action, code=code):
                frame = json.dumps(dict(Action=action, Package=package, Test='TestBrokerLlamaCPPProxyRoutesOpenAI'))
                calls = self.root / 'calls'
                calls.unlink(missing_ok=True)
                rc = self.run_job('cross-process', FRAME=frame, GO_EXIT=code)
                self.assertEqual(rc == 0, passed)
                self.assertEqual((self.root / 'cross-process.jsonl').read_text().strip(), frame)
                self.assertEqual(calls.read_text().splitlines(), [
                    'tests test -count=1 -run ^Test(ProcessHelpersRequireIsolation|CommandEnvironmentIsPerTest)$ .',
                    'tests vet ./...',
                    'tests test -v -count=1 -timeout=15m -json ./...',
                ])
