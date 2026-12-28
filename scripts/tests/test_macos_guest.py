# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import io
import json
from contextlib import redirect_stdout
import signal
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'ci'))
import macos_guest as guest


PARTS = [
    (('hosted-modules',), 20 * 60),
    (('engine-manager', 'vet'), 5 * 60),
    (('engine-manager', 'plain'), 20 * 60),
    (('engine-manager', 'race'), 22 * 60),
    (('engine-manager', 'downloader'), 8 * 60),
    (('cross-process',), 20 * 60),
]


class GuestTest(unittest.TestCase):
    def run_guest(self, failure=0, unexpected_skip_phase=None, *, evidence_fault=None,
                  fault_after=('cross-process',), extra_events=(), strict_package='tests',
                  cross_tail='complete', group_error=None, unreapable=False):
        sha = 'a' * 40
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            evidence, proof = root / 'evidence', root / 'proof.json'
            proof.write_text(json.dumps(dict(repository=guest.REPO, sha=sha, run_id=42,
                                              workflow_runs={}, attempts=[])))
            commands = {
                ('git', 'rev-parse', '--show-toplevel'): guest.CONTROL,
                ('git', 'rev-parse', 'HEAD'): sha,
                ('git', 'status', '--porcelain', '--untracked-files=all', '--ignored'): '',
                ('git', 'status', '--porcelain'): '',
                ('go', 'env', 'GOMODCACHE'): root / 'cache',
                ('go', 'env', 'GOVERSION'): 'go1.26.7',
                ('go', 'env', 'GOHOSTARCH', 'GOARCH'): 'arm64\narm64',
                ('go', 'version'): 'go version go1.26.7 darwin/arm64',
                ('/usr/sbin/sysctl', '-n', 'hw.model'): 'VirtualMac2,1',
                ('/usr/sbin/netstat', '-rn', '-f', 'inet'): '',
                ('/usr/sbin/netstat', '-rn', '-f', 'inet6'): '',
                ('sw_vers',): 'macOS 15',
            }
            calls, reap_timeouts, direct_kills = [], [], []
            pending_fault = evidence_fault

            def output(*args, **kwargs):
                nonlocal pending_fault
                if args == ('git', 'rev-parse', 'HEAD') and calls and calls[-1][0] == fault_after and pending_fault:
                    name, data = pending_fault
                    pending_fault = None
                    path = evidence / name
                    path.unlink()
                    if data == 'directory':
                        path.mkdir()
                    elif data is not None:
                        path.write_bytes(data)
                return str(commands[args])

            class Child:
                pid = 4820

                def __init__(self, cmd, *, env, stdout, **kwargs):
                    self.part = tuple(cmd[2:])
                    self.timed_out = False
                    if self.part == ('hosted-modules',):
                        stdout.write('==> services/omlx-proxy\n--- SKIP: TestLiveOMLXCacheAffinityConversation (0s)\n')
                    if self.part in (('engine-manager', 'plain'), ('engine-manager', 'race')):
                        stdout.write('--- SKIP: TestInspectionEvidence (0s)\n')
                    if self.part == ('engine-manager', unexpected_skip_phase) and '-v' in env.get('GOFLAGS', '').split():
                        stdout.write('--- SKIP: TestUnexpected (0s)\n')
                    if self.part == ('cross-process',):
                        strict = 'TestStrictModelRoutingAcrossProcesses'
                        llama = 'TestBrokerLlamaCPPProxyRoutesOpenAI'
                        events = [dict(Package='tests', Action='start')]
                        events += [dict(Package=strict_package, Test=strict + suffix, Action=action)
                                   for action, suffix in [('run', ''), ('run', '/ollama'), ('pass', '/ollama'), ('pass', '')]]
                        if cross_tail != 'truncated':
                            events += [dict(Package='tests', Test='TestEngineInspection', Action=action) for action in ('run', 'skip')]
                            if cross_tail != 'missing-llama':
                                events += [dict(Package='tests', Test=llama, Action=action) for action in ('run', 'pass')]
                            events.extend(extra_events)
                            if cross_tail != 'missing-package-pass':
                                events.append(dict(Package='tests', Action='pass'))
                        (evidence / 'cross-process.jsonl').write_text(''.join(json.dumps(e) + '\n' for e in events))
                        stdout.write('ok\ttests\t1.000s')  # No trailing newline.

                def wait(self, timeout=None):
                    if self.timed_out:
                        reap_timeouts.append(timeout)
                        if unreapable and timeout is not None:
                            raise subprocess.TimeoutExpired(self.part, timeout)
                        return -signal.SIGKILL
                    calls.append((self.part, timeout))
                    if self.part != ('hosted-modules',):
                        return 0
                    if failure == 124:
                        self.timed_out = True
                        raise subprocess.TimeoutExpired(self.part, timeout)
                    return failure

                def poll(self):
                    return None

                def kill(self):
                    direct_kills.append(self.part)

            with (patch.object(sys, 'argv', ['guest', sha, str(guest.CONTROL), str(proof), str(evidence)]),
                  patch.object(guest, 'output', side_effect=output),
                  patch.object(guest, 'require_single_run'), patch.object(guest, 'validate', return_value=['Go modules (macos-15)']),
                  patch.object(guest.platform, 'system', return_value='Darwin'),
                  patch.object(guest.platform, 'machine', return_value='arm64'),
                  patch.object(guest.os, 'geteuid', return_value=501),
                  patch.object(guest.subprocess, 'Popen', Child), patch.object(guest.os, 'killpg', side_effect=group_error) as kill,
                  redirect_stdout(io.StringIO())):
                try:
                    status = guest.main()
                except subprocess.TimeoutExpired:
                    if not unreapable:
                        raise
                    status = None
                except (OSError, ValueError, KeyError, TypeError, AttributeError) as exc:
                    self.fail(f'Guest did not finish after {[part for part, _ in calls]}: {exc}')
                if failure == 124:
                    kill.assert_called_once_with(Child.pid, signal.SIGKILL)
                    self.assertEqual(direct_kills, [('hosted-modules',)] if group_error else [])
                    self.assertTrue(all(timeout is not None and 0 < timeout <= 10 for timeout in reap_timeouts), reap_timeouts)
                else:
                    kill.assert_not_called()
            return status, calls, json.loads((evidence / 'result.json').read_text()), sorted(p.name for p in evidence.iterdir())

    def test_guest_runs_all_hosted_parts_with_their_limits(self):
        status, calls, record, files = self.run_guest(extra_events=[
            dict(Action='build-output', ImportPath='tests [tests.test]', Output='build diagnostic\n'),
        ])
        self.assertEqual(calls, PARTS)
        self.assertEqual(status, 0)
        self.assertEqual(record['result'], 'passed')
        self.assertEqual(record['suites'], dict.fromkeys(('hosted-modules', 'engine-manager-vet', 'engine-manager-plain',
                                                         'engine-manager-race', 'engine-manager-downloader', 'cross-process'), 0))
        self.assertEqual(files, sorted(['eligibility.json', 'result.json', 'cross-process.jsonl',
                                        *(name + '.log' for name in record['suites'])]))
        self.assertEqual(set(record['module_skips']), {'services/omlx-proxy/TestLiveOMLXCacheAffinityConversation',
                                                      'services/nvpair-engine-manager/TestInspectionEvidence'})

    def test_first_part_failure_or_timeout_does_not_stop_remaining_parts(self):
        for failure in (1, 124):
            with self.subTest(failure=failure):
                status, calls, record, _ = self.run_guest(failure)
                self.assertEqual(status, 1)
                self.assertEqual(record['result'], 'failed')
                self.assertEqual(calls, PARTS)
                self.assertEqual(record['suites']['hosted-modules'], failure)
                self.assertEqual(list(record['suites'].values())[1:], [0] * 5)

    def assert_failed_evidence(self, name, data, *, fault_after=('cross-process',), failure=0):
        status, calls, record, _ = self.run_guest(
            evidence_fault=(name, data), fault_after=fault_after, failure=failure)
        self.assertEqual(calls, PARTS)
        self.assertEqual(status, 1)
        self.assertEqual(record['result'], 'failed')
        self.assertIn('finished', record)
        self.assertTrue(record.get('evidence_errors', {}).get(name))

    def test_every_log_is_required_at_end(self):
        for part, _ in PARTS:
            name = '-'.join(part) + '.log'
            with self.subTest(name=name):
                self.assert_failed_evidence(name, None)

    def test_empty_logs_are_refused(self):
        for part, _ in PARTS:
            name = '-'.join(part) + '.log'
            with self.subTest(name=name):
                self.assert_failed_evidence(name, b'')

    def test_completion_line_must_match_part_and_exit_code_and_be_last(self):
        for data in (b'PAIR guest completed hosted-modules: exit 0\n',
                     b'PAIR guest completed engine-manager-vet: exit 1\n',
                     b'PAIR guest completed engine-manager-vet: exit 0\nextra output\n'):
            with self.subTest(data=data):
                self.assert_failed_evidence('engine-manager-vet.log', data)

    def test_truncated_race_log_cannot_hide_unexpected_skip(self):
        status, calls, record, _ = self.run_guest(unexpected_skip_phase='race', evidence_fault=(
            'engine-manager-race.log', b'==> services/nvpair-engine-manager\n--- SKI'))
        self.assertEqual(calls, PARTS)
        self.assertEqual(status, 1)
        self.assertIn('engine-manager-race.log', record['evidence_errors'])

    def test_cross_jsonl_requires_llama_and_final_package_pass(self):
        for tail in ('truncated', 'missing-llama', 'missing-package-pass'):
            with self.subTest(tail=tail):
                status, calls, record, _ = self.run_guest(cross_tail=tail)
                self.assertEqual(calls, PARTS)
                self.assertEqual(status, 1)
                self.assertIn('cross-process.jsonl', record['evidence_errors'])

    def test_cross_jsonl_failure_disqualifies_even_with_zero_exit(self):
        for event in (dict(Action='fail', Package='tests', Test='TestUnrelated'),
                      dict(Action='build-fail', ImportPath='tests')):
            with self.subTest(event=event):
                status, _, record, _ = self.run_guest(extra_events=[event])
                self.assertEqual(record['suites']['cross-process'], 0)
                self.assertEqual(status, 1)
                self.assertIn('cross-process.jsonl', record['evidence_errors'])

    def test_gone_group_during_timeout_does_not_stop_remaining_parts(self):
        for error in (ProcessLookupError, PermissionError):
            with self.subTest(error=error):
                status, calls, record, _ = self.run_guest(124, group_error=error)
                self.assertEqual(calls, PARTS)
                self.assertEqual(status, 1)
                self.assertEqual(record['suites']['hosted-modules'], 124)

    def test_unreapable_child_stops_before_later_parts(self):
        status, calls, record, _ = self.run_guest(124, unreapable=True)
        self.assertIsNone(status)
        self.assertEqual(calls, PARTS[:1])
        self.assertEqual(record['result'], 'incomplete')

    def test_early_log_evidence_fault_does_not_stop_remaining_parts(self):
        for data, failure in ((None, 0), (b'\xe2\x82', 124)):
            with self.subTest(data=data, failure=failure):
                self.assert_failed_evidence('hosted-modules.log', data, fault_after=('hosted-modules',), failure=failure)

    def test_invalid_cross_jsonl_is_recorded(self):
        for data in (None, 'directory', b'\xe2\x82', b'', b'{\n', b'[]\n', b'{}\n', b'{"Action":"skip"}\n',
                     b'{"Action":"skip","Package":"tests","Test":42}\n'):
            with self.subTest(data=data):
                self.assert_failed_evidence('cross-process.jsonl', data)
        status, _, record, _ = self.run_guest(extra_events=[dict(Action='skip', Test='TestEngineInspection')])
        self.assertEqual(status, 1)
        self.assertIn('cross-process.jsonl', record['evidence_errors'])

    def test_cross_process_package_skip_is_recorded_and_refused(self):
        status, _, record, _ = self.run_guest(extra_events=[dict(Action='skip', Package='tests/other')])
        self.assertEqual(status, 1)
        self.assertTrue(record['cross_process']['strict_ran'])
        self.assertIn('services/tests/other/(package)', record['cross_process']['skipped'])

    def test_wrong_package_cannot_supply_allowed_skip_or_required_strict_pass(self):
        status, _, record, _ = self.run_guest(extra_events=[dict(Action='skip', Package='tests/other', Test='TestEngineInspection')])
        self.assertEqual(status, 1)
        self.assertIn('services/tests/other/TestEngineInspection', record['cross_process']['skipped'])
        status, _, record, _ = self.run_guest(strict_package='tests/other')
        self.assertEqual(status, 1)
        self.assertFalse(record['cross_process']['strict_ran'])

    def test_unexpected_race_skip_is_visible_and_disqualifies_guest(self):
        for phase in ('race', 'downloader'):
            with self.subTest(phase=phase):
                status, _, record, _ = self.run_guest(unexpected_skip_phase=phase)
                self.assertEqual(status, 1)
                self.assertIn('services/nvpair-engine-manager/TestUnexpected', record['module_skips'])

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
            events = [dict(Package='tests', Test=strict, Action='pass'),
                      dict(Package='tests', Test=strict + '/ollama', Action='pass'),
                      dict(Package='tests', Test='TestEngineInspection', Action='skip'),
                      dict(Package='tests', Test='TestDiscovery', Action='skip'),
                      dict(Package='tests', Test='TestDiscovery', Action='pass'),
                      dict(Package='tests', Test='TestBrokerLlamaCPPProxyRoutesOpenAI', Action='pass'),
                      dict(Package='tests', Action='pass')]
            path.write_text(''.join(json.dumps(e) + '\n' for e in events))
            record = guest.cross_summary(path)
            self.assertTrue(record['strict_ran'])
            self.assertEqual(record['skipped'], ['services/tests/TestDiscovery', 'services/tests/TestEngineInspection'])
            events[1]['Action'] = 'skip'
            path.write_text(''.join(json.dumps(e) + '\n' for e in events))
            self.assertFalse(guest.cross_summary(path)['strict_ran'])

    def test_unexpected_module_and_cross_skips_refuse_guest_pass(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'hosted-modules.log'
            path.write_text('==> services/omlx-proxy\n--- SKIP: TestLiveOMLXCacheAffinityConversation (0.0s)\n')
            skips = guest.module_skips(path)
            self.assertTrue(guest.coverage_ok(skips, {'strict_ran': True, 'skipped': []}))
            self.assertFalse(guest.coverage_ok(skips, {'strict_ran': True, 'skipped': ['services/tests/TestModelInventoryRefusesLANPlaintext']}))
            with path.open('a') as f:
                f.write('==> services/nvpair-node-info\n--- SKIP: TestServedRequestReportsTheAddressTheClientReached (0s)\n')
            self.assertFalse(guest.coverage_ok(guest.module_skips(path), {'strict_ran': True, 'skipped': []}))

    def test_only_exact_platform_and_optional_engine_skips_allowed(self):
        engine = 'services/nvpair-engine-manager/'
        skips = [engine + name for name in ('TestInspectionEvidenceRegistryOverride', 'TestInspectionEvidencePersistedLaunchSettings',
                                            'TestInspectionEvidence', 'TestInspectionSnapshot/lifecycle_and_silent_observation',
                                            'TestInspectionLegacyOllama')]
        cross = {'strict_ran': True, 'skipped': ['services/tests/TestEngineInspection']}
        self.assertTrue(guest.coverage_ok(skips, cross))
        for unexpected in ('services/shared/TestInspectionEvidence', engine + 'TestInspectionSnapshot',
                           engine + 'TestInspectionEvidence/missing_marker'):
            with self.subTest(unexpected=unexpected):
                self.assertFalse(guest.coverage_ok(skips + [unexpected], cross))
        for unexpected in ('services/tests/TestEngineInspection/lifecycle', 'services/tests/fake/TestEngineInspection',
                           'services/tests/TestInProcessDiscovery', 'services/tests/TestModelInventoryRefusesLANPlaintext'):
            with self.subTest(unexpected=unexpected):
                self.assertFalse(guest.coverage_ok(skips, dict(cross, skipped=cross['skipped'] + [unexpected])))

    def test_unrelated_control_checkout_refused(self):
        with self.assertRaises(ValueError):
            guest.require_control('a'*40, 'b'*40)
        guest.require_control('a'*40, 'a'*40)
        with self.assertRaises(ValueError):
            guest.require_control('68310a699d9ed442ebccf48773b320bcf7173f3e', 'b'*40)
