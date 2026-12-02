# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Run the release fallback inside a provisioned, disposable Apple Virtualization guest."""

import argparse
import datetime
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
from macos_capacity import REPO, validate

LEGACY = '68310a699d9ed442ebccf48773b320bcf7173f3e'
CONTROL = Path(__file__).resolve().parents[2]


def require_platform(system, arch, model, go):
    if (system, arch, go) != ('Darwin', 'arm64', 'go1.26.7') or not re.fullmatch(r'VirtualMac\d+,\d+', model):
        raise ValueError('requires an Apple Silicon VirtualMac guest and native Go 1.26.7')


def require_control(sha, control):
    if sha != control and sha != LEGACY:
        raise ValueError('use the qualification scripts from the candidate SHA')


def output(*cmd, cwd=None):
    return subprocess.check_output(cmd, cwd=cwd, text=True).strip()


def clean(root):
    if output('git', 'rev-parse', '--show-toplevel', cwd=root) != str(root) or output(
            'git', 'status', '--porcelain', '--untracked-files=all', '--ignored', cwd=root):
        raise ValueError(f'requires a pristine checkout at {root}')


def cross_summary(path):
    strict = 'TestStrictModelRoutingAcrossProcesses'
    terminal = {}
    with path.open() as events:
        for line in events:
            event = json.loads(line)
            if event.get('Test') and event['Action'] in ('pass', 'skip', 'fail'):
                terminal[event['Test']] = event['Action']
    cases = {name: outcome for name, outcome in terminal.items() if name.startswith(strict + '/')}
    return dict(strict_ran=terminal.get(strict) == 'pass' and bool(cases) and all(v == 'pass' for v in cases.values()),
                strict_cases=cases, skipped=sorted(name for name, action in terminal.items() if action == 'skip'))


def suite(name, source, evidence, env):
    with (evidence / f'{name}.log').open('x') as log:
        proc = subprocess.Popen(['/bin/bash', CONTROL / 'scripts/ci/go-checks.sh', name], cwd=source,
                                env=env, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
        try:
            return proc.wait(timeout=20 * 60)
        except subprocess.TimeoutExpired:
            os.killpg(proc.pid, signal.SIGKILL)
            proc.wait()
            return 124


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
    missing = validate(sha, proof['run_id'], proof['attempts'])
    if platform.system() != 'Darwin' or os.geteuid() == 0:
        raise ValueError('use a non-root disposable macOS guest account')
    model = output('/usr/sbin/sysctl', '-n', 'hw.model')
    require_platform(platform.system(), platform.machine(), model, output('go', 'env', 'GOVERSION'))
    if output('go', 'env', 'GOHOSTARCH', 'GOARCH').splitlines() != ['arm64', 'arm64']:
        raise ValueError('native Go arm64 toolchain required')
    for family in ('inet', 'inet6'):
        routes = output('/usr/sbin/netstat', '-rn', '-f', family)
        if any(line.split()[:1] == ['default'] for line in routes.splitlines()):
            raise ValueError('guest has a default route; disconnect external networking')
    evidence.mkdir(mode=0o700)
    (evidence / 'eligibility.json').write_text(json.dumps(proof, indent=2))
    env = {key: os.environ[key] for key in ('HOME', 'PATH', 'USER', 'LOGNAME', 'TMPDIR', 'GOMODCACHE') if key in os.environ}
    # Nested fixture builds may replace HOME. Keep the guest's prewarmed
    # module cache accessible to those builds, without permitting downloads.
    env.setdefault('GOMODCACHE', output('go', 'env', 'GOMODCACHE'))
    env.update(GOENV='off', GOTOOLCHAIN='local', GOPROXY='off', RUNNER_TEMP=str(evidence))
    if output('git', 'status', '--porcelain', cwd=source):
        raise ValueError('checkout changed during preflight')
    record = dict(result='incomplete', sha=sha, control_sha=control, repository=REPO, run_id=proof['run_id'],
                  hosted_unavailable=missing, platform=output('sw_vers'), model=model, go=output('go', 'version'),
                  started=datetime.datetime.now(datetime.timezone.utc).isoformat(), suites={})
    summary = evidence / 'result.json'
    summary.write_text(json.dumps(record, indent=2))
    for name in ('modules', 'cross-process'):
        record['suites'][name] = suite(name, source, evidence, env)
        summary.write_text(json.dumps(record, indent=2))
    # Tests can create ignored build outputs; tracked files must not change.
    if output('git', 'diff', 'HEAD', '--name-only', cwd=source):
        raise ValueError('candidate source changed during validation')
    cross_log = evidence / 'cross-process.jsonl'
    record['cross_process'] = cross_summary(cross_log) if cross_log.is_file() else {'strict_ran': False}
    record['result'] = 'passed' if not any(record['suites'].values()) and record['cross_process']['strict_ran'] else 'failed'
    record['finished'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
    summary.write_text(json.dumps(record, indent=2))
    print(summary, record['result'], record['suites'])
    return int(record['result'] != 'passed')


if __name__ == '__main__':
    raise SystemExit(main())
