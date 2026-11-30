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
FACADE_PORT = 1234  # LM Studio's independently started stock server port
PORT = 1235         # PAIR's first managed engine port; stock port is reserved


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


def listener(port=PORT):
    return json.loads(powershell(f"$l = @(Get-NetTCPConnection -State Listen -LocalPort {port} -ErrorAction SilentlyContinue); ConvertTo-Json -InputObject @($l | Select-Object LocalAddress,OwningProcess) -Compress"))


def wait_models(port=PORT):
    opener = build_opener(ProxyHandler({}))
    deadline = time.monotonic() + 35
    while time.monotonic() < deadline:
        try:
            with opener.open(f'http://127.0.0.1:{port}/v1/models', timeout=2) as response:
                payload = json.load(response)
                assert response.status == 200 and isinstance(payload.get('data'), list), 'Unexpected /v1/models status or schema'
                print(f'Vendor loopback :{port}/v1/models returned 200 (entry count={len(payload["data"])})', flush=True)
                return
        except OSError:
            time.sleep(.25)
    raise AssertionError('The vendor loopback endpoint did not become ready')


def pair_lifecycle(binary, env, expect_pid=None):
    phase = 'move-and-adopt' if expect_pid else 'start'
    print(f'PAIR lifecycle phase: {phase}', flush=True)
    stderr_path = ROOT / f'broker-{phase}.stderr'
    with stderr_path.open('wb') as err, sp.Popen([binary], cwd=binary.parent, env=env, stdin=sp.PIPE, stdout=sp.PIPE, stderr=err, bufsize=0) as proc:
        messages = queue.Queue()
        def consume():
            try:
                with open(proc.stdout.fileno(), 'rb', closefd=False) as reader:
                    for ln in reader:
                        messages.put(json.loads(ln))
            finally:
                messages.put(None)
        threading.Thread(target=consume, daemon=True).start()
        received = []
        def next_frame(deadline):
            try:
                frame = messages.get(timeout=max(0, deadline - time.monotonic()))
            except queue.Empty as exc:
                raise AssertionError(f'No frame before deadline: {received}; child exit={proc.poll()}') from exc
            assert frame is not None, f'manager closed stdout: {received}; child exit={proc.poll()}'
            received.append(frame.get('method') or str(frame.get('id')))
            return frame
        message_id = 0
        def call(method, params=None, budget=15):
            nonlocal message_id
            message_id += 1
            request = dict(jsonrpc='2.0', id=message_id, method=method, params=params or {})
            proc.stdin.write((json.dumps(request) + '\n').encode('utf-8'))
            deadline = time.monotonic() + budget
            while True:
                response = next_frame(deadline)
                if response.get('id') == message_id:
                    if 'error' in response:
                        raise AssertionError(f'{method}: PAIR error {response["error"]["code"]}: {response["error"]["message"]}')
                    return response['result']
        try:
            assert call('broker:resync', budget=35)['protocol'] == 2
            deadline = time.monotonic() + 25
            while True:
                states = {x['name']: x['state'] for x in call('workers:get-status')['workers']}
                if all(states.get(name) == 'running' for name in ('engine-manager', 'settings', 'scanner')):
                    break
                assert time.monotonic() < deadline, f'Required real workers failed to start: {states}'
                time.sleep(.25)
            for method in ('engine:status', 'engine:start'):
                status = call(method, dict(engine='lmstudio'), budget=70)
                assert status['installed'], (method, status)
                if method == 'engine:start' or expect_pid is not None:
                    assert status['healthy'] and status['running'] and status['port'] == PORT, (method, status)
                else:
                    assert not status['running'], (method, status)
                print(f'{method}: installed={status["installed"]}, running={status["running"]}, healthy={status["healthy"]}', flush=True)
            wait_models()
            actual = listener()
            assert len(actual) == 1 and actual[0]['LocalAddress'] == '127.0.0.1', actual
            pid = actual[0]['OwningProcess']
            assert pid == expect_pid or expect_pid is None
            assert not listener(FACADE_PORT), 'The stock port should be free without the optional proxy'
            call('shutdown')
            proc.stdin.close()
            assert proc.wait(timeout=35) == 0, 'broker did not exit cleanly on shutdown'
            print(json.dumps(dict(broker_exit=0, phase=phase, listener_pid=pid, real_workers=['engine-manager', 'settings', 'scanner'])), flush=True)
            return pid
        finally:
            if proc.poll() is None:
                if not proc.stdin.closed:
                    proc.stdin.close()
                try:
                    proc.wait(timeout=25)
                except sp.TimeoutExpired:
                    sp.run(['taskkill.exe', '/F', '/T', '/PID', str(proc.pid)], timeout=15, capture_output=True)
            diagnostics = stderr_path.read_bytes().decode(errors='replace')
            for marker in ('using stdio transport', 'shutdown complete', 'adopting already-running external engine', 'JSON-RPC decode error', 'resolve engine-settings recovery first'):
                if marker in diagnostics:
                    print(f'PAIR logs included: {marker}', flush=True)


def vendor():
    sha = os.environ['PAIR_CANDIDATE']
    assert run('git', '-C', 'candidate', 'rev-parse', 'HEAD', capture_output=True).stdout.strip() == sha
    print(f'tested_sha={sha}', flush=True)
    assert not listener() and not listener(FACADE_PORT), 'The disposable VM has a pre-existing listener on an expected port'
    ROOT.mkdir()
    home = ROOT / 'home'
    home.mkdir()
    local = home / 'local'
    local.mkdir()
    roaming = home / 'roaming'
    roaming.mkdir()
    env = dict(os.environ, USERPROFILE=str(home), HOME=str(home), LOCALAPPDATA=str(local), APPDATA=str(roaming), LMS_NO_MODIFY_PATH='1')
    bindir = ROOT / 'bin'
    bindir.mkdir()
    modules = ('nvpair-ui-broker', 'nvpair-node-scanner', 'nvpair-node-settings', 'nvpair-engine-manager')
    for module in modules:
        run('go', 'build', '-trimpath', '-o', bindir / (module + '.exe'), '.', cwd=f'candidate/services/{module}', timeout=210)
    binary = bindir / 'nvpair-ui-broker.exe'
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
    run(bootstrap, 'bootstrap', env=dict(env, LMS_BOOTSTRAP_INSTALL_SH='1'), cwd=bundle)
    lms = home / '.lmstudio' / 'bin' / 'lms.exe'
    assert_signed(lms)
    run(lms, 'daemon', 'up', env=env)
    try:
        run(lms, 'server', 'start', '--port', str(FACADE_PORT), '--bind', '127.0.0.1', env=env)
        wait_models(FACADE_PORT)
        before = listener(FACADE_PORT)
        assert len(before) == 1 and before[0]['LocalAddress'] == '127.0.0.1', before
        pid = before[0]['OwningProcess']
        def host_identity():
            return json.loads(powershell(f'$p = Get-Process -Id {pid}; @{{path=$p.Path; started=$p.StartTime.ToFileTimeUtc()}} | ConvertTo-Json -Compress'))
        original = host_identity()
        listener_exe = Path(original['path']).resolve()
        assert listener_exe.is_relative_to(ROOT.resolve()), 'Unexpected listener process path'
        assert_signed(listener_exe)
        # For LM Studio, PAIR shutdown may invoke the declared server stop
        # command even when it adopted the endpoint; it must leave the host alive.
        assert pair_lifecycle(binary, env, expect_pid=pid) == pid
        assert host_identity() == original, 'The independently started vendor host did not survive PAIR shutdown'
        print(json.dumps(dict(phase='move-and-adopt', signed_vendor_host_survived_pair_shutdown=True, pid=pid, executable=listener_exe.name, moved_from=FACADE_PORT, moved_to=PORT, loopback_listener_after_pair_shutdown=bool(listener()))), flush=True)

        if listener():
            run(lms, 'server', 'stop', env=env)
        assert not listener(), 'Vendor server did not stop itself'
        start_local = home / 'local-start'
        start_local.mkdir()
        assert pair_lifecycle(binary, dict(env, LOCALAPPDATA=str(start_local))) == pid, 'Control CLI did not reuse the independent vendor host'
        assert host_identity() == original, 'The vendor host did not survive the PAIR control job and shutdown'
        assert not listener(), 'PAIR did not stop the HTTP server it started'
        print(json.dumps(dict(phase='start-via-signed-control-cli', signed_vendor_host_survived_control_job_and_shutdown=True, pid=pid, executable=listener_exe.name, loopback_listener_after_pair_shutdown=False)), flush=True)
    finally:
        run(lms, 'daemon', 'down', env=env, timeout=35)
        assert not listener() and not listener(FACADE_PORT), 'Probe cleanup left a vendor listener'


if __name__ == '__main__':
    assert (os.environ['RUNNER_ENVIRONMENT'], os.environ['RUNNER_OS'], os.environ['RUNNER_ARCH']) == ('github-hosted', 'Windows', 'X64')
    {'session': session, 'vendor': vendor}[sys.argv[1]]()
