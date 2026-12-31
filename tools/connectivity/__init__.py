"""Collect writer startup diagnostics after the measured client workload."""

import json
import subprocess
from datetime import datetime

from startup import EVENT_COUNTS, STAGES, node_records, writer_trace


def _items(namespace, resource, *selectors):
    command = ["kubectl", "-n", namespace, "get", resource, *selectors, "-o", "json"]
    return json.loads(subprocess.check_output(command, timeout=5))["items"]


def _transition(obj, kind):
    for condition in obj.get("status", {}).get("conditions", []):
        if condition["type"] == kind and condition["status"] == "True":
            return condition.get("lastTransitionTime")
    return None


def _elapsed(start, end):
    if not start or not end:
        return None
    seconds = (datetime.fromisoformat(end) - datetime.fromisoformat(start)).total_seconds()
    return round(seconds * 1000) if seconds >= 0 else None


def _timings(branch, pod):
    created = pod.get("metadata", {}).get("creationTimestamp")
    scheduled = _transition(pod, "PodScheduled")
    containers = pod.get("status", {}).get("containerStatuses", [])
    writer = next((c for c in containers if c["name"] == "postgres"), {})
    started = writer.get("state", {}).get("running", {}).get("startedAt")
    ready = _transition(pod, "Ready")
    return {
        "pod_create_ms": _elapsed(branch.get("metadata", {}).get("creationTimestamp"), created),
        "pod_schedule_ms": _elapsed(created, scheduled),
        "pod_start_ms": _elapsed(scheduled, started),
        "postgres_ready_ms": _elapsed(started, ready),
        "publish_ms": _elapsed(ready, _transition(branch, "Ready")),
        "writer_restarts": writer.get("restartCount"),
    }


def writer_timings(runtime_namespace, preview_namespace, uids):
    """Return stage durations and probe evidence by branch UID before teardown."""
    branches = {b["metadata"]["uid"]: b for b in _items(preview_namespace, "databasebranches")}
    writers = {}
    for pod in _items(runtime_namespace, "pods", "-l", "graft.dev/branch-uid"):
        meta = pod["metadata"]
        uid = meta["labels"]["graft.dev/branch-uid"]
        if meta["name"] == f"graft-{uid}":
            writers[uid] = pod
    events = _items(runtime_namespace, "events", "--field-selector", "involvedObject.kind=Pod")
    traces = writer_trace(writers.values(), events, *node_records())
    result = {}
    for uid in uids:
        pod = writers.get(uid, {})
        result[uid] = _timings(branches.get(uid, {}), pod)
        if pod:
            result[uid].update(traces[pod["metadata"]["uid"]])
        else:
            result[uid].update(dict.fromkeys(field for field, _, _ in STAGES))
            result[uid].update(dict.fromkeys(EVENT_COUNTS))
    return result
