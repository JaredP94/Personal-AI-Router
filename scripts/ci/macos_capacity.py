# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Host-side read-only evidence collection. No runner registration or status writes."""

import argparse
import json
import re
import subprocess
from pathlib import Path

REPO = 'JaredP94/Personal-AI-Router'
MAC = {'Go modules (macos-15)', 'Engine manager (macos-15)', 'Cross-process tests (macos-15)'}
CI_JOBS = MAC | {'Desktop checks', 'SPDX headers', 'Go modules (ubuntu-latest)', 'Engine manager (ubuntu-latest)',
                 'Cross-process tests (ubuntu-latest)'}
ACQUISITION = 'The job was not acquired by Runner of type hosted even after multiple attempts'


def validate(sha, run_id, attempts):
    if not re.fullmatch('[a-f0-9]{40}', sha) or len(attempts) < 2:
        raise ValueError('need an exact SHA and at least two completed attempts')
    always_missing = MAC.copy()
    for n, attempt in enumerate(attempts, 1):
        run = attempt['run']
        if (run['id'], run['run_attempt'], run['head_sha'], run['status'], run['path']) != (
                run_id, n, sha, 'completed', '.github/workflows/ci.yml'):
            raise ValueError(f'attempt {n}: wrong run, workflow, revision or state')
        seen, missing = set(), []
        for job in attempt['jobs']:
            name = job['name']
            if name in seen or job['status'] != 'completed' or job['head_sha'] != sha:
                raise ValueError(f'attempt {n}: unexpected job state: {name}')
            seen.add(name)
            if job['conclusion'] == 'success':
                continue
            if not (name in MAC and job['conclusion'] == 'cancelled' and job['runner_id'] == 0
                    and job['runner_name'] == '' and job['steps'] == [] and ACQUISITION in job['messages']):
                raise ValueError(f'attempt {n}: not a hosted capacity cancellation: {name}')
            missing.append(name)
        if not CI_JOBS <= seen or not missing:
            raise ValueError(f'attempt {n}: missing expected macOS jobs or no fallback needed')
        always_missing.intersection_update(missing)
    if set(missing) != always_missing:
        raise ValueError('a last-attempt cancellation has a hosted pass in an earlier attempt')
    return sorted(missing)


def require_single_run(run_id, listing):
    if listing['total_count'] != 1 or [run['id'] for run in listing['workflow_runs']] != [run_id]:
        raise ValueError('need one unambiguous CI run for this SHA')


def api(path):
    return json.loads(subprocess.check_output(['gh', 'api', '--hostname', 'github.com', f'repos/{REPO}/{path}']))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('sha')
    parser.add_argument('run_id', type=int)
    parser.add_argument('output', type=Path, help='new file outside the source checkout')
    args = parser.parse_args()
    base = f'actions/runs/{args.run_id}'
    attempts = []
    for n in range(1, api(base)['run_attempt'] + 1):
        path = f'{base}/attempts/{n}'
        jobs = api(path + '/jobs?per_page=100')
        if len(jobs['jobs']) != jobs['total_count']:
            raise ValueError('job list truncated')
        for j in jobs['jobs']:
            if j['name'] in MAC and j['conclusion'] != 'success':
                j['messages'] = [a['message'] for a in api(f"check-runs/{j['id']}/annotations?per_page=100")]
        attempts.append(dict(run=api(path), jobs=jobs['jobs']))
    missing = validate(args.sha, args.run_id, attempts)
    if api(base)['run_attempt'] != len(attempts):
        raise ValueError('run changed during collection')
    listing = api(f'actions/workflows/ci.yml/runs?head_sha={args.sha}&per_page=100')
    require_single_run(args.run_id, listing)
    with args.output.open('x') as f:
        json.dump(dict(repository=REPO, sha=args.sha, run_id=args.run_id, attempts=attempts,
                       workflow_runs=listing, unavailable=missing), f, indent=2)
    print('Eligible for release-only VM verification:', ', '.join(missing))


if __name__ == '__main__':
    main()
