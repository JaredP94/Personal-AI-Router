# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""One-off real window/input observations; requires the logged-in hosted console."""
import ctypes as c
from ctypes import wintypes as w
import hashlib
import json
import os
from pathlib import Path
import subprocess as sp
import sys
import time
from importlib.machinery import SourceFileLoader

probe = SourceFileLoader('probe', str(Path(__file__).with_name('windows72-native-probe.py'))).load_module()
u = c.WinDLL('user32', use_last_error=True)
H = w.HWND
CB = c.WINFUNCTYPE(w.BOOL, H, w.LPARAM)


def bind(name, result, *args):
    f = getattr(u, name)
    f.restype = result
    f.argtypes = args
    return f


visible = bind('IsWindowVisible', w.BOOL, H)
get_rect = bind('GetWindowRect', w.BOOL, H, c.POINTER(w.RECT))
foreground = bind('GetForegroundWindow', H)
focus = bind('SetForegroundWindow', w.BOOL, H)
get_text = bind('GetWindowTextW', c.c_int, H, w.LPWSTR, c.c_int)
get_class = bind('GetClassNameW', c.c_int, H, w.LPWSTR, c.c_int)
windows = bind('EnumWindows', w.BOOL, CB, w.LPARAM)
get_dlg_item = bind('GetDlgItem', H, H, c.c_int)
enum_children = bind('EnumChildWindows', w.BOOL, H, CB, w.LPARAM)
get_window_pid = bind('GetWindowThreadProcessId', w.DWORD, H, c.POINTER(w.DWORD))
post = bind('PostMessageW', w.BOOL, H, w.UINT, w.WPARAM, w.LPARAM)
message = bind('SendMessageTimeoutW', w.LPARAM, H, w.UINT, w.WPARAM, w.LPARAM, w.UINT, w.UINT, c.POINTER(c.c_size_t))


def control_text(hwnd):
    buf = c.create_unicode_buffer(2048)
    result = c.c_size_t()
    message(hwnd, 0x000D, len(buf), c.addressof(buf), 2, 250, c.byref(result))  # WM_GETTEXT
    return buf.value


def text(hwnd, fn=get_text):
    buf = c.create_unicode_buffer(2048)
    fn(hwnd, buf, len(buf))
    return buf.value


def pid(hwnd):
    result = w.DWORD()
    assert get_window_pid(hwnd, c.byref(result))
    return result.value


def list_windows(hwnd=None):
    out = []
    @CB
    def collect(h, _):
        out.append(h)
        return True
    if hwnd:
        enum_children(hwnd, collect, 0)
    else:
        assert windows(collect, 0)
    return out


def wait_for(fn, seconds, message):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        result = fn()
        if result:
            return result
        time.sleep(.15)
    raise AssertionError(message)


def check_foreground(hwnd):
    rect = w.RECT()
    assert visible(hwnd) and get_rect(hwnd, c.byref(rect)), 'No visible window on the console desktop'
    assert rect.right > rect.left and rect.bottom > rect.top
    if foreground() != hwnd:
        focus(hwnd)
    wait_for(lambda: foreground() == hwnd, 5, 'OS did not permit the observed window to take focus; no input was sent')
    return [rect.left, rect.top, rect.right, rect.bottom]


class Keyboard(c.Structure):
    _fields_ = [('vk', w.WORD), ('scan', w.WORD), ('flags', w.DWORD), ('time', w.DWORD), ('extra', c.c_size_t)]


class Mouse(c.Structure):
    _fields_ = [('dx', w.LONG), ('dy', w.LONG), ('data', w.DWORD), ('flags', w.DWORD), ('time', w.DWORD), ('extra', c.c_size_t)]


class Payload(c.Union):
    _fields_ = [('keyboard', Keyboard), ('mouse', Mouse)]


class Input(c.Structure):
    _fields_ = [('kind', w.DWORD), ('payload', Payload)]


def console():
    root = Path(os.environ['RUNNER_TEMP']) / 'pair-console72'
    local = root / 'Local'
    fixture = local / 'Programs' / 'Ollama' / 'ollama.exe'
    fixture.parent.mkdir(parents=True)
    tui = root / 'nvpair-tui.exe'
    manager = root / 'nvpair-engine-manager.exe'
    for module, binary in (('nvpair-engine-manager', manager), ('nvpair-tui', tui)):
        probe.run('go', 'build', '-trimpath', '-o', binary, '.', cwd=f'candidate/services/{module}', timeout=210)
    probe.run('go', 'build', '-trimpath', '-o', fixture, Path(__file__).with_name('windows72-console-fixture.go').resolve())
    env = dict(os.environ, HOME=str(root), USERPROFILE=str(root), APPDATA=str(root), LOCALAPPDATA=str(local), PAIR_CONSOLE_EVIDENCE=str(root))
    proc = sp.Popen([tui, 'engine', 'ollama', 'probe-stdio'], env=env, creationflags=sp.CREATE_NEW_CONSOLE)
    try:
        ready_path = root / 'ready.json'
        def ready():
            assert proc.poll() is None, f'TUI exited before console readiness: {proc.returncode}'
            return json.loads(ready_path.read_text()) if ready_path.is_file() else None
        report = wait_for(ready, 35, 'TUI-launched fixture never reported a local console')
        hwnd = report['hwnd']
        assert sorted(report['console_pids']) == sorted([report['pid'], proc.pid]), report
        assert hwnd in list_windows() and text(hwnd, get_class) == 'ConsoleWindowClass', report
        report.update(wrapper_pid=proc.pid, window_class=text(hwnd, get_class), window_rect=check_foreground(hwnd), foreground=True)
        print(json.dumps(report), flush=True)
        queue = (Input * 4)(*[Input(1, Payload(keyboard=Keyboard(vk, 0, key_up, 0, 0))) for vk, key_up in [(0x11, 0), (0x43, 0), (0x43, 2), (0x11, 2)]])
        send = bind('SendInput', w.UINT, w.UINT, c.POINTER(Input), c.c_int)
        assert foreground() == hwnd, 'Focus changed; no Ctrl-C was injected'
        assert send(len(queue), queue, c.sizeof(Input)) == len(queue), 'OS refused to deliver Ctrl-C'
        assert proc.wait(timeout=15) == 73, f'wrapper did not return the engine exit code: {proc.returncode}'
        assert (root / 'interrupt').read_text() == 'os.Interrupt'
        print(json.dumps(dict(visible_foreground_console_received_ctrl_c=True, child_signal='os.Interrupt', wrapper_exit_code=73)), flush=True)
    finally:
        if proc.poll() is None:
            sp.run(['taskkill.exe', '/F', '/T', '/PID', str(proc.pid)], timeout=15, capture_output=True)


def desktop():
    version = json.loads(Path('candidate/desktop/package.json').read_text())['version']
    installer = Path('candidate/desktop/release', version, 'windows', f'NVPAIR-Setup-{version}-x64.exe').resolve()
    with installer.open('rb') as f:
        print(f'Unsigned installer SHA256={hashlib.file_digest(f, "sha256").hexdigest()}', flush=True)
    directory = Path(os.environ['ProgramW6432']) / 'PAIR'
    assert not directory.exists()
    probe.run(installer, '/S', timeout=100)
    root = Path(os.environ['LOCALAPPDATA']) / 'Nvidia Corporation' / 'Personal AI Router'
    root.mkdir(parents=True)
    seed = root / 'interactive-retention.txt'
    seed.write_bytes(b'disposable marker: choose No, keep data')
    exe = directory / 'Uninstall PAIR.exe'
    assert exe.exists()
    proc = sp.Popen([exe, '/allusers'])
    observed_pid = None
    try:
        def search(needle):
            for hwnd in list_windows():
                if (not visible(hwnd) or text(hwnd, get_class) != '#32770' or 'Personal AI Router' not in text(hwnd)):
                    continue
                if any(needle in control_text(ch) for ch in list_windows(hwnd)):
                    return hwnd
            return None
        first = wait_for(lambda: search('Are you sure you want to uninstall Personal AI Router?'), 25, 'Uninstall confirmation did not appear on the input desktop')
        observed_pid = pid(first)
        owner = json.loads(probe.powershell(f'Get-CimInstance Win32_Process -Filter "ProcessId = {observed_pid}" | Select-Object ProcessId,ParentProcessId,ExecutablePath | ConvertTo-Json -Compress'))
        assert owner['ProcessId'] == proc.pid or owner['ParentProcessId'] == proc.pid, 'Uninstall dialog belonged to another process'
        for hwnd, button, expected_text, label in [(first, 1, 'OK', 'confirm-uninstall'), (None, 7, 'No', 'keep-data')]:
            if hwnd is None:
                hwnd = wait_for(lambda: search('Also remove all Personal AI Router data?'), 25, 'Visible data retention choice did not appear')
            assert pid(hwnd) == observed_pid
            bound = check_foreground(hwnd)
            control = get_dlg_item(hwnd, button)
            assert control and visible(control) and control_text(control).replace('&', '') == expected_text
            print(json.dumps(dict(dialog=label, foreground=True, visible=True, title=text(hwnd), process_id=observed_pid, window_rect=bound, chose=expected_text)), flush=True)
            assert post(control, 0x00F5, 0, 0)  # BM_CLICK on the actual enabled dialog button.
        wait_for(lambda: not directory.exists(), 45, 'Interactive uninstall did not remove application directory')
        assert proc.wait(timeout=10) == 0
        assert seed.read_bytes() == b'disposable marker: choose No, keep data'
        print(json.dumps(dict(interactive_uninstall_visible=True, clicked_no_and_data_retained=True, install_removed=True)), flush=True)
    finally:
        if directory.exists():
            if observed_pid and observed_pid != proc.pid:
                sp.run(['taskkill.exe', '/F', '/PID', str(observed_pid)], timeout=15, capture_output=True)
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=10)
        seed.unlink(missing_ok=True)


if __name__ == '__main__':
    assert (os.environ['RUNNER_ENVIRONMENT'], os.environ['RUNNER_OS'], os.environ['RUNNER_ARCH']) == ('github-hosted', 'Windows', 'X64')
    assert probe.run('git', '-C', 'candidate', 'rev-parse', 'HEAD', capture_output=True).stdout.strip() == os.environ['PAIR_CANDIDATE']
    probe.session()
    {'console': console, 'desktop': desktop}[sys.argv[1]]()
