#!/usr/bin/env python3
"""Measure cold, same-revision and changed-revision staging plus writable checkout.

Run python3 tools/staging-writes.py [--mib 1024] on macOS or Linux with Git LFS
installed. The default creates about 1 GiB of compressible tracked files. Allow
8 GiB of free temporary space. Compare the same size, host, filesystem and Git
version before and after a change. Use a smaller size for development.

On macOS this runs on a private temporary APFS disk image and reads its virtual
block device's cumulative write bytes after a synchronous volume flush. On Linux
it reads the test process's kernel write_bytes counter, including waited-for Git
children. These are attributable writes at different layers, not SSD wear data.
"""

import argparse
import ctypes
import os
from pathlib import Path
import platform
import plistlib
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]


def read_counter():
    libc = ctypes.CDLL(None, use_errno=True)
    if libc.sync_volume_np(os.fsencode(os.environ["TMPDIR"]), 3) != 0:
        errno = ctypes.get_errno()
        raise OSError(errno, os.strerror(errno))
    raw = subprocess.check_output(["ioreg", "-a", "-r", "-l", "-c", "IOBlockStorageDriver", "-d", "2"])
    disk = os.environ["COOP_STAGING_BENCH_DEVICE"]
    for driver in plistlib.loads(raw):
        if any(child.get("BSD Name") == disk for child in driver.get("IORegistryEntryChildren", [])):
            return driver["Statistics"]["Bytes (Write)"]
    raise RuntimeError(f"temporary block device {disk} has no write counter")


def run(mib):
    if platform.system() not in ("Darwin", "Linux"):
        raise RuntimeError("write accounting requires macOS or Linux")
    with tempfile.TemporaryDirectory(prefix="coop-staging-writes-") as temp:
        base = Path(temp)
        binary = base / "staging.test"
        subprocess.run(["go", "test", "-c", "-tags", "stagingbench", "-o", str(binary),
                        "./internal/workerconnector"], cwd=ROOT, check=True)
        volume = base / "volume"
        volume.mkdir()
        env = dict(os.environ, COOP_STAGING_BENCH_MIB=str(mib), TMPDIR=str(volume))
        disk = None
        if platform.system() == "Darwin":
            image = base / "bench.sparseimage"
            subprocess.run(["hdiutil", "create", "-quiet", "-size", f"{8 * mib + 512}m", "-type",
                            "SPARSE", "-fs", "Case-sensitive APFS", "-volname", "CoopBench", str(image)], check=True)
            attachment = subprocess.check_output(["hdiutil", "attach", "-nobrowse", "-mountpoint",
                                                  str(volume), "-plist", str(image)])
            disk = next(entry["dev-entry"] for entry in plistlib.loads(attachment)["system-entities"]
                        if entry.get("content-hint") == "GUID_partition_scheme")
            env["COOP_STAGING_BENCH_DEVICE"] = Path(disk).name
        try:
            subprocess.run([str(binary), "-test.v", "-test.run", "^TestStagingWrites$", "-test.timeout=30m"],
                           cwd=ROOT / "internal" / "workerconnector", env=env, check=True)
        finally:
            if disk:
                subprocess.run(["hdiutil", "detach", disk], check=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mib", type=int, default=1024)
    parser.add_argument("--read-counter", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.read_counter:
        print(read_counter())
    elif not 1 <= args.mib <= 4096:
        parser.error("--mib must be between 1 and 4096")
    else:
        run(args.mib)
