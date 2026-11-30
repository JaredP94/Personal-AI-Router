# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""One-off #72 evidence, not a release or a permanent CI dependency."""
import ctypes as c
from ctypes import wintypes as w
import hashlib
import json
import os
from pathlib import Path
import queue
import re
import shutil
import subprocess as sp
import sys
import threading
import time
from urllib.request import build_opener, ProxyHandler


def session():
    k = c.WinDLL('kernel32', use_last_error=True)
    k.WTSGetActiveConsoleSessionId.restype = w.DWORD
    k.ProcessIdToSessionId.argtypes = (w.DWORD, c.POINTER(w.DWORD))
    own_id = w.DWORD()
    assert k.ProcessIdToSessionId(os.getpid(), c.byref(own_id))
    console_id = k.WTSGetActiveConsoleSessionId()
    t = c.WinDLL('wtsapi32', use_last_error=True)
    t.WTSQuerySessionInformationW.argtypes = (w.HANDLE, w.DWORD, c.c_int, c.POINTER(c.c_void_p), c.POINTER(w.DWORD))
    t.WTSFreeMemory.argtypes = (c.c_void_p,)
    user = c.c_void_p()
    size = w.DWORD()
    console_has_user = None
    if console_id != 0xFFFFFFFF and t.WTSQuerySessionInformationW(None, console_id, 5, c.byref(user), c.byref(size)):
        console_has_user = bool(c.wstring_at(user))
        t.WTSFreeMemory(user)
    u = c.WinDLL('user32', use_last_error=True)
    u.OpenInputDesktop.argtypes = (w.DWORD, w.BOOL, w.DWORD)
    u.OpenInputDesktop.restype = w.HANDLE
    u.GetUserObjectInformationW.argtypes = (w.HANDLE, c.c_int, c.c_void_p, w.DWORD, c.POINTER(w.DWORD))
    u.GetProcessWindowStation.restype = w.HANDLE
    u.CloseDesktop.argtypes = (w.HANDLE,)

    def name(handle):
        buf = c.create_unicode_buffer(256)
        assert u.GetUserObjectInformationW(handle, 2, buf, c.sizeof(buf), None)
        return buf.value

    desktop = u.OpenInputDesktop(0, False, 0x0001)  # DESKTOP_READOBJECTS
    error = None if desktop else c.get_last_error()
    deskname = name(desktop) if desktop else None
    if desktop:
        u.CloseDesktop(desktop)
    station = name(u.GetProcessWindowStation())
    print(json.dumps(dict(tested_sha=os.environ['PAIR_CANDIDATE'], os=os.environ.get('ImageOS'), image_version=os.environ.get('ImageVersion'), arch=os.environ['RUNNER_ARCH'], job_session=own_id.value, active_console_session=console_id, console_has_logged_in_user=console_has_user, job_window_station=station, input_desktop=deskname, open_input_desktop_win32_error=error)), flush=True)
    assert own_id.value == console_id and console_has_user and station == 'WinSta0' and deskname == 'Default', 'No accessible logged-in console desktop on this VM'


ROOT = Path(os.environ['RUNNER_TEMP']) / 'pair-lm72'
URL = 'https://llmster.lmstudio.ai/download/0.1.2-1-win32-x64.full.zip'
DIGEST = '86982572ce2b3310570afc3e01e77e4fd07486885760daa6ac33f298869828f66ea3f06fba07ad8e6ecf9692838cc44a42596f87fc58d40ca4679dd75bcccbed'
SIZE = 1167009711
PORT = 1235


def run(*args, **kw):
    kw.setdefault('timeout', 90)
    return sp.run(args, check=True, text=True, **kw)


def powershell(command, env=None):
    return run('pwsh', '-NoProfile', '-NonInteractive', '-Command', "$ErrorActionPreference = 'Stop'; " + command, env=env, capture_output=True).stdout.strip()


def assert_signed(path):
    env = dict(os.environ, PAIR_CHECK_FILE=str(path))
    status = powershell('$s = Get-AuthenticodeSignature -LiteralPath $env:PAIR_CHECK_FILE; $s | Select-Object @{n="Status";e={[string]$_.Status}}, @{n="Subject";e={$_.SignerCertificate.Subject}}, StatusMessage | ConvertTo-Json -Compress', env)
    print(f'{path.name} Authenticode {status}', flush=True)
    sig = json.loads(status)
    assert sig['Status'] == 'Valid' and re.search(r'(^|,\s*)CN=Element Labs Inc\.(,|$)', sig['Subject']), 'Not running a binary without a validated Element Labs signature'


def listener():
    return json.loads(powershell("$l = @(Get-NetTCPConnection -State Listen -LocalPort 1235 -ErrorAction SilentlyContinue); ConvertTo-Json -InputObject @($l | Select-Object LocalAddress,OwningProcess) -Compress"))


def wait_models():
    opener = build_opener(ProxyHandler({}))
    deadline = time.monotonic() + 35
    while time.monotonic() < deadline:
        try:
            with opener.open(f'http://127.0.0.1:{PORT}/v1/models', timeout=2) as response:
                payload = json.load(response)
                assert response.status == 200 and isinstance(payload.get('data'), list), 'Unexpected /v1/models status or schema'
                print(f'Vendor loopback /v1/models returned 200 (entry count={len(payload["data"])})', flush=True)
                return
        except OSError:
            time.sleep(.25)
    raise AssertionError('The vendor loopback endpoint did not become ready')


def manager(binary, env, expect_pid=None):
    with open(ROOT / 'manager.stderr', 'w') as err, sp.Popen([binary], env=env, text=True, stdin=sp.PIPE, stdout=sp.PIPE, stderr=err) as proc:
        messages = queue.Queue()
        def consume():
            for ln in proc.stdout:
                messages.put(json.loads(ln))
            messages.put(None)
        threading.Thread(target=consume, daemon=True).start()
        try:
            for message_id, method in enumerate(('worker/health', 'engine:status', 'engine:start'), 1):
                params = {} if message_id == 1 else dict(engine='lmstudio')
                proc.stdin.write(json.dumps(dict(jsonrpc='2.0', id=message_id, method=method, params=params)) + '\n')
                proc.stdin.flush()
                deadline = time.monotonic() + 65
                while True:
                    response = messages.get(timeout=max(0, deadline - time.monotonic()))
                    assert response is not None, 'manager closed stdout before responding'
                    if response.get('id') == message_id:
                        break
                assert 'result' in response, f'{method} failed, code={response.get("error",{}).get("code")}'
                status = response['result']
                if message_id == 1:
                    assert status['ok']
                elif method == 'engine:start' or expect_pid is not None:
                    assert status['installed'] and status['healthy'] and status['running'] and status['port'] == PORT, (method, status)
                else:
                    assert status['installed'] and not status['running'], (method, status)
            wait_models()
            actual = listener()
            assert len(actual) == 1 and actual[0]['LocalAddress'] == '127.0.0.1', actual
            pid = actual[0]['OwningProcess']
            if expect_pid is not None:
                assert pid == expect_pid, (pid, expect_pid)
            proc.stdin.close()
            assert proc.wait(timeout=35) == 0, 'manager did not exit cleanly on stdin close'
            print(json.dumps(dict(manager_exit=0, phase='adopt-existing-vendor' if expect_pid else 'launch-with-vendor-control-cli', listener_pid=pid, endpoint_ok_after_cli_exit=True)), flush=True)
            return pid
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=10)


def vendor():
    sha = os.environ['PAIR_CANDIDATE']
    assert run('git', '-C', 'candidate', 'rev-parse', 'HEAD', capture_output=True).stdout.strip() == sha
    print(f'tested_sha={sha}', flush=True)
    assert not listener(), 'The disposable VM already has a listener on 1235'
    ROOT.mkdir()
    assert shutil.disk_usage(ROOT).free > 6_000_000_000, 'Insufficient disposable disk for vendor bundle'
    archive = ROOT / 'lmstudio.zip'
    run('curl.exe', '--fail', '--silent', '--show-error', '--location', '--max-time', '240', '--max-filesize', str(SIZE), '--output', str(archive), URL, timeout=245)
    with archive.open('rb') as f:
        assert archive.stat().st_size == SIZE and hashlib.file_digest(f, 'sha512').hexdigest() == DIGEST
    print(f'vendor_bundle_sha512={DIGEST}; bytes={SIZE}', flush=True)
    bundle = ROOT / 'bundle'
    powershell('Add-Type -AssemblyName System.IO.Compression.FileSystem; [IO.Compression.ZipFile]::ExtractToDirectory($env:PAIR_ZIP,$env:PAIR_BUNDLE)', dict(os.environ, PAIR_ZIP=str(archive), PAIR_BUNDLE=str(bundle)))
    archive.unlink()
    bootstrap = bundle / 'llmster.exe'
    assert_signed(bootstrap)
    home = ROOT / 'home'
    home.mkdir()
    local = home / 'local'
    local.mkdir()
    roaming = home / 'roaming'
    roaming.mkdir()
    env = dict(os.environ, USERPROFILE=str(home), HOME=str(home), LOCALAPPDATA=str(local), APPDATA=str(roaming), LMS_NO_MODIFY_PATH='1')
    run(bootstrap, 'bootstrap', env=dict(env, LMS_BOOTSTRAP_INSTALL_SH='1'), cwd=bundle)
    lms = home / '.lmstudio' / 'bin' / 'lms.exe'
    assert_signed(lms)
    binary = ROOT / 'nvpair-engine-manager.exe'
    run('go', 'build', '-trimpath', '-o', binary, '.', cwd='candidate/services/nvpair-engine-manager', timeout=210)
    run(lms, 'daemon', 'up', env=env)
    try:
        run(lms, 'server', 'start', '--port', str(PORT), '--bind', '127.0.0.1', env=env)
        wait_models()
        before = listener()
        assert len(before) == 1 and before[0]['LocalAddress'] == '127.0.0.1', before
        pid = before[0]['OwningProcess']
        listener_exe = Path(powershell(f'(Get-Process -Id {pid}).Path')).resolve()
        assert listener_exe.is_relative_to(ROOT.resolve()), 'Unexpected listener process path'
        assert_signed(listener_exe)
        manager(binary, env, expect_pid=pid)
        for _ in range(3):
            wait_models()
            assert listener() == before, 'The externally started vendor listener did not survive'
            time.sleep(1)
        print(json.dumps(dict(signed_vendor_listener_survived_manager_shutdown=True, unchanged_listener_pid=pid, executable=listener_exe.name)), flush=True)

        run(lms, 'server', 'stop', env=env)
        assert not listener(), 'Vendor server did not stop itself'
        assert manager(binary, env) == pid, 'Control CLI did not reuse the independent vendor host'
        assert listener_exe == Path(powershell(f'(Get-Process -Id {pid}).Path')).resolve(), 'The vendor host did not survive on PAIR shutdown'
        print(json.dumps(dict(signed_vendor_host_survived_control_job_and_shutdown=True, pid=pid, executable=listener_exe.name, loopback_listener_after_pair_shutdown=bool(listener()))), flush=True)
    finally:
        run(lms, 'daemon', 'down', env=env, timeout=35)
        assert not listener(), 'Probe cleanup left a vendor listener'


if __name__ == '__main__':
    assert (os.environ['RUNNER_ENVIRONMENT'], os.environ['RUNNER_OS'], os.environ['RUNNER_ARCH']) == ('github-hosted', 'Windows', 'X64')
    {'session': session, 'vendor': vendor}[sys.argv[1]]()
