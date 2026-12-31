"""Exercise both installed teams repeatedly inside the disposable pilot guest."""

import datetime
import json
import os
import socket
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from threading import Lock

TOOLS = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(TOOLS))
sys.path.insert(0, str(TOOLS / "m3"))
from connectivity import writer_timings
from diagnostics import manager_metrics
from zfscheck import block_usage
from lifecycle import Team, check, kubectl, lab_workspace

TEAMS = ("alpha", "beta")
DAY = 86400
TTL = 45
INTERVAL = 60


def emit(event, *, manager_working_set_bytes, **fields):
    now = datetime.datetime.now(datetime.UTC).isoformat()
    print(json.dumps({
        "endurance": event, "time": now,
        "manager_working_set_bytes": manager_working_set_bytes,
        "manager_metrics": manager_metrics(manager_working_set_bytes),
        **fields,
    }), flush=True)


def manager_sample():
    path = f"/api/v1/nodes/{socket.gethostname()}/proxy/stats/summary"
    summary = json.loads(kubectl("get", "--raw", path))
    usage = {}
    for team in TEAMS:
        namespace = f"graft-{team}-system"
        for pod in summary["pods"]:
            ref = pod["podRef"]
            if ref["namespace"] != namespace:
                continue
            for container in pod["containers"]:
                if container["name"] == "manager":
                    key = f"{team}/{ref['uid']}/{container['startTime']}"
                    usage[key] = (container.get("memory") or {}).get("workingSetBytes", 0)
    return usage


def managers(previous=None, restarted=None):
    deadline = time.monotonic() + 45
    while True:
        memory = manager_sample()
        ready = True
        for team in TEAMS:
            replicas = {key for key in memory if key.startswith(team + "/")}
            if len(replicas) != 2 or any(memory[key] <= 0 for key in replicas):
                ready = False
                break
            if team == restarted:
                ready = ready and replicas.isdisjoint(previous)
            elif previous:
                check(replicas <= previous.keys(), f"unexpected {team} manager replacement or restart")
        if ready:
            return memory
        if time.monotonic() >= deadline:
            raise TimeoutError(f"manager rollout or memory sample incomplete: {memory}")
        time.sleep(2)


def datasets():
    rows = subprocess.check_output(
        ["zfs", "list", "-Hpr", "-t", "all", "-o", "name,used,origin", "graft"],
        text=True, timeout=20,
    )
    return {name: (int(used), origin) for name, used, origin in map(str.split, rows.splitlines())}


def allocated():
    return int(subprocess.check_output(["zpool", "list", "-Hp", "-o", "allocated", "graft"], timeout=20))


def idle_storage():
    subprocess.run(["zpool", "sync", "graft"], timeout=20, check=True)
    counters = subprocess.check_output(
        ["zpool", "list", "-Hp", "-o", "allocated,freeing", "graft"], text=True, timeout=20,
    )
    total, freeing = map(int, counters.split())
    rows = subprocess.check_output(
        ["zfs", "list", "-Hp", "-d", "1", "-t", "filesystem,volume", "-o", "name,used", "graft"],
        text=True, timeout=20,
    )
    seeds = {name: int(used) for name, used in map(str.split, rows.splitlines()) if name != "graft"}
    check(len(seeds) == len(TEAMS) and min(seeds.values()) > 0, f"expected one seed per team: {seeds}")
    used = sum(seeds.values())
    return {
        "pool_idle_bytes": total,
        "pool_freeing_bytes": freeing,
        "dataset_used_bytes": used,
        "pool_residual_bytes": total - used,
    }


def inventory():
    resources = "pv,volumesnapshotcontents,zfsvolumes,zfssnapshots"
    names = kubectl("get", resources, "-A", "-o", "name").splitlines()
    return set(names) | datasets().keys()


def reclaimed(baseline):
    deadline = time.monotonic() + 60
    while True:
        current = inventory()
        check(baseline <= current, f"lost seed storage {baseline - current}")
        if current == baseline:
            return
        if time.monotonic() >= deadline:
            raise TimeoutError(f"storage still allocated {current - baseline}")
        time.sleep(1)


def private_bytes(team, uid, storage):
    def volume(*selector):
        pv = kubectl("-n", team.runtime, "get", "pvc", *selector, "-o", "jsonpath={.items[*].spec.volumeName}")
        check(pv and " " not in pv, f"{team.name} requires one bound volume for {selector}")
        return "graft/" + pv

    source = volume("--field-selector", "metadata.name=seed")
    snapshot = f"{source}@snapshot-{team.snapshot}"
    clone = volume("-l", f"graft.dev/branch-uid={uid}")
    for name in (source, snapshot, clone):
        check(name in storage, f"{team.name} missing dataset {name}")
    used, origin = storage[clone]
    check(storage[source][0] > 0 and used > 0, f"{team.name} empty seed or clone")
    check(origin == snapshot, f"{team.name} clone has unexpected origin {origin}")
    return used


def migrate(team, peer, sample):
    launch = time.time_ns() // 1_000_000
    result = subprocess.run(
        ["bash", "tools/m3/client.sh", team.name, sample["uid"], peer.name, "independent"],
        stdout=subprocess.PIPE, text=True, timeout=150, check=True,
    )

    def metric(name):
        values = [line.removeprefix(name + "=") for line in result.stdout.splitlines()
                  if line.startswith(name + "=")]
        check(len(values) == 1 and values[0].isdigit(), f"{team.name} missing or invalid {name}")
        return int(values[0])

    query = metric("authenticated_ms")
    attempts = metric("connection_attempts")
    ready = sample["request_ms"] + sample["ready_ms"]
    check(ready <= launch <= query, f"{team.name} inconsistent client timestamps")
    check(1 <= attempts <= 5, f"{team.name} invalid connection attempts")
    sample.update(query_ms=query - sample["request_ms"], launch_delay_ms=launch - ready,
                  client_ms=query - launch, retries=attempts - 1)


def exercise(pool, teams, number, identities):
    reserved = set()
    lock = Lock()

    def branch(team, peer, expiry):
        start = time.time_ns() // 1_000_000
        uid = team.request(ttl=f"{TTL}s" if expiry else "30m")["uid"]
        with lock:
            check(isinstance(uid, str) and uid.strip(), "missing branch identity")
            check(uid not in identities and uid not in reserved, "branch identity reused")
            reserved.add(uid)
        team.ready(uid)
        ready = time.time_ns() // 1_000_000 - start
        sample = {"uid": uid, "request_ms": start, "ready_ms": ready, "expiry": expiry}
        migrate(team, peer, sample)
        team.slots(1)
        return sample

    def deny(team, peer, sample):
        team.client(sample["uid"], peer, "deny")

    samples = list(pool.map(branch, teams, reversed(teams), (number % 2 == 1, number % 2 == 0)))
    list(pool.map(deny, teams, reversed(teams), samples))
    identities.update(reserved)
    return samples


def close(team, sample):
    if sample["expiry"]:
        team.wait_gone("pr-412")
    else:
        team.remove("pr-412", sample["uid"])
    elapsed = time.time_ns() // 1_000_000 - sample["request_ms"]
    if sample["expiry"]:
        # Kubernetes truncates the creation timestamp to whole seconds.
        check(elapsed >= (TTL - 1) * 1000, f"{team.name} expired too early")
    sample["gone_ms"] = elapsed
    team.slots(0)
    for namespace, resources, selector in (
        (team.preview, "databasebranches,secrets,pods", []),
        (team.runtime, "pods,pvc,services,secrets,networkpolicies", ["-l", "graft.dev/branch-uid"]),
    ):
        remaining = kubectl("-n", namespace, "get", resources, *selector, "-o", "name")
        check(not remaining, f"residual resources in {namespace}: {remaining}")


def cycle(number, baseline, identities):
    with lab_workspace() as directory, ThreadPoolExecutor(max_workers=2) as pool:
        teams = [Team(name, directory) for name in TEAMS]
        samples = exercise(pool, teams, number, identities)
        subprocess.run(["zpool", "sync", "graft"], timeout=20, check=True)
        storage = datasets()
        for team, sample in zip(teams, samples, strict=True):
            uid = sample["uid"]
            sample["writer"] = writer_timings(team.runtime, team.preview, [uid])[uid]
            sample["private_bytes"] = private_bytes(team, sample["uid"], storage)
        busy = allocated()
        cleanup = time.monotonic()
        list(pool.map(close, teams, samples))
        reclaimed(baseline)
        return {
            "branches": dict(zip(TEAMS, samples, strict=True)),
            "pool_active_bytes": busy,
            "drain_ms": round((time.monotonic() - cleanup) * 1000),
            **idle_storage(),
        }


def rotate(team, baseline, memory):
    namespace = f"graft-{team}-db"

    def golden():
        return kubectl("-n", namespace, "get", "volumesnapshot/golden", "-o", "jsonpath={.metadata.uid}")

    before = golden()
    subprocess.run(["bash", "tools/m3/rotate.sh", team], timeout=240, check=True)
    after = golden()
    pin = kubectl("-n", namespace, "get", "databasetemplate/main-pg", "-o", "jsonpath={.spec.snapshotUID}")
    check(before and after and before != after == pin, f"{team} template did not rotate")
    expected = {name.replace(before, after) for name in baseline}
    check(len(expected - baseline) == 3, f"{team} missing snapshot content, driver snapshot or ZFS snapshot")
    reclaimed(expected)

    rollout = ("-n", f"graft-{team}-system", "rollout")
    kubectl(*rollout, "restart", "deployment/graft-manager")
    kubectl(*rollout, "status", "deployment/graft-manager", "--timeout=120s")
    memory = managers(memory, restarted=team)
    emit("rotation", team=team, previous=before, current=after, manager_working_set_bytes=memory)
    return expected, memory


def run(seconds, rotation="1"):
    if not 120 <= seconds <= DAY:
        raise ValueError("GRAFT_SOAK_SECONDS must be between 120 and 86400")
    if rotation not in ("0", "1"):
        raise ValueError("GRAFT_SOAK_ROTATE must be 0 or 1")
    rotation_enabled = rotation == "1"
    with lab_workspace():
        baseline = inventory()
        memory = managers()
        storage = idle_storage()
        emit("start", target_seconds=seconds, blocks=block_usage(), inventory=sorted(baseline),
             rotation_enabled=rotation_enabled, manager_working_set_bytes=memory, **storage)
    identities = set()
    started = time.monotonic()
    wall = time.time()
    number = 0
    rotations = 0
    next_blocks = 3600
    verify_rotation = False
    while verify_rotation or time.monotonic() - started < seconds:
        number += 1
        before = time.monotonic()
        result = cycle(number, baseline, identities)
        memory = managers(memory)
        elapsed = time.monotonic() - started
        check(abs(time.time() - wall - elapsed) < 10, "wall clock discontinuity during workload")
        if elapsed >= next_blocks:
            result["blocks"] = block_usage()
            next_blocks += 3600
        emit("cycle", number=number, elapsed_seconds=round(elapsed, 3),
             manager_working_set_bytes=memory, **result)
        verify_rotation = rotation_enabled and elapsed >= rotations * 3600 and rotations * 3600 < seconds
        if verify_rotation:
            baseline, memory = rotate("alpha", baseline, memory)
            rotations += 1
        remaining = min(before + INTERVAL, started + seconds) - time.monotonic()
        if remaining > 0:
            time.sleep(remaining)
    elapsed = time.monotonic() - started
    check(abs(time.time() - wall - elapsed) < 10, "wall clock discontinuity at completion")
    reclaimed(baseline)
    memory = managers(memory)
    storage = idle_storage()
    emit("complete", cycles=number, blocks=block_usage(), rotations=rotations, branches=len(identities),
         rotation_enabled=rotation_enabled, full_day=seconds == DAY and rotation_enabled,
         elapsed_seconds=round(elapsed, 3), manager_working_set_bytes=memory, **storage)


if __name__ == "__main__":
    run(int(os.getenv("GRAFT_SOAK_SECONDS", DAY)), os.getenv("GRAFT_SOAK_ROTATE", "1"))
