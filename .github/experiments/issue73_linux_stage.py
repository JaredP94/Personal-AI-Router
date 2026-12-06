#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Verify the pinned vendor bundle, then bootstrap without external networking."""
import hashlib
import os
from pathlib import Path, PurePosixPath
import platform
import re
import socket
import subprocess as sp
import sys
import tarfile

BASE = "https://llmster.lmstudio.ai/download/0.1.2-1-linux-x64.full"
PIN = ("9ebcc85ef667b38ddfb90c88dcbf77f5eb09a78812745c0896e4dacc9011e4a5cafdc6"
       "613fa905b3467df4e0891d3d46964ea9f70ee17699cd33f28780a8ac9d")
ARCHIVE = Path("llmster.tar.gz")
UNPACK = Path("bundle")
BOOT = UNPACK / "llmster"
LMS = Path.home() / ".lmstudio/bin/lms"
AGREEMENT = (r"(?:agree|accept|consent).{0,60}(?:terms|agreement|EULA)"
             r"|(?:terms of use|terms of service|license agreement|EULA)"
             r"|(?:sign in|log in|api token|api key)\s+(?:is\s+)?required")


class Stop(Exception):
    pass


def check(condition, reason):
    if not condition:
        raise Stop(reason)


def curl(url, cap, timeout, *args):
    result = sp.run(["/usr/bin/curl", "-qfSs", "--proto", "=https", "--connect-timeout", "15",
                     "--max-time", str(timeout), "--max-filesize", str(cap), *args, url],
                    stdin=sp.DEVNULL, stdout=sp.PIPE, stderr=sp.DEVNULL, timeout=timeout + 2)
    check(result.returncode == 0, f"vendor HTTPS request failed (curl {result.returncode})")
    return result.stdout


def x64_elf(path):
    description = sp.check_output(["/usr/bin/readelf", "-h", path], text=True, stderr=sp.DEVNULL)
    return (re.search(r"Class:\s+ELF64", description) and
            re.search(r"Machine:\s+Advanced Micro Devices X86-64", description) and
            re.search(r"Type:\s+(?:DYN|EXEC)\b", description))


def stage():
    check(curl(BASE + ".sha512", 256, 20) == PIN.encode(), "STOP: vendor sidecar does not match pinned SHA-512")
    curl(BASE + ".tar.gz", 2_000_000_000, 360, "--output", str(ARCHIVE))
    size = ARCHIVE.stat().st_size
    check(4 < size <= 2_000_000_000, "STOP: invalid vendor archive size")
    digest = hashlib.sha512()
    with ARCHIVE.open("rb") as raw:
        for chunk in iter(lambda: raw.read(4 * 1024 * 1024), b""):
            digest.update(chunk)
    check(digest.hexdigest() == PIN, "STOP: vendor archive failed full SHA-512 check")
    print(f"vendor_archive=0.1.2-1-linux-x64.full verified_all_bytes={size} sha512={PIN}", flush=True)
    check(hasattr(tarfile, "data_filter"), "safe tar extraction unavailable")
    UNPACK.mkdir(mode=0o700)
    total = count = bootstrap = 0
    with tarfile.open(ARCHIVE, "r|gz") as tar:
        def filtered(member, dest):
            nonlocal total, count, bootstrap
            count += 1
            total += member.size
            check(count <= 200_000 and total <= 9_000_000_000, "vendor archive exceeds expansion guard")
            path = PurePosixPath(member.name)
            check(not path.is_absolute() and ".." not in path.parts, "STOP: unexpected vendor archive path")
            check(not (len(path.parts) <= 2 and re.search(r"\b(?:eula|terms[-_ ]of[-_ ](?:use|service))\b",
                                                         path.name, re.IGNORECASE)),
                  "STOP: archive appears to include a new standalone agreement")
            if path == PurePosixPath("llmster"):
                check(member.isfile() and not bootstrap, "STOP: unexpected bootstrap archive entry")
                bootstrap += 1
            return tarfile.data_filter(member, dest)
        tar.extractall(UNPACK, filter=filtered)
    check(bootstrap == 1 and x64_elf(BOOT) and os.access(BOOT, os.X_OK),
          "STOP: unexpected vendor bootstrap file or architecture")
    print(f"vendor_archive_entries={count} uncompressed_member_bytes={total} bootstrap=ELF64_x86-64")
    ARCHIVE.unlink()  # fixture's staging archive, not vendor-managed storage


def bootstrap():
    adapters = {name for _, name in socket.if_nameindex()}
    check(adapters == {"lo"}, "STOP: vendor bootstrap must be offline")
    check(x64_elf(BOOT), "STOP: bootstrap file is not Linux x64 ELF")
    try:
        output = sp.run([BOOT.resolve(), "bootstrap"], stdin=sp.DEVNULL, stdout=sp.PIPE,
                        stderr=sp.STDOUT, timeout=150, env={**os.environ, "LMS_BOOTSTRAP_INSTALL_SH": "1"})
    except sp.TimeoutExpired as exc:
        check_agreement(exc.stdout or b"")
        raise Stop("offline vendor bootstrap timed out; no response sent") from None
    check_agreement(output.stdout)
    check(output.returncode == 0, f"offline vendor bootstrap failed (exit {output.returncode}; raw output withheld)")
    check(LMS.is_file() and x64_elf(LMS) and os.access(LMS, os.X_OK),
          "STOP: expected vendor installed CLI is not an executable Linux x64 ELF")
    print("offline_bootstrap=ok installed_cli=ELF64_x86-64 stdin=closed network=loopback_only")


def check_agreement(raw):
    check(not re.search(AGREEMENT, raw.decode(errors="replace"), re.IGNORECASE),
          "STOP: bootstrap output mentioned terms/agreement or sign-in; no response sent")


def main():
    check(os.getuid() != 0 and platform.system() == "Linux" and platform.machine() == "x86_64",
          "native unprivileged Linux x64 required")
    check(Path.home() == Path.cwd() / "home", "unexpected fixture HOME")
    {"stage": stage, "bootstrap": bootstrap}[sys.argv[1]]()


if __name__ == "__main__":
    try:
        main()
    except Stop as exc:
        print(str(exc), file=sys.stderr)
        raise SystemExit(1) from None
    except (OSError, ValueError, tarfile.TarError, sp.SubprocessError) as exc:
        print(f"vendor staging stopped ({type(exc).__name__}; raw output withheld)", file=sys.stderr)
        raise SystemExit(1) from None
