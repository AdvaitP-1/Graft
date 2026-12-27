"""Observe repeated Graft admission races from inside the disposable ZFS guest."""

import datetime
import json
import os
import socket
import statistics
import subprocess
import sys
import time
from pathlib import Path

PREVIEW = "graft-preview"
RUNTIME = "graft-db"
SLOTS = 10
CLIENT = Path(__file__).with_name("client.sh").read_text()


def command(*args, stdin=None, timeout=60):
    result = subprocess.run(args, input=stdin, text=True, stdout=subprocess.PIPE,
                            timeout=timeout, check=True)
    return result.stdout.strip()


def kubectl(namespace, *args, **kwargs):
    return command("kubectl", "-n", namespace, *args, **kwargs)


def items(namespace, resource, *args):
    return json.loads(kubectl(namespace, "get", resource, *args, "-o", "json"))["items"]


def wait_quota(count):
    deadline = time.monotonic() + 120
    while True:
        used = kubectl(PREVIEW, "get", "quota/branch-limit",
                       "-o", r"jsonpath={.status.used.count/databasebranches\.graft\.dev}")
        if used == str(count):
            return
        if time.monotonic() >= deadline:
            raise TimeoutError(f"expected {count} occupied slots, saw {used!r}")
        time.sleep(1)


def client_pod(uid, gib):
    return {
        "apiVersion": "v1", "kind": "Pod",
        "metadata": {"name": f"migration-{uid}", "labels": {"graft.dev/client": uid}},
        "spec": {
            "automountServiceAccountToken": False,
            "restartPolicy": "Never",
            "containers": [{
                "name": "client", "image": os.environ["PG_IMAGE"],
                "imagePullPolicy": "IfNotPresent",
                "command": ["sh", "-ec", CLIENT],
                "env": [{"name": "BRANCH_UID", "value": uid},
                        {"name": "PAYLOAD_END", "value": str(gib * 1048576)}],
                "volumeMounts": [{"name": "db", "mountPath": "/db", "readOnly": True}],
            }],
            "volumes": [{"name": "db", "secret": {"secretName": f"graft-{uid}"}}],
        },
    }


def timestamp(instant):
    return round(datetime.datetime.fromisoformat(instant).timestamp() * 1000)


def ready_branches(branches):
    if len(branches) != SLOTS:
        raise ValueError(f"expected {SLOTS} live branches, saw {len(branches)}")
    ready = {}
    for branch in branches:
        meta = branch["metadata"]
        status = branch.get("status", {})
        if status.get("phase") == "Failed":
            raise RuntimeError(f"admitted branch failed: {meta['name']}")
        for condition in status.get("conditions", []):
            if condition["type"] == "Ready" and condition["status"] == "True":
                uid = meta["uid"]
                if status["secretName"] != f"graft-{uid}" or uid in ready:
                    raise ValueError("invalid branch identity")
                ready[uid] = (timestamp(meta["creationTimestamp"]), timestamp(condition["lastTransitionTime"]))
    return ready


def measurements(ready, pods):
    samples = {}
    seen = set()
    for pod in pods:
        uid = pod["metadata"]["labels"]["graft.dev/client"]
        if uid not in ready or uid in seen:
            raise ValueError("unexpected migration client")
        seen.add(uid)
        status = pod.get("status", {})
        phase = status.get("phase")
        if phase not in ("Failed", "Succeeded"):
            continue
        terminated = status["containerStatuses"][0]["state"]["terminated"]
        message = terminated.get("message", "").strip()
        if phase == "Failed":
            stage = message if message in ("migration", "connection", "integrity") else "startup"
            raise RuntimeError(f"admitted branch {uid} failed during {stage}")
        query, commit = map(int, message.split())
        start, available = ready[uid]
        if not start <= available <= query <= commit:
            raise ValueError("inconsistent branch timestamps")
        samples[uid] = {
            "ready_ms": available - start,
            "query_ms": query - start,
            "commit_ms": commit - start,
            "migration_ms": commit - query,
        }
    return samples


def allocations(seed):
    listing = command("zfs", "list", "-Hpr", "-t", "filesystem", "-o", "name,used,origin", "graft")
    clones = {}
    snapshot = None
    for line in listing.splitlines():
        dataset, used, origin = line.split()
        if dataset in ("graft", seed):
            continue
        if not origin.startswith(seed + "@") or (snapshot and origin != snapshot):
            raise ValueError(f"unexpected origin for {dataset}")
        snapshot = origin
        clones[dataset] = int(used)
    return clones


def verify_storage(claims, storage, ready):
    owners = {claim["metadata"]["labels"]["graft.dev/branch-uid"] for claim in claims}
    volumes = {"graft/" + claim["spec"]["volumeName"] for claim in claims}
    if len(claims) != SLOTS or owners != ready.keys():
        raise ValueError("expected a distinct claim for every admission")
    if len(volumes) != SLOTS or volumes != storage.keys():
        raise ValueError("expected a distinct ZFS clone for every claim")


def exercise(gib, seed):
    launched = set()
    peak = 0
    deadline = time.monotonic() + 180
    while True:
        ready = ready_branches(items(PREVIEW, "databasebranches"))
        if not launched.issubset(ready):
            raise RuntimeError("branch lost readiness during workload")
        pending = ready.keys() - launched
        if pending:
            pods = [client_pod(uid, gib) for uid in pending]
            manifest = {"apiVersion": "v1", "kind": "List", "items": pods}
            kubectl(PREVIEW, "create", "-f", "-", stdin=json.dumps(manifest))
            launched.update(pending)

        samples = measurements(ready, items(PREVIEW, "pods", "-l", "graft.dev/client"))
        if len(samples) == SLOTS:
            command("zpool", "sync", "graft")
        storage = allocations(seed)
        peak = max(peak, sum(storage.values()))
        if len(samples) == SLOTS:
            claims = items(RUNTIME, "pvc", "-l", "graft.dev/branch-uid")
            verify_storage(claims, storage, ready)
            return samples, peak
        if time.monotonic() >= deadline:
            raise TimeoutError(f"{len(ready)} ready, {len(samples)} finished out of {SLOTS} admitted")
        time.sleep(0.5)


def cleanup(seed):
    kubectl(PREVIEW, "delete", "pod", "-l", "graft.dev/client", "--timeout=30s")
    start = time.monotonic()
    kubectl(PREVIEW, "delete", "databasebranches", "--all", "--timeout=180s", timeout=190)
    wait_quota(0)
    if kubectl(PREVIEW, "get", "secrets", "-o", "name"):
        raise RuntimeError("client credential leak")
    resources = "pods,pvc,services,secrets,networkpolicies"
    if kubectl(RUNTIME, "get", resources, "-l", "graft.dev/branch-uid", "-o", "name"):
        raise RuntimeError("runtime resource leak")
    deadline = time.monotonic() + 60
    while allocations(seed):
        if time.monotonic() >= deadline:
            raise TimeoutError("storage reclamation timed out")
        time.sleep(1)
    return round((time.monotonic() - start) * 1000)


def distribution(values):
    ordered = sorted(values)
    n = len(ordered)
    result = {"count": n, "max": ordered[-1]}
    if n >= 100:
        result["median"] = statistics.median(ordered)
        result["p95"] = ordered[(95 * n - 1) // 100]
    return result


def run(gib, rounds):
    if gib not in (1, 10, 50) or not 1 <= rounds <= 5000:
        raise ValueError("expected 1, 10 or 50 GiB and 1 to 5000 rounds")
    seed = "graft/" + kubectl(RUNTIME, "get", "pvc/seed", "-o", "jsonpath={.spec.volumeName}")
    wait_quota(0)
    observations = {}
    cleanups = []
    peaks = []
    for number in range(1, rounds + 1):
        print(f"Workload round {number} of {rounds}", flush=True)
        print(command("./scale", timeout=75), flush=True)
        wait_quota(SLOTS)
        samples, peak = exercise(gib, seed)
        if samples.keys() & observations.keys():
            raise ValueError("branch identity reused")
        elapsed = cleanup(seed)
        print(json.dumps({"round": number, "samples": samples, "cleanup_ms": elapsed,
                          "sampled_peak_bytes": peak}), flush=True)
        observations.update(samples)
        cleanups.append(elapsed)
        peaks.append(peak)
    summary = {"payload_gib": gib, "rounds": rounds, "admitted": len(observations),
               "quota_denials": rounds * (100 - SLOTS), "cleanup_ms": distribution(cleanups),
               "sampled_peak_bytes": distribution(peaks)}
    for key in ("ready_ms", "query_ms", "commit_ms", "migration_ms"):
        summary[key] = distribution(s[key] for s in observations.values())
    print(json.dumps({"workload": summary}))


if __name__ == "__main__":
    if (not socket.gethostname().startswith("lima-graft-m0-workloads-")
            or os.environ.get("KUBECONFIG") != "/etc/rancher/k3s/k3s.yaml"
            or Path.cwd() != Path("/tmp/graft-lab")):
        sys.exit("requires disposable Graft workload guest")
    try:
        run(int(os.environ["GRAFT_SCALE_GIB"]), int(os.getenv("GRAFT_WORKLOAD_ROUNDS", "10")))
    except (RuntimeError, ValueError, OSError, subprocess.SubprocessError) as error:
        sys.exit(f"Workload failed: {error}")
