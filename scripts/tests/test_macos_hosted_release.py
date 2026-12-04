# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import os
from pathlib import Path
import subprocess
import unittest

ROOT = Path(__file__).resolve().parents[2]
HEAD = subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=ROOT, text=True).strip()
SCRIPT = ROOT / 'scripts/ci/check-release-runner.sh'


class HostedReleaseTest(unittest.TestCase):
    def check(self, **changes):
        env = dict(os.environ, CANDIDATE=HEAD, IMAGE='macos-15', RUNNER_ARCH='ARM64')
        env.update(changes)
        return subprocess.run(['bash', SCRIPT], cwd=ROOT, env=env, capture_output=True)

    def test_invalid_sha_rejected_before_running_code(self):
        self.assertIn(b'full commit SHA', self.check(CANDIDATE='main').stderr)

    def test_wrong_checkout_rejected(self):
        self.assertIn(b'checkout mismatch', self.check(CANDIDATE='0' * 40).stderr)

    def test_no_intel_or_moving_image(self):
        self.assertIn(b'runner label', self.check(IMAGE='macos-latest').stderr)
        self.assertIn(b'ARM64', self.check(RUNNER_ARCH='X64').stderr)
