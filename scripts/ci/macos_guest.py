# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Run the release fallback inside a provisioned, disposable Apple Virtualization guest."""

import argparse
import datetime
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import signal
import subprocess
import sys

# Do not dirty the pristine control checkout when importing the shared gate.
sys.dont_write_bytecode = True
from macos_capacity import REPO, require_single_run, validate

CONTROL = Path(__file__).resolve().parents[2]

# Match the macOS job and step deadlines in .github/workflows/ci.yml.
PARTS = (
    (('hosted-modules',), 20),
    (('engine-manager', 'vet'), 5),
    (('engine-manager', 'plain'), 20),
    (('engine-manager', 'race'), 22),
    (('engine-manager', 'downloader'), 8),
    (('cross-process',), 20),
)
MODULE_SKIP_ALLOWLIST = {
    'services/omlx-proxy/TestLiveOMLXCacheAffinityConversation',
    'services/nvpair-engine-manager/TestInspectionEvidenceRegistryOverride',
    'services/nvpair-engine-manager/TestInspectionEvidencePersistedLaunchSettings',
    'services/nvpair-engine-manager/TestInspectionEvidence',
    'services/nvpair-engine-manager/TestInspectionSnapshot/lifecycle_and_silent_observation',
    'services/nvpair-engine-manager/TestInspectionLegacyOllama',
}
CROSS_SKIP_ALLOWLIST = {'services/tests/TestEngineInspection'}


def require_platform(system, arch, model, go):
    if (system, arch, go) != ('Darwin', 'arm64', 'go1.26.7') or not re.fullmatch(r'VirtualMac\d+,\d+', model):
        raise ValueError('requires an Apple Silicon VirtualMac guest and native Go 1.26.7')


def require_control(sha, control):
    if sha != control:
        raise ValueError('use the qualification scripts from the candidate SHA')


def output(*cmd, cwd=None, env=None):
    return subprocess.check_output(cmd, cwd=cwd, env=env, text=True).strip()


def clean(root):
    if output('git', 'rev-parse', '--show-toplevel', cwd=root) != str(root) or output(
            'git', 'status', '--porcelain', '--untracked-files=all', '--ignored', cwd=root):
        raise ValueError(f'requires a pristine checkout at {root}')


def cross_summary(path):
    strict = 'TestStrictModelRoutingAcrossProcesses'
    terminal, skipped = {}, set()
    llama_passed = False
    line_number = 0
    with path.open(encoding='utf-8') as events:
        for line_number, line in enumerate(events, 1):
            event = json.loads(line)
            if not isinstance(event, dict):
                raise ValueError(f'line {line_number}: expected a JSON event object')
            action = event.get('Action')
            if not isinstance(action, str) or not action:
                raise ValueError(f'line {line_number}: missing or invalid Action')
            if action in ('fail', 'build-fail'):
                raise ValueError(f'line {line_number}: unexpected {action} event')
            # go test -json can also emit build events, which use ImportPath.
            if action == 'build-output':
                import_path = event.get('ImportPath')
                if not isinstance(import_path, str) or not import_path:
                    raise ValueError(f'line {line_number}: missing or invalid ImportPath')
                if not isinstance(event.get('Output'), str):
                    raise ValueError(f'line {line_number}: missing or invalid build Output')
                continue
            name, package = event.get('Test'), event.get('Package')
            if not isinstance(package, str) or not package:
                raise ValueError(f'line {line_number}: missing or invalid Package')
            if 'Test' in event and (not isinstance(name, str) or not name):
                raise ValueError(f'line {line_number}: invalid Test')
            if action == 'skip':
                skipped.add(f'services/{package}/{name or "(package)"}')
            if package == 'tests' and name and action in ('pass', 'skip'):
                terminal[name] = action
                if action == 'pass' and name == 'TestBrokerLlamaCPPProxyRoutesOpenAI':
                    llama_passed = True
    if not line_number or event.get('Action') != 'pass' or event.get('Package') != 'tests' or 'Test' in event:
        raise ValueError('cross-process JSONL must end with a package pass for tests')
    if not llama_passed:
        raise ValueError('cross-process JSONL is missing the llama.cpp routing pass in package tests')
    cases = {name: outcome for name, outcome in terminal.items() if name.startswith(strict + '/')}
    return dict(strict_ran=terminal.get(strict) == 'pass' and bool(cases) and all(v == 'pass' for v in cases.values()),
                strict_cases=cases, skipped=sorted(skipped))


def completion_line(name, code):
    return f'PAIR guest completed {name}: exit {code}\n'


def module_skips(path, expected_end=None):
    module = None
    skipped = []
    last_line = None
    with path.open(encoding='utf-8') as log:
        for line in log:
            last_line = line
            if line.startswith('==> '):
                module = line[4:].strip()
            match = re.match(r'^\s*--- SKIP: (\S+)', line)
            if match:
                skipped.append(f'{module}/{match[1]}')
    if expected_end is not None and last_line != expected_end:
        raise ValueError(f'missing or invalid final completion line: expected {expected_end.rstrip()}')
    return skipped


def coverage_ok(skips, cross):
    # Linux-only fixtures and the opt-in live oMLX engine are out of scope.
    return (set(skips) <= MODULE_SKIP_ALLOWLIST and cross['strict_ran']
            and set(cross['skipped']) <= CROSS_SKIP_ALLOWLIST)


def suite(name, args, minutes, source, evidence, env):
    with (evidence / f'{name}.log').open('x') as log:
        if args[0] == 'engine-manager':
            log.write('==> services/nvpair-engine-manager\n')
            log.flush()
        if args in (('engine-manager', 'race'), ('engine-manager', 'downloader')):
            # Hosted CI doesn't need skip evidence. Expose skips even on success
            # here without changing the shared command or the hosted logs.
            env = {**env, 'GOFLAGS': '-v'}
        proc = subprocess.Popen(['/bin/bash', CONTROL / 'scripts/ci/go-checks.sh', *args], cwd=source,
                                env=env, stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
        try:
            code = proc.wait(timeout=minutes * 60)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                # macOS can return EPERM for a group containing only zombies.
                if proc.poll() is None:
                    proc.kill()
            proc.wait(timeout=5)  # If cleanup stalls, abort with the record still incomplete.
            code = 124
        log.write('\n' + completion_line(name, code))
    return code


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('sha', help='independently reviewed release commit (full SHA)')
    parser.add_argument('source', type=Path)
    parser.add_argument('eligibility', type=Path)
    parser.add_argument('evidence', type=Path, help='new directory outside either checkout')
    args = parser.parse_args()
    source, evidence = args.source.resolve(), args.evidence.resolve()
    if any(p == evidence or p in evidence.parents for p in (source, CONTROL)):
        raise ValueError('evidence must be outside the source and control checkouts')
    clean(source)
    clean(CONTROL)
    sha = output('git', 'rev-parse', 'HEAD', cwd=source)
    control = output('git', 'rev-parse', 'HEAD', cwd=CONTROL)
    if sha != args.sha:
        raise ValueError('candidate checkout does not match the requested SHA')
    require_control(sha, control)
    proof = json.loads(args.eligibility.read_text())
    if proof['repository'] != REPO or proof['sha'] != sha:
        raise ValueError('eligibility repository or SHA mismatch')
    require_single_run(proof['run_id'], proof['workflow_runs'])
    missing = validate(sha, proof['run_id'], proof['attempts'])
    if platform.system() != 'Darwin' or os.geteuid() == 0:
        raise ValueError('use a non-root disposable macOS guest account')
    env = {key: os.environ[key] for key in ('HOME', 'PATH', 'USER', 'LOGNAME', 'TMPDIR', 'GOMODCACHE') if key in os.environ}
    env.update(GOENV='off', GOTOOLCHAIN='local', GOPROXY='off', RUNNER_TEMP=str(evidence))
    env.setdefault('GOMODCACHE', output('go', 'env', 'GOMODCACHE', env=env, cwd=source))
    model = output('/usr/sbin/sysctl', '-n', 'hw.model')
    require_platform(platform.system(), platform.machine(), model, output('go', 'env', 'GOVERSION', env=env, cwd=source))
    if output('go', 'env', 'GOHOSTARCH', 'GOARCH', env=env, cwd=source).splitlines() != ['arm64', 'arm64']:
        raise ValueError('native Go arm64 toolchain required')
    for family in ('inet', 'inet6'):
        routes = output('/usr/sbin/netstat', '-rn', '-f', family)
        if any(line.split()[:1] == ['default'] for line in routes.splitlines()):
            raise ValueError('guest has a default route; disconnect external networking')
    evidence.mkdir(mode=0o700)
    (evidence / 'eligibility.json').write_text(json.dumps(proof, indent=2))
    entry = CONTROL / 'scripts/ci/go-checks.sh'
    script_hash = hashlib.sha256(entry.read_bytes()).hexdigest()
    if output('git', 'status', '--porcelain', cwd=source):
        raise ValueError('checkout changed during preflight')
    record = dict(result='incomplete', sha=sha, control_sha=control, repository=REPO, run_id=proof['run_id'],
                  hosted_unavailable=missing, platform=output('sw_vers'), model=model, go=output('go', 'version', env=env, cwd=source),
                  script_sha256=script_hash,
                  started=datetime.datetime.now(datetime.timezone.utc).isoformat(), suites={})
    summary = evidence / 'result.json'
    summary.write_text(json.dumps(record, indent=2))
    for args, minutes in PARTS:
        name = '-'.join(args)
        record['suites'][name] = suite(name, args, minutes, source, evidence, env)
        summary.write_text(json.dumps(record, indent=2))
        for root, expected in ((source, sha), (CONTROL, control)):
            if output('git', 'rev-parse', 'HEAD', cwd=root) != expected or output('git', 'status', '--porcelain', cwd=root):
                raise ValueError(f'checkout changed during validation: {root}')
        if hashlib.sha256(entry.read_bytes()).hexdigest() != script_hash:
            raise ValueError('shared test entry point changed during validation')
    # Check the final evidence after all parts have run: a bad log must fail
    # qualification, but must not stop any later part from running.
    skips, evidence_errors = set(), {}
    for name, code in record['suites'].items():
        log = evidence / f'{name}.log'
        try:
            found = module_skips(log, completion_line(name, code))
            if name != 'cross-process':  # Use JSONL for cross-process coverage.
                skips.update(found)
        except (OSError, ValueError) as exc:
            evidence_errors[log.name] = str(exc)
    cross_log = evidence / 'cross-process.jsonl'
    record['module_skips'] = sorted(skips)
    try:
        record['cross_process'] = cross_summary(cross_log)
    except (OSError, ValueError, RecursionError) as exc:
        # UnicodeError and JSONDecodeError both derive from ValueError.
        evidence_errors[cross_log.name] = str(exc)
        record['cross_process'] = dict(strict_ran=False, skipped=[])
    record['evidence_errors'] = evidence_errors
    sufficient = not evidence_errors and coverage_ok(record['module_skips'], record['cross_process'])
    record['result'] = 'passed' if not any(record['suites'].values()) and sufficient else 'failed'
    record['finished'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
    summary.write_text(json.dumps(record, indent=2))
    print(summary, record['result'], record['suites'])
    return int(record['result'] != 'passed')


if __name__ == '__main__':
    raise SystemExit(main())
