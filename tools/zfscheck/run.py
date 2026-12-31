"""Compare repeated clone reclamation in two isolated file-backed ZFS pools."""

import argparse
import json
import os
import re
import secrets
import socket
import subprocess
import sys
import tempfile
import time
import uuid
from contextlib import contextmanager
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from zfscheck import block_usage


def command(*args):
    return subprocess.check_output(args, text=True, timeout=30).strip()


def require_guest():
    if not (sys.platform == "linux" and os.geteuid() == 0 and
            re.fullmatch(r"lima-graft-m0-(m3|workloads|zfscheck)-[a-z0-9]+", socket.gethostname()) and
            Path.cwd() == Path("/tmp/graft-lab") and Path("/var/tmp/graft-vdev").is_file()):
        raise SystemExit("requires a disposable Graft ZFS, M3 or workload guest")


@contextmanager
def private_pool():
    require_guest()
    pool = "graftcheck" + secrets.token_hex(8)
    directory = Path(tempfile.mkdtemp(prefix=pool + "-", dir="/var/tmp"))
    device = directory / "disk"
    with device.open("xb") as stream:
        stream.truncate(1 << 30)
    command("zpool", "create", "-o", "ashift=12", "-m", "none", pool, device)
    try:
        yield pool, directory
    finally:
        if str(device) not in command("zpool", "status", "-P", pool).split():
            raise RuntimeError(f"refusing cleanup of unexpected device in {pool}")
        command("zpool", "destroy", pool)
        device.unlink()
        for mount in (directory / "branch", directory / "seed"):
            if mount.exists():
                mount.rmdir()
        directory.rmdir()


def sample(pool, snapshot):
    names = command("zfs", "list", "-Hr", "-t", "all", "-o", "name", pool)
    if set(names.splitlines()) != {pool, snapshot.split("@")[0], snapshot}:
        raise RuntimeError(f"unexpected dataset inventory: {names}")
    for _ in range(3):
        command("zpool", "sync", "-f", pool)
    counters = command("zpool", "list", "-Hp", "-o", "allocated,freeing", pool)
    allocated, freeing = map(int, counters.split())
    return {"allocated_bytes": allocated, "freeing_bytes": freeing, **block_usage(pool)}


def experiment(pool, directory, args, rotate):
    seed = directory / "seed"
    branch = directory / "branch"
    source = f"{pool}/pvc-{uuid.uuid4()}"
    command("zfs", "create", "-o", f"mountpoint={seed}", source)
    snapshot = f"{source}@snapshot-{uuid.uuid4()}"
    command("zfs", "snapshot", snapshot)
    rotations = 0

    def record(cycle, cooled=False):
        print(json.dumps({
            "pool": pool, "rotate": rotate, "rotations": rotations, "cycle": cycle,
            "write_bytes": args.write_bytes, "cooled": cooled, **sample(pool, snapshot),
        }), flush=True)

    record(0)
    payload = b"x" * args.write_bytes
    for cycle in range(1, args.cycles + 1):
        clone = f"{pool}/pvc-{uuid.uuid4()}"
        command("zfs", "clone", "-o", f"mountpoint={branch}", snapshot, clone)
        if payload:
            if not branch.is_mount():
                raise RuntimeError("clone was not mounted")
            with (branch / "payload").open("xb") as stream:
                stream.write(payload)
                stream.flush()
                os.fsync(stream.fileno())
        command("zfs", "destroy", clone)
        if rotate and cycle % args.rotate_every == 0:
            command("zfs", "destroy", snapshot)
            rotations += 1
            snapshot = f"{source}@snapshot-{uuid.uuid4()}"
            command("zfs", "snapshot", snapshot)
        if cycle % args.interval == 0 or cycle == args.cycles:
            record(cycle)
    time.sleep(20)
    record(args.cycles, cooled=True)


def options(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cycles", type=int, default=1500)
    parser.add_argument("--interval", type=int, default=250)
    parser.add_argument("--rotate-every", type=int, default=60)
    parser.add_argument("--no-write", dest="write_bytes", action="store_const", const=0, default=65536)
    args = parser.parse_args(argv)
    if not (1 <= args.cycles <= 10000 and args.interval >= 1 and 1 <= args.rotate_every <= args.cycles):
        parser.error("use 1 to 10000 cycles, a positive interval and at least one rotation")
    return args


if __name__ == "__main__":
    settings = options(sys.argv[1:])
    for enabled in (False, True):
        with private_pool() as (name, root):
            experiment(name, root, settings, enabled)
        print(json.dumps({"removed": name}), flush=True)
