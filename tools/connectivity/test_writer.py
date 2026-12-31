import json
import subprocess
import sys
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from connectivity import writer_timings
from startup import EVENT_COUNTS, STAGES


def condition(kind, second):
    return {"type": kind, "status": "True", "lastTransitionTime": f"2026-01-01T00:00:{second:02d}Z"}


def branch(uid):
    return {
        "metadata": {"uid": uid, "creationTimestamp": "2026-01-01T00:00:00Z"},
        "status": {"conditions": [condition("Ready", 15)]},
    }


def writer(uid):
    return {
        "metadata": {
            "name": f"graft-{uid}", "uid": f"pod-{uid}", "labels": {"graft.dev/branch-uid": uid},
            "creationTimestamp": "2026-01-01T00:00:01Z",
        },
        "status": {
            "conditions": [condition("Ready", 10), condition("PodScheduled", 3)],
            "containerStatuses": [{
                "name": "postgres", "restartCount": 0,
                "state": {"running": {"startedAt": "2026-01-01T00:00:06Z"}},
            }],
        },
    }


def sample(branches, pods, events=(), uids=("a",)):
    resources = {
        ("preview", "get", "databasebranches"): branches,
        ("runtime", "get", "pods", "-l", "graft.dev/branch-uid"): pods,
        ("runtime", "get", "events", "--field-selector", "involvedObject.kind=Pod"): events,
    }

    def kubectl(command, timeout):
        if command[:2] != ["kubectl", "-n"] or command[-2:] != ["-o", "json"] or timeout > 5:
            raise AssertionError(command)
        return json.dumps({"items": resources.pop(tuple(command[2:-2]))})

    with patch("subprocess.check_output", side_effect=kubectl), patch("connectivity.node_records", return_value=([], [])):
        return writer_timings("runtime", "preview", uids)


class WriterTimingsTest(unittest.TestCase):
    def test_distinct_intervals_joined_by_uid_and_not_list_order(self):
        b = writer("b")
        b["status"]["containerStatuses"][0]["restartCount"] = 1
        b["status"]["conditions"][0] = condition("Ready", 15)
        result = sample([branch("a"), branch("b")], [b, writer("a"), writer("other")], uids=["a", "b"])
        self.assertEqual(set(result), {"a", "b"})
        self.assertEqual(result["a"], {
            **{field: None for field, _, _ in STAGES}, **dict.fromkeys(EVENT_COUNTS, 0),
            "pod_create_ms": 1000, "pod_schedule_ms": 2000, "pod_start_ms": 3000,
            "postgres_ready_ms": 4000, "publish_ms": 5000, "writer_restarts": 0,
        })
        self.assertEqual(result["b"]["writer_restarts"], 1)
        self.assertEqual(result["b"]["publish_ms"], 0)

    def test_probe_events_belong_only_to_current_pod_incarnation(self):
        target = {"kind": "Pod", "uid": "pod-a", "name": "graft-a"}
        events = [
            {"reason": "Unhealthy", "involvedObject": target, "count": 2, "message": "redacted"},
            {"reason": "Unhealthy", "regarding": target, "series": {"count": 3}, "deprecatedCount": 3},
            {"reason": "Unhealthy", "involvedObject": {**target, "uid": "old"}},
            {"reason": "Unhealthy", "involvedObject": {"kind": "Pod", "name": "graft-a"}},
            {"reason": "Started", "involvedObject": target},
        ]
        result = sample([branch("a")], [writer("a")], events)
        self.assertEqual(result["a"]["unhealthy_events"], 5)
        self.assertNotIn("redacted", json.dumps(result))

    def test_missing_writer_cannot_be_replaced_by_unrelated_labeled_pod(self):
        other = writer("a")
        other["metadata"]["name"] = "unrelated"
        result = sample([branch("a")], [other])["a"]
        self.assertTrue(all(value is None for value in result.values()))

    def test_missing_or_invalid_transitions_preserve_independent_evidence(self):
        pod = writer("a")
        pod["status"]["conditions"][0]["status"] = "False"
        pod["status"]["conditions"][1] = condition("PodScheduled", 8)
        result = sample([branch("a")], [pod])["a"]
        self.assertEqual(result["pod_schedule_ms"], 7000)
        self.assertIsNone(result["pod_start_ms"])
        self.assertIsNone(result["postgres_ready_ms"])
        self.assertIsNone(result["publish_ms"])

    def test_failed_api_read_does_not_look_like_a_clean_run(self):
        failure = subprocess.CalledProcessError(1, "kubectl")
        with patch("subprocess.check_output", side_effect=failure), self.assertRaises(subprocess.CalledProcessError):
            writer_timings("runtime", "preview", ["a"])
