# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'ci'))
import macos_guest as guest


class GuestTest(unittest.TestCase):
    def test_refuse_host_rosetta_or_wrong_go(self):
        for machine, model, go in [('arm64', 'Mac16,1', 'go1.26.7'), ('x86_64', 'VirtualMac2,1', 'go1.26.7'),
                                   ('arm64', 'VirtualMac2,1', 'go1.26.8')]:
            with self.subTest(model=model), self.assertRaises(ValueError):
                guest.require_platform('Darwin', machine, model, go)
        guest.require_platform('Darwin', 'arm64', 'VirtualMac2,1', 'go1.26.7')

    def test_cross_process_evidence_counts_skips_and_requires_strict_cases(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'cross-process.jsonl'
            strict = 'TestStrictModelRoutingAcrossProcesses'
            events = [dict(Test=strict, Action='pass'), dict(Test=strict + '/ollama', Action='pass'),
                      dict(Test='TestDiscovery', Action='skip')]
            path.write_text(''.join(json.dumps(e) + '\n' for e in events))
            record = guest.cross_summary(path)
            self.assertTrue(record['strict_ran'])
            self.assertEqual(record['skipped'], ['TestDiscovery'])
            events[1]['Action'] = 'skip'
            path.write_text(''.join(json.dumps(e) + '\n' for e in events))
            self.assertFalse(guest.cross_summary(path)['strict_ran'])

    def test_unrelated_control_checkout_refused(self):
        with self.assertRaises(ValueError):
            guest.require_control('a'*40, 'b'*40)
        guest.require_control('a'*40, 'a'*40)
        guest.require_control(guest.LEGACY, 'b'*40)
