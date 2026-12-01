#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Verify locally built public arm64 packages without running any packaged code."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import plistlib
import re
import stat
import subprocess
import sys
import tempfile
import zipfile

DESKTOP = Path(__file__).resolve().parents[3]


def require(condition, diagnostic):
    if not condition:
        raise ValueError(diagnostic)


def run(*args):
    return subprocess.run(args, check=True, stdout=subprocess.PIPE, text=True).stdout


def sha256(path):
    digest = hashlib.sha256()
    with path.open('rb') as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b''):
            digest.update(block)
    return digest.digest()


def inventory(app):
    result = {}
    for path in app.rglob('*'):
        key = path.relative_to(app).as_posix()
        if path.is_symlink():
            require(path.resolve(strict=True).is_relative_to(app), f'{path}: external symlink')
            result[key] = ('link', os.readlink(path))
        elif path.is_file():
            result[key] = ('file', stat.S_IMODE(path.stat().st_mode), sha256(path))
        else:
            require(path.is_dir(), f'{path}: not a regular file, symlink or directory')
            result[key] = ('directory',)
    return result


def verify_display(app, lines):
    for field in ('Identifier=com.nvidia.nvpair', 'Signature=adhoc', 'TeamIdentifier=not set'):
        prefix = field.partition('=')[0] + '='
        require([line for line in lines if line.startswith(prefix)] == [field], f'{app}: expected {field}')
    require(not any(s.startswith('Authority=') for s in lines), f'{app}: unexpected signing authority')
    for field in (r'Info\.plist entries=[1-9]\d*', r'Sealed Resources version=2 rules=\d+ files=[1-9]\d*'):
        require(any(re.fullmatch(field, s) for s in lines), f'{app}: expected {field}')


def verified_tree(app):
    require(app.is_dir() and not app.is_symlink(), f'{app}: missing real app')
    run('/usr/bin/codesign', '--verify', '--deep', '--strict', '--all-architectures', app)
    # codesign writes display metadata to stderr, even on success.
    display = subprocess.run(['/usr/bin/codesign', '--display', '--verbose=4', app], check=True,
                             capture_output=True, text=True).stderr
    verify_display(app, display.splitlines())
    info = plistlib.loads((app / 'Contents/Info.plist').read_bytes())
    require((info['CFBundleIdentifier'], info['CFBundleExecutable']) == ('com.nvidia.nvpair', 'PAIR'),
            f'{app}: wrong bound CFBundleIdentifier or CFBundleExecutable')
    require(run('/usr/bin/lipo', '-archs', app / 'Contents/MacOS/PAIR').strip() == 'arm64',
            f'{app}: expected thin arm64 PAIR')
    return inventory(app)


def verify_inputs(app, tree, inputs):
    # The two original build manifests, NOT regenerated post-sign manifests,
    # are authoritative. Check their complete executable inventories and bytes.
    versions = json.loads((DESKTOP.parent / 'services/versions.json').read_text())
    resources = app / 'Contents/Resources'
    seal = plistlib.loads((app / 'Contents/_CodeSignature/CodeResources').read_bytes())['files2']

    def bound(name):
        kind, mode, digest = tree['Contents/Resources/' + name]
        require(kind == 'file' and seal['Resources/' + name]['hash2'] == digest,
                f'{name}: not hash-bound in resource seal')
        return mode, digest

    bound('app.asar')
    components = versions['components']
    for folder, names in [('cli-bin', set(components)), ('tools', {'inference-dispatcher'})]:
        name = folder + '/manifest.json'
        _, digest = bound(name)
        require(sha256(inputs / name) == digest, f'{name}: build manifest changed')
        manifest = json.loads((resources / name).read_text())
        require((manifest['platform'], manifest['arch']) == ('darwin', 'arm64'), f'{name}: wrong target')
        require({p.name for p in (resources / folder).iterdir()} == names | {'manifest.json'},
                f'{name}: wrong inventory')
        if folder == 'cli-bin':
            require((manifest['components'], manifest['product'], manifest['source']) ==
                    (components, versions['product'], 'services-build'), f'{name}: wrong services')
            rows = manifest['files']
        else:
            rows = [manifest]
        require(len(rows) == len(names) and {row['fileName'] for row in rows} == names,
                f'{name}: incomplete or duplicate manifest entries')
        for row in rows:
            binary = folder + '/' + row['fileName']
            mode, digest = bound(binary)
            require(mode & stat.S_IXUSR and digest == sha256(inputs / binary) and
                    (digest.hex(), (resources / binary).stat().st_size) == (row['sha256'], row['size']),
                    f'{binary}: executable or manifest mismatch')
            run('/usr/bin/codesign', '--verify', '--strict', resources / binary)
    mode, digest = bound('scripts/collectlogs')
    require(mode & stat.S_IXUSR and digest == sha256(inputs / 'out/collect-logs/collectlogs'),
            'collectlogs: executable mismatch')
    run('/usr/bin/codesign', '--verify', '--strict', resources / 'scripts/collectlogs')


def verify(app, archive, dmg, inputs):
    reference = verified_tree(app)
    verify_inputs(app, reference, inputs)

    def compare(folder):
        require(list(folder.glob('*.app')) == [folder / 'PAIR.app'], f'{folder}: expected only PAIR.app')
        actual = verified_tree(folder / 'PAIR.app')
        if actual != reference:
            key = next(k for k in sorted(actual.keys() | reference.keys()) if actual.get(k) != reference.get(k))
            raise ValueError(f'{folder}: staged app parity mismatch: {key}')

    # Inspect the files produced by this build, not a previous copy in release/.
    require(zipfile.is_zipfile(archive), f'{archive}: expected ZIP')
    with tempfile.TemporaryDirectory(prefix='pair-verify-') as scratch:
        ziproot = Path(scratch).resolve()
        # bsdtar refuses traversal through symlinks and '..' by default; do not use -P.
        run('/usr/bin/tar', '-xf', archive, '-C', ziproot)
        compare(ziproot)
    run('/usr/bin/hdiutil', 'verify', dmg)
    # Never recursively remove a mountpoint, including on attach/detach failure.
    mount = Path(tempfile.mkdtemp(prefix='pair-mount-')).resolve()
    try:
        run('/usr/bin/hdiutil', 'attach', '-readonly', '-nobrowse', '-noautoopen', '-mountpoint', mount, dmg)
        try:
            compare(mount)
        finally:
            run('/usr/bin/hdiutil', 'detach', mount)
    finally:
        if mount.exists() and not mount.is_mount():
            mount.rmdir()


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ('app', 'zip', 'dmg'):
        parser.add_argument(arg, type=Path)
    parser.add_argument('--inputs', required=True, type=Path, help='desktop directory with original Go build outputs')
    args = parser.parse_args()
    try:
        verify(args.app.parent.resolve() / args.app.name, args.zip.resolve(), args.dmg.resolve(), args.inputs)
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as error:
        sys.exit(f'arm64 package verification failed: {error}')
    print('Verified ad hoc resource seals and executable parity: stage, ZIP and DMG.')
