"""Recover writer startup intervals from the single-node K3s lab."""

import re
import subprocess
from datetime import datetime
from pathlib import Path

RUNTIME_LOG = Path("/var/lib/rancher/k3s/agent/containerd/containerd.log")
STAGES = (
    ("schedule_to_sandbox_ms", "scheduled", "sandbox"),
    ("schedule_to_verify_ms", "scheduled", "verify"),
    ("verify_to_mount_ms", "verify", "mounted"),
    ("mount_to_sandbox_ms", "mounted", "sandbox"),
    ("sandbox_ms", "sandbox", "sandbox_ready"),
    ("sandbox_to_start_ms", "sandbox_ready", "start"),
    ("container_start_ms", "start", "running"),
)


EVENT_COUNTS = (
    "unhealthy_events", "mount_failures", "unbound_claim_failures",
    "attach_failures", "mount_timeouts", "other_mount_failures",
)


def mount_category(event):
    if event["reason"] == "FailedAttachVolume":
        return "attach_failures"
    message = event.get("message") or event.get("note") or ""
    if "PVC is not bound" in message:
        return "unbound_claim_failures"
    if "timed out" in message or "deadline exceeded" in message:
        return "mount_timeouts"
    return "other_mount_failures"


def milliseconds(timestamp):
    return round(datetime.fromisoformat(timestamp).timestamp() * 1000)


def node_records():
    journal = subprocess.check_output([
        "journalctl", "-u", "k3s", "--since=-5min", "--no-pager", "-o", "short-unix",
        "--grep=VerifyControllerAttachedVolume|MountVolume.MountDevice",
    ], timeout=5, text=True)
    with RUNTIME_LOG.open("rb") as stream:
        end = stream.seek(0, 2)
        length = min(end, 4 * 1024 * 1024)
        stream.seek(end - length)
        runtime = stream.read(length).decode(errors="replace")
    return journal.splitlines(), runtime.splitlines()


def _runtime_marks(pods, runtime, marks):
    containers = {}
    for pod in pods:
        uid = pod["metadata"]["uid"]
        for container in pod.get("status", {}).get("containerStatuses", []):
            if container["name"] == "postgres" and container.get("containerID"):
                containers[container["containerID"].removeprefix("containerd://")] = uid

    for raw in runtime:
        if "RunPodSandbox for" not in raw and "StartContainer for" not in raw:
            continue
        line = raw.replace(r'\"', '"')
        stamp = re.search(r'time="([^"]+)"', line)
        if not stamp:
            continue
        sandbox = re.search(r'RunPodSandbox for .*?uid:"([^"]+)"', line)
        start = re.search(r'StartContainer for "([^"]+)"', line)
        if sandbox and sandbox[1] in marks:
            key = "sandbox_ready" if "returns sandbox id" in line else "sandbox"
            marks[sandbox[1]].setdefault(key, milliseconds(stamp[1]))
        elif start and start[1] in containers:
            key = "running" if "returns successfully" in line else "start"
            marks[containers[start[1]]].setdefault(key, milliseconds(stamp[1]))


def _volume_marks(journal, marks):
    for line in journal:
        match = re.search(r'\(UID: "([^"]+)"\)', line.replace(r'\"', '"'))
        if not match or match[1] not in marks or "kubernetes.io/csi/" not in line:
            continue
        stages = marks[match[1]]
        when = round(float(line.split()[0]) * 1000)
        if "VerifyControllerAttachedVolume started" in line:
            stages.setdefault("verify", when)
        elif "MountVolume.MountDevice succeeded" in line:
            stages.setdefault("mounted", when)


def writer_trace(pods, events, journal, runtime):
    marks = {pod["metadata"]["uid"]: {} for pod in pods}
    _runtime_marks(pods, runtime, marks)
    _volume_marks(journal, marks)
    result = {uid: dict.fromkeys(EVENT_COUNTS, 0) for uid in marks}
    for event in events:
        target = event.get("involvedObject") or event.get("regarding") or {}
        uid = target.get("uid")
        if uid not in marks or target.get("kind", "Pod") != "Pod":
            continue
        reason = event.get("reason")
        if reason == "Scheduled" and event.get("eventTime"):
            marks[uid]["scheduled"] = milliseconds(event["eventTime"])
        series = event.get("series") or {}
        count = series.get("count") or event.get("count") or event.get("deprecatedCount") or 1
        if reason == "Unhealthy":
            result[uid]["unhealthy_events"] += count
        elif reason in ("FailedMount", "FailedAttachVolume"):
            result[uid]["mount_failures"] += count
            result[uid][mount_category(event)] += count

    for uid, stages in marks.items():
        for field, a, b in STAGES:
            valid = a in stages and b in stages and stages[b] >= stages[a]
            result[uid][field] = stages[b] - stages[a] if valid else None
    return result
