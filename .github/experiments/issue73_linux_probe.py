#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""One opt-in hosted Ubuntu fixture. Never run this on a shared machine."""
import ipaddress
import json
import os
from pathlib import Path
import platform
import pwd
import re
import selectors
import signal
import socket
import subprocess as sp
import sys
import time

MODEL_REPO = "lmstudio-community/SmolLM2-135M-Instruct-GGUF"
MODEL_FILE = "SmolLM2-135M-Instruct-Q4_K_M.gguf"
MODEL = f"https://huggingface.co/{MODEL_REPO}/blob/main/{MODEL_FILE}"
MODEL_REV = "04f7f8a05a8e4bc208e88d11e8c9122be36c2f9b"
MODEL_BYTES = 105_454_144
MODEL_SHA = "bda484992f9655d22504b14e57985257fa6a86937c61f957cf99c10a3bcae169"
EXPECTED = "1.5.0"
STOP_RX = 200_000_000  # sampled early stop, NOT a wire quota
TERMINAL = {"cancelled", "done", "error", "interrupted"}
OP = "2ea78b5a-70ad-4a94-aa1d-fcc9707e5688"
LMS = Path.home() / ".lmstudio/bin/lms"  # official CLI entry point, not a cache scan
SS = "/usr/bin/ss"


class Blocked(Exception):
    pass


def require(test, reason):
    if not test:
        raise Blocked(reason)


def log(event, **fields):
    print(json.dumps({"utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                      "event": event, **fields}), flush=True)


def capture(args, step, timeout=8):
    try:
        return sp.check_output(args, stderr=sp.DEVNULL, stdin=sp.DEVNULL, text=True,
                               timeout=timeout).strip()
    except (sp.SubprocessError, OSError) as exc:
        raise Blocked(f"{step}: failed or timed out (raw output withheld)") from exc


def inventory():
    result = json.loads(capture([LMS, "ls", "--json"], "inventory"))
    require(isinstance(result, list), "unsupported lms inventory shape")
    return len(result)


def status():
    return json.loads(capture([LMS, "daemon", "status", "--json"], "daemon status"))


def identity(pid):
    p = Path(f"/proc/{pid}")
    stat = (p / "stat").read_text().rsplit(")", 1)[1].split()
    return (p.stat().st_uid, int(stat[2]), int(stat[19]), os.readlink(p / "exe"))


def checked_daemon(st, pid, expected):
    return (st.get("status") == "running" and st.get("pid") == pid
            and st.get("isDaemon") is True and identity(pid) == expected)


def child_of(pid, daemon_group):
    tasks = Path(f"/proc/{pid}/task")
    for task in tasks.iterdir():
        try:
            for child in (task / "children").read_text().split():
                p = Path("/proc") / child
                try:
                    argv = (p / "cmdline").read_bytes().split(b"\0")
                    if argv[:2] != [os.fsencode(LMS), b"get"] or b"--yes" not in argv:
                        continue
                    group = os.getpgid(int(child))
                    if group != daemon_group:
                        return int(child), group
                except (FileNotFoundError, ProcessLookupError):
                    continue
        except FileNotFoundError:
            continue
    return None


def address(endpoint):
    host, _, _port = endpoint.rpartition(":")
    try:
        addr = ipaddress.ip_address(host.strip("[]").split("%", 1)[0])
    except ValueError:
        return None
    return getattr(addr, "ipv4_mapped", None) or addr


def parse_counters(raw, pid, loopback=False):
    result = {}
    for row in raw.splitlines():
        cols = row.split()
        if cols and not cols[0].isdecimal():  # ss includes state unless filtered to one state
            cols = cols[1:]
        if len(cols) < 5 or not (cols[0].isdecimal() and cols[1].isdecimal()):
            continue
        addr = address(cols[3])
        if addr is None or not (addr.is_loopback if loopback else addr.is_global):
            continue
        owners = {int(v) for v in re.findall(r"\bpid=(\d+)\b", row)}
        cookie = re.search(r"\bsk:([0-9a-f]+)\b", row)
        inode = re.search(r"\bino:(\d+)\b", row)
        value = re.search(r"\bbytes_received:(\d+)\b", row)
        if owners == {pid} and cookie and inode and int(inode[1]) and value:
            result[(cookie[1], inode[1])] = int(value[1])
    return result


def counter_sample(pid, loopback=False):
    return parse_counters(capture([SS, "-HtinpeO", "state", "established"], "ss counters", 2),
                          pid, loopback)


def validate_counter_visibility():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)
        with socket.create_connection(listener.getsockname(), timeout=2) as sender:
            conn, _addr = listener.accept()
            with conn:
                sender.sendall(b"x" * 16384)
                require(len(conn.recv(16384, socket.MSG_WAITALL)) == 16384,
                        "loopback counter sample did not receive all bytes")
                require(any(v >= 16384 for v in counter_sample(os.getpid(), loopback=True).values()),
                        "non-root ss ownership or TCP receive counters unavailable")
    log("tcp_counter_selfcheck", nonRoot=True, pidOwned=True)


def no_external_listener(pid):
    raw = capture([SS, "-Hltnp"], "listener scan", 2)
    for row in raw.splitlines():
        if str(pid) in re.findall(r"\bpid=(\d+)\b", row):
            local = address(row.split()[3])
            require(local is not None and local.is_loopback, "standalone daemon exposed a TCP listener")


def growth(before, after):
    return {k: max(0, value - before.get(k, 0)) for k, value in after.items()}


def check_model():
    url = f"https://huggingface.co/api/models/{MODEL_REPO}/revision/main?blobs=true"
    info = json.loads(capture(["/usr/bin/curl", "-qfsS", "--proto", "=https", "--max-time", "15",
                               "--max-filesize", "1048576", url], "public model metadata", 17))
    selected = [f for f in info.get("siblings", []) if f.get("rfilename") == MODEL_FILE]
    require(info.get("sha") == MODEL_REV and info.get("gated") is False
            and info.get("cardData", {}).get("license") == "apache-2.0" and len(selected) == 1
            and selected[0].get("size") == MODEL_BYTES
            and selected[0].get("lfs", {}).get("sha256") == MODEL_SHA, "model metadata changed")
    log("model_metadata", revision=MODEL_REV, bytes=MODEL_BYTES, license="Apache-2.0")


def send(proc, ident, method, params):
    proc.stdin.write((json.dumps({"jsonrpc": "2.0", "id": ident, "method": method,
                                  "params": params}) + "\n").encode())
    proc.stdin.flush()


def frames(proc):
    fd, pending = proc.stdout.fileno(), b""
    with selectors.DefaultSelector() as watch:
        watch.register(fd, selectors.EVENT_READ)
        while True:
            if b"\n" not in pending:
                if not watch.select(0.015):
                    yield {}
                    continue
                chunk = os.read(fd, 65536)
                require(chunk, "manager stdio closed")
                pending += chunk
                require(len(pending) <= 1024 * 1024, "manager frame exceeded limit")
            while b"\n" in pending:
                line, pending = pending.split(b"\n", 1)
                frame = json.loads(line)
                require(isinstance(frame, dict) and frame.get("jsonrpc") == "2.0", "bad RPC frame")
                note = "method" in frame and "id" not in frame
                require(("epoch" in frame) == note and ("seq" in frame) == note, "bad RPC envelope")
                yield frame


def probe_pull(manager, pid, who, idle):
    stream = frames(manager)
    deadline = time.monotonic() + 8
    while time.monotonic() < deadline:
        frame = next(stream)
        if frame.get("method") == "engine:ready":
            require(frame.get("params", {}).get("version") == EXPECTED, "wrong ready version")
            break
    else:
        raise Blocked("missing engine:ready")
    common = {"engine": "lmstudio", "model": MODEL, "opId": OP}
    # Persistent per-VM guard written before the only pull. No automated rerun.
    (Path.home() / ".issue73-attempted").touch(exist_ok=False)
    send(manager, 1, "engine:action", {"engine": "lmstudio", "action": "pull_model", "opId": OP,
                                       "params": {"model": MODEL}})
    log("pull_sent", modelBytes=MODEL_BYTES, managerPid=manager.pid, opId=OP)
    now = time.monotonic()
    deadline, next_sample = now + 45, now
    before, rx, pct, pct_at = idle, 0, 0, 0
    sent, accepted, reply, stage, witness = False, None, None, None, set()
    recent_flow = {}
    sampled_peak = 0
    while time.monotonic() < deadline:
        frame = next(stream)
        now = time.monotonic()
        if frame.get("id") == 1:
            status_value = frame.get("result", {}).get("status") if isinstance(frame.get("result"), dict) else None
            reply = status_value if status_value in TERMINAL else ("rpc_error" if "error" in frame else "other")
            log("pull_reply", status=reply)
        if frame.get("id") == 2:
            accepted = frame.get("result", {}).get("accepted") is True
            log("cancel_reply", accepted=accepted)
        if frame.get("method") == "engine:pull-progress":
            event = frame.get("params", {})
            if all(event.get(k) == v for k, v in common.items()):
                name, value = event.get("stage"), event.get("percent")
                can_cancel = event.get("canCancel") is True
                if name in TERMINAL:
                    stage = name
                    log("pull_terminal_event", stage=stage, opId=OP)
                if name == "downloading" and type(value) is int and can_cancel:
                    if pct == 0 and value > 0:
                        log("first_positive_progress", percent=value)
                    pct, pct_at = value, now
        if stage and reply is not None and (not sent or accepted is not None):
            break
        if now < next_sample:
            continue
        current = counter_sample(pid)
        delta = growth(before, current)
        rx += sum(delta.values())
        next_sample = now + 0.025
        require(rx < STOP_RX, "sampled receive guard reached before terminal")
        for flow, increase in delta.items():
            if flow in before:
                sampled_peak = max(sampled_peak, increase)
                if increase >= 262_144:
                    recent_flow[flow] = now, increase
        if not sent and stage is None and reply is None and 0 < pct < 95 and now - pct_at <= 0.5:
            growing = {k for k, (ts, _) in recent_flow.items() if k in current and now - ts <= 0.25}
            child = child_of(manager.pid, who[1]) if growing else None
            if child and identity(pid) == who:
                witness = growing
                log("daemon_owned_transfer", isDaemon=True, daemonPid=pid, daemonPgid=who[1],
                    cliPid=child[0], cliPgid=child[1], percent=pct, witnessFlows=len(witness),
                    sampledRxDelta=sum(recent_flow[k][1] for k in witness))
                send(manager, 2, "engine:cancel-pull", common)
                sent, deadline = True, time.monotonic() + 40
                log("cancel_sent", opId=OP)
        before = current
    log("rpc_summary", cancelSent=sent, accepted=accepted, terminalStage=stage,
        pullStatus=reply, sampledPreTerminalRx=rx, peakSameFlowRxDelta=sampled_peak, lastPercent=pct)
    require(sent and stage is not None and reply is not None and accepted is not None,
            "no qualifying pre-cancel witness or incomplete terminal contract (inconclusive)")
    require(identity(pid) == who, "daemon identity changed before observation")
    current = counter_sample(pid)
    log("terminal_transition", sampledRx=sum(growth(before, current).values()))
    before, start = current, time.monotonic()
    settling = late = witness_late = samples = 0
    while time.monotonic() - start < 30:
        time.sleep(0.18)
        require(identity(pid) == who, "daemon identity changed in observation window")
        current = counter_sample(pid)
        delta = growth(before, current)
        before = current
        step = sum(delta.values())
        samples += 1
        if time.monotonic() - start <= 5:
            settling += step
        else:
            late += step
            witness_late += sum(delta.get(k, 0) for k in witness)
        require(rx + settling + late < STOP_RX, "sampled receive guard reached during observation")
    seconds = time.monotonic() - start
    require(checked_daemon(status(), pid, who), "daemon did not remain standalone through observation")
    count = inventory()
    log("observation", daemonPid=pid, isDaemon=True, sameStartIdentity=True, seconds=round(seconds, 2),
        samples=samples, settlingRx=settling, lateRx=late, witnessFlowLateRx=witness_late,
        inventoryCount=count, partialCache="unverified_no_supported_headless_override")
    require(accepted and stage == reply == "cancelled", "PAIR did not confirm cancellation")
    require(count == 0, "a completed model appeared")
    require(late == 0, "late external daemon TCP receive activity observed")
    log("result", status="pass_observed_window_only")


def stop_manager(manager):
    if manager.poll() is None:
        try:
            send(manager, 3, "shutdown", {})
        except OSError:
            pass
        try:
            manager.wait(timeout=20)
        except sp.TimeoutExpired:
            manager.terminate()  # only fixture-owned child, never arbitrary process/group
            manager.wait(timeout=10)
    log("manager_cleanup", returncode=manager.returncode)
    require(manager.returncode == 0, "manager did not exit cleanly")


def main(manager_path):
    pid = who = manager = None
    passed = False
    try:
        require(platform.system() == "Linux" and platform.machine() == "x86_64" and os.getuid() != 0,
                "native unprivileged Linux x64 required")
        require(pwd.getpwuid(os.getuid()).pw_name == "pairlms73" and Path.home() == Path.cwd() / "home",
                "expected disposable fixture account and HOME")
        require(capture([manager_path, "--version"], "manager version") == EXPECTED, "wrong manager version")
        reported = json.loads(capture([LMS, "version", "--json"], "vendor CLI version")).get("version")
        require(isinstance(reported, str) and re.fullmatch(r"[A-Za-z0-9.+-]{1,64}", reported),
                "unsupported vendor CLI version shape")
        resolved = json.loads(capture([manager_path, "--resolve", "lmstudio"], "resolve CLI"))
        require(Path(resolved["path"]) == LMS, "production manager did not resolve the vendor CLI")
        log("versions", lms=reported, manager=EXPECTED, sourceTag="v0.10.0")
        validate_counter_visibility()
        check_model()
        require(status().get("status") == "not-running", "daemon pre-existed; refusing to adopt")
        started = json.loads(capture([LMS, "daemon", "up", "--json"], "independent daemon start", 45))
        require(started.get("status") == "running" and started.get("isDaemon") is True
                and type(started.get("pid")) is int and started["pid"] > 1, "no standalone daemon confirmed")
        pid = started["pid"]
        who = identity(pid)
        require(who[0] == os.getuid(), "standalone daemon not owned by fixture")
        daemon_version = started.get("version")
        require(isinstance(daemon_version, str) and re.fullmatch(r"[A-Za-z0-9.+-]{1,64}", daemon_version),
                "unsupported standalone daemon version shape")
        no_external_listener(pid)
        require(inventory() == 0, "fixture inventory not empty at baseline")
        log("daemon_started_before_manager", isDaemon=True, pid=pid, pgid=who[1], version=daemon_version,
            inventoryCount=0, tcpListeners="none_or_loopback")
        idle = counter_sample(pid)
        for _ in range(4):
            time.sleep(0.35)
            sample = counter_sample(pid)
            require(sum(growth(idle, sample).values()) < 16_384, "daemon not quiet before pull")
            idle = sample
        manager = sp.Popen([manager_path, "--loaded-poll-interval=0", "--log-level=error"], stdin=sp.PIPE,
                           stdout=sp.PIPE, stderr=sp.DEVNULL, start_new_session=True)
        require(manager.pid != who[1], "manager and daemon in same process group")
        probe_pull(manager, pid, who, idle)
        passed = True
    except Blocked as exc:
        log("not_passed", reason=str(exc))
    except (KeyError, TypeError, ValueError, OSError, KeyboardInterrupt, sp.SubprocessError) as exc:
        log("not_passed", reason=type(exc).__name__)
    finally:
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        if manager:
            try:
                stop_manager(manager)
            except (Blocked, OSError, sp.SubprocessError):
                log("cleanup_unverified", component="manager")
                passed = False
        if pid and who and who[0] == os.getuid():
            try:
                require(checked_daemon(status(), pid, who), "daemon identity changed; not stopping it")
                capture([LMS, "daemon", "down"], "daemon down", 30)
                for _ in range(10):
                    if status().get("status") == "not-running":
                        log("daemon_cleanup", status="down")
                        break
                    time.sleep(0.3)
                else:
                    raise Blocked("daemon did not stop")
            except (Blocked, OSError, ValueError, sp.SubprocessError):
                log("cleanup_unverified", component="daemon")
                passed = False
    return 0 if passed else 1


def stop(_sig, _frame):
    raise KeyboardInterrupt


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, stop)
    raise SystemExit(main(sys.argv[1]))
