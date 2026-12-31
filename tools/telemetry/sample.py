"""Measure system-wide load in the Graft lab without recording process or device names."""

import argparse
import ctypes
import json
import plistlib
import re
import subprocess
import sys
import time
from dataclasses import dataclass, field
from functools import cache
from pathlib import Path


@dataclass
class Counters:
    cpu: tuple[int, ...]  # idle first, followed by busy states
    disks: dict[int | str, tuple[int, int]]
    free: int
    swapouts: int
    available: int | None = None
    stalls: dict[str, int] = field(default_factory=dict)


def linux_counters(proc=Path("/proc")):
    cpu = (proc / "stat").read_text().splitlines()[0].split()
    user, nice, system, idle, wait, irq, soft, steal = map(int, cpu[1:9])
    memory = (proc / "meminfo").read_text()
    mem = {k: int(v) * 1024 for k, v in re.findall(r"^(MemFree|MemAvailable):\s+(\d+) kB", memory, re.M)}
    vm = dict(line.split() for line in (proc / "vmstat").read_text().splitlines())
    disks = {}
    for line in (proc / "diskstats").read_text().splitlines():
        fields = line.split()
        if re.fullmatch(r"(?:vd|sd)[a-z]+|nvme\d+n\d+", fields[2]):
            disks[fields[2]] = int(fields[5]) * 512, int(fields[9]) * 512
    stalls = {}
    for name in ("cpu", "memory", "io"):
        try:
            text = (proc / "pressure" / name).read_text()
        except FileNotFoundError:
            continue
        match = re.search(r"^some .*\btotal=(\d+)", text, re.M)
        if match:
            stalls[name] = int(match[1])
    return Counters((idle + wait + steal, user, nice, system, irq, soft), disks,
                    mem["MemFree"], int(vm["pswpout"]), mem.get("MemAvailable"), stalls)


@cache
def mach_host():
    lib = ctypes.CDLL(None)
    return lib, lib.mach_host_self()


def darwin_ticks():
    lib, host = mach_host()
    ticks = (ctypes.c_uint32 * 4)()
    size = ctypes.c_uint32(len(ticks))
    host_cpu_load_info = 3
    status = lib.host_statistics(host, host_cpu_load_info, ticks, ctypes.byref(size))
    if status or size.value != len(ticks):
        raise RuntimeError("failed to read Mach CPU ticks")
    user, system, idle, nice = ticks
    return idle, user, system, nice


def darwin_counters():
    vm = subprocess.check_output(["vm_stat"], timeout=3, text=True)
    size = re.search(r"page size of (\d+) bytes", vm)
    if not size:
        raise ValueError("vm_stat page size missing")
    pages = {k: int(v) for k, v in re.findall(r"^([^:\n]+):\s+(\d+)", vm, re.M)}
    query = ["ioreg", "-a", "-r", "-c", "IOBlockStorageDriver", "-d", "1"]
    registry = subprocess.check_output(query, timeout=3)
    disks = {}
    for entry in plistlib.loads(registry):
        stats = entry["Statistics"]
        disks[entry["IORegistryEntryID"]] = stats["Bytes (Read)"], stats["Bytes (Write)"]
    return Counters(darwin_ticks(), disks, pages["Pages free"] * int(size[1]), pages["Swapouts"])


def delta(before, after):
    if before is None or after is None or after < before:
        return None
    return after - before


def window(before, after, elapsed_us):
    ticks = [delta(a, b) for a, b in zip(before.cpu, after.cpu, strict=True)]
    total = sum(ticks) if None not in ticks else 0
    metrics = {
        "cpu_busy_pct": round(100 * sum(ticks[1:]) / total, 2) if total else None,
        "memory_free_bytes": after.free,
        "memory_available_bytes": after.available,
        "swapout_pages": delta(before.swapouts, after.swapouts),
    }
    for i, key in enumerate(("read_bytes", "write_bytes")):
        metrics[key] = None
        if before.disks and before.disks.keys() == after.disks.keys():
            changed = [delta(values[i], after.disks[disk][i]) for disk, values in before.disks.items()]
            if None not in changed:
                metrics[key] = sum(changed)
    for name in ("cpu", "memory", "io"):
        stalled = delta(before.stalls.get(name), after.stalls.get(name))
        metrics[name + "_stall_pct"] = round(100 * stalled / elapsed_us, 2) if stalled is not None else None
    return metrics


def sample(read, seconds, interval):
    previous = read()
    start = time.time_ns() // 1_000_000
    last = time.monotonic_ns()
    origin = last
    end = origin + seconds * 10**9
    step = interval * 10**9
    while last < end:
        target = min(origin + ((last - origin) // step + 1) * step, end)
        time.sleep(max(0, target - time.monotonic_ns()) / 10**9)
        current = read()
        stop = time.time_ns() // 1_000_000
        now = time.monotonic_ns()
        if stop <= start:
            raise RuntimeError("system clock moved backwards")
        yield {"system": sys.platform, "start_ms": start, "end_ms": stop,
               **window(previous, current, (now - last) / 1000)}
        previous, start, last = current, stop, now


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--seconds", type=int, required=True)
    parser.add_argument("--interval", type=int, choices=(1, 2), default=1)
    args = parser.parse_args()
    if not 1 <= args.seconds <= 90000:
        parser.error("--seconds must be between 1 and 90000")
    readers = {"darwin": darwin_counters, "linux": linux_counters}
    if sys.platform not in readers:
        parser.error("requires macOS or Linux")
    for record in sample(readers[sys.platform], args.seconds, args.interval):
        print(json.dumps(record), flush=True)
