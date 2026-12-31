"""Observe repeated Graft admission races from inside the disposable ZFS guest."""

import datetime
import json
import os
import socket
import subprocess
import sys
import time
from array import array
from collections import defaultdict
from pathlib import Path

TOOLS = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(TOOLS))
from connectivity import writer_timings

PREVIEW = "graft-preview"
RUNTIME = "graft-db"
SLOTS = 10
CLIENT = (TOOLS / "connectivity/read.sh").read_text() + Path(__file__).with_name("client.sh").read_text()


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


def measurements(submitted, ready, launched, pods):
    samples = {}
    seen = set()
    for pod in pods:
        uid = pod["metadata"]["labels"]["graft.dev/client"]
        if uid not in ready or uid not in launched or uid in seen:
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
        first, sent, received, query, commit, attempt = map(int, message.split())
        start, available = ready[uid]
        launch = launched[uid]
        if not start <= available <= launch <= first <= sent <= received <= query <= commit:
            raise ValueError("inconsistent branch timestamps")
        if not 0 < submitted < start + 1000 or submitted > launch:
            raise ValueError("inconsistent submission timestamp")
        if not 1 <= attempt <= 5 or (attempt == 1) != (first == sent):
            raise ValueError("inconsistent retry count")
        samples[uid] = {
            "ready_ms": available - start,
            "ready_to_launch_ms": launch - available,
            "client_startup_ms": first - launch,
            "retries": attempt - 1,
            "retry_ms": sent - first,
            "connect_ms": received - sent,
            "query_return_ms": query - received,
            "query_ms": query - start,
            "submitted_query_ms": query - submitted,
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


def provisioning(ready, claims, volumes):
    by_name = {volume["metadata"]["name"]: volume for volume in volumes}
    for claim in claims:
        meta = claim["metadata"]
        uid = meta["labels"]["graft.dev/branch-uid"]
        volume = by_name.get(claim["spec"]["volumeName"])
        if (not volume or volume["spec"]["claimRef"]["uid"] != meta["uid"]
                or volume["status"]["phase"] != "Bound"):
            raise ValueError("expected a bound volume for each claim")
        start, available = ready[uid]
        requested = timestamp(meta["creationTimestamp"])
        bound = timestamp(volume["status"]["lastPhaseTransitionTime"])
        if not start <= requested <= bound <= available:
            raise ValueError("inconsistent provisioning timestamps")
        yield uid, {
            "claim_ms": requested - start,
            "binding_ms": bound - requested,
            "bound_to_ready_ms": available - bound,
        }


def exercise(gib, seed, submitted):
    launched = {}
    peak = 0
    deadline = time.monotonic() + 180
    while True:
        ready = ready_branches(items(PREVIEW, "databasebranches"))
        if launched.keys() - ready.keys():
            raise RuntimeError("branch lost readiness during workload")
        pending = ready.keys() - launched
        if pending:
            pods = [client_pod(uid, gib) for uid in pending]
            manifest = {"apiVersion": "v1", "kind": "List", "items": pods}
            launched.update(dict.fromkeys(pending, time.time_ns() // 1_000_000))
            kubectl(PREVIEW, "create", "-f", "-", stdin=json.dumps(manifest))

        clients = items(PREVIEW, "pods", "-l", "graft.dev/client")
        samples = measurements(submitted, ready, launched, clients)
        if len(samples) == SLOTS:
            command("zpool", "sync", "graft")
        storage = allocations(seed)
        peak = max(peak, sum(storage.values()))
        if len(samples) == SLOTS:
            claims = items(RUNTIME, "pvc", "-l", "graft.dev/branch-uid")
            verify_storage(claims, storage, ready)
            for uid, stages in provisioning(ready, claims, items(RUNTIME, "pv")):
                samples[uid].update(stages)
            for uid, stages in writer_timings(RUNTIME, PREVIEW, samples).items():
                samples[uid].update(stages)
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
        middle = n // 2
        result["median"] = ordered[middle] if n % 2 else (ordered[middle - 1] + ordered[middle]) / 2
        result["p95"] = ordered[(95 * n - 1) // 100]
    return result


def run(gib, rounds):
    if gib not in (1, 10, 50) or not 1 <= rounds <= 5000:
        raise ValueError("expected 1, 10 or 50 GiB and 1 to 5000 rounds")
    seed = "graft/" + kubectl(RUNTIME, "get", "pvc/seed", "-o", "jsonpath={.spec.volumeName}")
    wait_quota(0)
    identities = set()
    metrics = defaultdict(lambda: array("q"))
    cleanups = []
    peaks = []
    for number in range(1, rounds + 1):
        print(f"Workload round {number} of {rounds}", flush=True)
        report = command("./scale", timeout=75)
        print(report, flush=True)
        submitted = json.loads(report.splitlines()[-1])["submitted_ms"]
        wait_quota(SLOTS)
        samples, peak = exercise(gib, seed, submitted)
        if not identities.isdisjoint(samples):
            raise ValueError("branch identity reused")
        elapsed = cleanup(seed)
        print(json.dumps({"round": number, "samples": samples, "cleanup_ms": elapsed,
                          "sampled_peak_bytes": peak}), flush=True)
        identities.update(samples)
        for sample in samples.values():
            for key, value in sample.items():
                column = metrics[key]
                if value is not None:
                    column.append(value)
        cleanups.append(elapsed)
        peaks.append(peak)
    summary = {"payload_gib": gib, "rounds": rounds, "admitted": len(identities),
               "quota_denials": rounds * (100 - SLOTS), "cleanup_ms": distribution(cleanups),
               "sampled_peak_bytes": distribution(peaks)}
    for key, values in metrics.items():
        summary[key] = distribution(values) if values else None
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
