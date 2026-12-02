# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import copy
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'ci'))
import macos_capacity as gate


class CapacityTest(unittest.TestCase):
    sha = 'a' * 40

    def attempt(self, n):
        run = dict(id=22, head_sha=self.sha, status='completed', path='.github/workflows/ci.yml', run_attempt=n)
        jobs = [dict(name=name, id=i+1, head_sha=self.sha, status='completed', conclusion='cancelled', runner_id=0,
                     runner_name='', steps=[], messages=['The job was not acquired by Runner of type hosted even after multiple attempts'])
                for i, name in enumerate(('Go modules (macos-15)', 'Cross-process tests (macos-15)'))]
        jobs.extend(dict(name=name, head_sha=self.sha, status='completed', conclusion='success')
                    for name in ('Desktop checks', 'SPDX headers', 'Go modules (ubuntu-latest)', 'Cross-process tests (ubuntu-latest)'))
        return dict(run=run, jobs=jobs)

    def test_only_after_retry(self):
        with self.assertRaises(ValueError):
            gate.validate(self.sha, 22, [self.attempt(1)])
        self.assertTrue(gate.validate(self.sha, 22, [self.attempt(1), self.attempt(2)]))

    def test_fail_closed(self):
        for field, value in [('steps', [{'name': 'setup'}]), ('runner_id', 7), ('messages', ['cancelled by user']),
                             ('head_sha', 'b'*40), ('conclusion', 'failure'), ('status', 'queued')]:
            with self.subTest(field=field):
                a = self.attempt(1)
                a['jobs'][0][field] = value
                with self.assertRaises(ValueError):
                    gate.validate(self.sha, 22, [a, self.attempt(2)])

    def test_retry_must_be_for_the_same_job(self):
        first, second = self.attempt(1), self.attempt(2)
        first['jobs'][0]['conclusion'] = second['jobs'][1]['conclusion'] = 'success'
        with self.assertRaises(ValueError):
            gate.validate(self.sha, 22, [first, second])

    def test_competing_run_refused(self):
        with self.assertRaises(ValueError):
            gate.require_single_run(22, {'total_count': 2, 'workflow_runs': [{'id': 22}, {'id': 23}]})

    def test_missing_unrelated_check(self):
        a = self.attempt(2)
        a['jobs'] = [j for j in a['jobs'] if j['name'] != 'Desktop checks']
        with self.assertRaises(ValueError):
            gate.validate(self.sha, 22, [self.attempt(1), a])

    def test_missing_duplicate_wrong_run_or_already_green(self):
        for mode in ('missing', 'duplicate', 'green', 'workflow', 'old_attempt'):
            a = self.attempt(2)
            if mode == 'missing': a['jobs'].pop(0)
            if mode == 'duplicate': a['jobs'].append(copy.copy(a['jobs'][0]))
            if mode == 'green':
                for j in a['jobs']: j['conclusion'] = 'success'
            if mode == 'workflow': a['run']['path'] = 'other'
            if mode == 'old_attempt': a['run']['run_attempt'] = 1
            with self.subTest(mode=mode), self.assertRaises(ValueError):
                gate.validate(self.sha, 22, [self.attempt(1), a])
