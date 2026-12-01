# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Native, credential-free fixtures. Never launch a packaged executable."""
import hashlib
import json
import os
from pathlib import Path
import plistlib
import runpy
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
DRIVER = ROOT / 'desktop/tests/packaging/mac-fixture.cjs'


def run(*args, **kwargs):
    return subprocess.run(args, check=True, stdout=subprocess.DEVNULL, **kwargs)


@unittest.skipUnless(sys.platform == 'darwin', 'requires macOS codesign and hdiutil')
class MacPackaging(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory(prefix='pair-seal-test-')
        cls.addClassCleanup(tmp.cleanup)
        cls.root = Path(tmp.name).resolve()
        cls.app = cls.root / 'stage/mac-arm64/PAIR.app'
        cls.res = cls.app / 'Contents/Resources'
        cls.inputs = cls.root / 'inputs'
        (cls.app / 'Contents/MacOS').mkdir(parents=True)
        (cls.root / 'main.go').write_text('package main\nfunc main() {}\n')
        go = cls.root / 'worker'
        run('go', 'build', '-ldflags=-s -w', '-o', go, 'main.go', cwd=cls.root,
            env={**os.environ, 'GOOS': 'darwin', 'GOARCH': 'arm64', 'CGO_ENABLED': '0',
                 'GO111MODULE': 'off', 'GOTOOLCHAIN': 'local', 'GOPROXY': 'off'})
        tiny = cls.app / 'Contents/MacOS/PAIR'
        run('/usr/bin/clang', '-arch', 'arm64', '-x', 'c', '-', '-o', tiny, input=b'int main(void){return 0;}')
        (cls.app / 'Contents/Info.plist').write_bytes(plistlib.dumps({
            'CFBundleIdentifier': 'com.nvidia.nvpair', 'CFBundleExecutable': 'PAIR', 'CFBundlePackageType': 'APPL'}))
        versions = json.loads((ROOT / 'services/versions.json').read_text())
        version = json.loads((ROOT / 'desktop/package.json').read_text())['version']
        for folder in ('cli-bin', 'tools', 'out/collect-logs'):
            (cls.inputs / folder).mkdir(parents=True)
        rows = []
        for name in versions['components']:
            # One real Go linker signature; compact arm64 stand-ins for its siblings.
            source = go if name == 'nvpair-ui-broker' else tiny
            shutil.copy2(source, cls.inputs / 'cli-bin' / name)
            rows.append(cls.record(name, source))
        manifest = dict(platform='darwin', arch='arm64', sourceFingerprint='1' * 64)
        (cls.inputs / 'cli-bin/manifest.json').write_text(json.dumps(dict(
            manifest, product=versions['product'], components=versions['components'], source='services-build', files=rows)))
        dispatcher = 'inference-dispatcher'
        shutil.copy2(go, cls.inputs / 'tools' / dispatcher)
        (cls.inputs / 'tools/manifest.json').write_text(json.dumps(dict(
            manifest, version=version, **cls.record(dispatcher, go))))
        shutil.copy2(go, cls.inputs / 'out/collect-logs/collectlogs')
        for source, dest in [('cli-bin', 'cli-bin'), ('tools', 'tools'), ('out/collect-logs', 'scripts')]:
            shutil.copytree(cls.inputs / source, cls.res / dest)
        (cls.res / 'app.asar').write_bytes(b'fixture')
        run('/usr/bin/codesign', '--force', '--sign', '-', cls.app)
        cls.zip = cls.root / 'desktop.zip'
        cls.dmg = cls.root / 'desktop.dmg'
        cls.archive(cls.app, cls.zip)
        cls.disk(cls.app, cls.dmg)

    @staticmethod
    def record(name, source):
        return dict(fileName=name, size=source.stat().st_size, sha256=hashlib.sha256(source.read_bytes()).hexdigest())

    @staticmethod
    def archive(app, path):
        run('/usr/bin/ditto', '-c', '-k', '--keepParent', app, path)

    @staticmethod
    def disk(app, path):
        run('/usr/bin/hdiutil', 'create', '-quiet', '-fs', 'HFS+', '-srcfolder', app.parent, path)

    def copy_app(self):
        tmp = tempfile.TemporaryDirectory(dir=self.root)
        self.addCleanup(tmp.cleanup)
        app = Path(tmp.name) / 'mac-arm64/PAIR.app'
        shutil.copytree(self.app, app, symlinks=True)
        return app

    def driver(self, mode, app, *artifacts):
        return subprocess.run(['node', DRIVER, mode, app, *artifacts], cwd=self.inputs,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)

    def reject(self, app, artifacts, diagnostic):
        result = self.driver('verify', app, *artifacts)
        self.assertNotEqual(result.returncode, 0, 'public packaging accepted invalid output')
        self.assertIn(diagnostic, result.stdout)

    def test_actual_signer_seals_universal_helpers_and_preserves_go_resources(self):
        app = self.copy_app()
        # Start from a linker-only main executable, not the already sealed control.
        shutil.rmtree(app / 'Contents/_CodeSignature')
        shutil.copy2(self.inputs / 'cli-bin/ollama-proxy', app / 'Contents/MacOS/PAIR')
        self.assertNotEqual(subprocess.run(['/usr/bin/codesign', '--verify', '--deep', '--strict', app],
                                           capture_output=True).returncode, 0)
        # Use copies of the public Swift/lipo outputs, never execute them. PAIR and
        # both nested executables are siblings at the same depth in the signer walk.
        helpers = [app / 'Contents/MacOS' / name for name in ('com.nvidia.nvpair.helper', 'nvpair-helper-ctl')]
        for helper in helpers:
            source = ROOT / 'desktop/native/build' / helper.name
            self.assertTrue(source.is_file(), 'Run npm run build:helper:mac in desktop/ before this fixture')
            shutil.copy2(source, helper)
        result = self.driver('sign', app)
        self.assertEqual(result.returncode, 0, result.stdout)
        for helper in helpers:
            archs = subprocess.check_output(['/usr/bin/lipo', '-archs', helper], text=True).split()
            self.assertEqual(set(archs), {'arm64', 'x86_64'}, helper.name)
            run('/usr/bin/codesign', '--verify', '--strict', '--all-architectures', helper)
            for arch in archs:
                with self.subTest(helper=helper.name, arch=arch):
                    display = subprocess.run(['/usr/bin/codesign', '--display', '--arch', arch,
                                              '--verbose=4', '--entitlements', '-', helper],
                                             check=True, capture_output=True)
                    self.assertIn(b'Signature=adhoc', display.stderr.splitlines())
                    self.assertIn(b'TeamIdentifier=not set', display.stderr.splitlines())
                    self.assertNotIn(b'linker-signed', display.stderr)
                    self.assertFalse(display.stdout, 'helper received entitlements')
        for folder, source in [('cli-bin', 'cli-bin'), ('tools', 'tools'), ('scripts', 'out/collect-logs')]:
            for p in (self.inputs / source).iterdir():
                self.assertEqual((app / 'Contents/Resources' / folder / p.name).read_bytes(), p.read_bytes(), p.name)
        # Exercise the unchanged final gate on the app containing the real helpers.
        archive, dmg = app.parent.parent / 'signed.zip', app.parent.parent / 'signed.dmg'
        self.archive(app, archive)
        self.disk(app, dmg)
        result = self.driver('verify', app, archive, dmg)
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_display_policy_fails_closed_without_a_certificate_fixture(self):
        check = runpy.run_path(str(ROOT / 'desktop/scripts/build/macos/verify-arm64.py'))['verify_display']
        lines = subprocess.run(['/usr/bin/codesign', '-dv', '--verbose=4', self.app], check=True,
                               capture_output=True, text=True).stderr.splitlines()
        for prefix, replacement in [('TeamIdentifier=', 'TeamIdentifier=TEST'), ('TeamIdentifier=', ''),
                                    ('Signature=', 'Signature size=123'), ('Sealed Resources', 'Sealed Resources=none'),
                                    ('Info.plist', 'Info.plist=not bound')]:
            with self.subTest(replacement=replacement), self.assertRaises(ValueError):
                check(self.app, [replacement if line.startswith(prefix) else line for line in lines])
        for extra in ('Authority=Fixture', 'TeamIdentifier=TEST'):
            with self.subTest(extra=extra), self.assertRaises(ValueError):
                check(self.app, lines + [extra])

    def test_refuse_unexpected_signer_before_codesign(self):
        result = self.driver('unexpected-identity', self.copy_app())
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_matching_sealed_stage_zip_and_dmg(self):
        result = self.driver('verify', self.app, self.zip, self.dmg)
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_missing_final_dmg(self):
        self.reject(self.app, [self.zip], 'dmg')

    def test_tampered_stage(self):
        app = self.copy_app()
        (app / 'Contents/Resources/app.asar').write_bytes(b'changed')
        self.reject(app, [self.zip, self.dmg], 'codesign')

    def test_wrong_identifier(self):
        app = self.copy_app()
        run('/usr/bin/codesign', '--force', '--sign', '-', '-i', 'wrong.bundle', app)
        self.reject(app, [self.zip, self.dmg], 'Identifier')

    def test_wrong_bound_plist_id_with_correct_signature_identifier(self):
        app = self.copy_app()
        plist = app / 'Contents/Info.plist'
        info = plistlib.loads(plist.read_bytes())
        info['CFBundleIdentifier'] = 'wrong.bundle'
        plist.write_bytes(plistlib.dumps(info))
        run('/usr/bin/codesign', '--force', '--sign', '-', '-i', 'com.nvidia.nvpair', app)
        self.reject(app, [self.zip, self.dmg], 'CFBundleIdentifier')

    def test_sealed_but_rewritten_worker(self):
        app = self.copy_app()
        run('/usr/bin/codesign', '--force', '--sign', '-', app / 'Contents/Resources/cli-bin/nvpair-ui-broker')
        run('/usr/bin/codesign', '--force', '--sign', '-', app)
        self.reject(app, [self.zip, self.dmg], 'nvpair-ui-broker')

    def test_other_valid_app_in_zip(self):
        app = self.copy_app()
        (app / 'Contents/Resources/app.asar').write_bytes(b'other')
        run('/usr/bin/codesign', '--force', '--sign', '-', app)
        z = app.parent.parent / 'other.zip'
        self.archive(app, z)
        self.reject(self.app, [z, self.dmg], 'parity')

    def test_corrupt_app_in_dmg(self):
        app = self.copy_app()
        (app / 'Contents/Resources/app.asar').write_bytes(b'changed')
        dmg = app.parent.parent / 'bad.dmg'
        self.disk(app, dmg)
        self.reject(self.app, [self.zip, dmg], 'codesign')


if __name__ == '__main__':
    unittest.main()
