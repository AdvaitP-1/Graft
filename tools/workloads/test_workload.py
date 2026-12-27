import io
import json
import unittest
from contextlib import redirect_stdout
from unittest.mock import patch

import workload as lab


def branches():
    return [{
        "metadata": {"uid": str(i), "name": f"load-{i}", "creationTimestamp": "2026-01-01T00:00:00Z"},
        "status": {
            "secretName": f"graft-{i}",
            "conditions": [{"type": "Ready", "status": "True", "lastTransitionTime": "2026-01-01T00:00:03Z"}],
        },
    } for i in range(10)]


def client(uid, report, phase="Succeeded"):
    return {
        "metadata": {"labels": {"graft.dev/client": uid}},
        "status": {"phase": phase, "containerStatuses": [{"state": {"terminated": {"message": report}}}]},
    }


class MeasurementTest(unittest.TestCase):
    def test_nearest_rank_and_sample_threshold(self):
        self.assertEqual(lab.distribution(range(99)), {"count": 99, "max": 98})
        result = lab.distribution(reversed(range(1, 101)))
        self.assertEqual(result, {"count": 100, "median": 50.5, "p95": 95, "max": 100})
        self.assertEqual(lab.distribution(range(1, 102))["p95"], 96)

    def test_completion_relative_to_branch_creation(self):
        ready = lab.ready_branches(branches())
        start, available = ready["0"]
        sample = lab.measurements(ready, [client("0", f"{available+525} {available+1950}")])
        self.assertEqual(available - start, 3000)
        self.assertEqual(sample["0"], {
            "ready_ms": 3000, "query_ms": 3525, "commit_ms": 4950, "migration_ms": 1425,
        })

    def test_admitted_failure_is_not_a_quota_denial(self):
        admitted = branches()
        admitted[0]["status"]["phase"] = "Failed"
        with self.assertRaisesRegex(RuntimeError, "admitted branch failed"):
            lab.ready_branches(admitted)
        with self.assertRaisesRegex(RuntimeError, "failed during integrity"):
            lab.measurements({"0": (0, 1)}, [client("0", "integrity", "Failed")])

    def test_unreliable_samples_are_rejected(self):
        for pods in (
            [client("1", "2 3")],
            [client("0", "1 3")],
            [client("0", "3 2")],
            [client("0", "3")],
            [client("0", "3 4"), client("0", "3 4")],
        ):
            with self.subTest(pods=pods), self.assertRaises(ValueError):
                lab.measurements({"0": (0, 2)}, pods)

    def test_failed_round_never_emits_a_summary(self):
        output = io.StringIO()
        with (patch.object(lab, "command", return_value="accepted"),
              patch.object(lab, "wait_quota"),
              patch.object(lab, "exercise", side_effect=TimeoutError("migration timeout")),
              redirect_stdout(output)):
            with self.assertRaisesRegex(TimeoutError, "migration timeout"):
                lab.run(1, 10)
        self.assertNotIn('"workload"', output.getvalue())

    def test_summary_counts_each_completed_branch_once(self):
        output = io.StringIO()
        results = [({f"{r}-{i}": {"ready_ms": 3, "query_ms": 4, "commit_ms": 9, "migration_ms": 5}
                     for i in range(10)}, 900) for r in range(10)]
        with (patch.object(lab, "command", return_value="accepted"),
              patch.object(lab, "wait_quota"),
              patch.object(lab, "exercise", side_effect=results),
              patch.object(lab, "cleanup", return_value=20),
              redirect_stdout(output)):
            lab.run(1, 10)
        summary = json.loads(output.getvalue().splitlines()[-1])["workload"]
        self.assertEqual(summary["admitted"], 100)
        self.assertEqual(summary["quota_denials"], 900)
        self.assertEqual(summary["query_ms"]["p95"], 4)
        self.assertEqual(summary["cleanup_ms"], {"count": 10, "max": 20})

    def test_out_of_bounds_parameters_fail_before_cluster_access(self):
        for gib, rounds in ((0, 10), (1, 0), (50, 5001)):
            with self.subTest(gib=gib, rounds=rounds), self.assertRaises(ValueError):
                lab.run(gib, rounds)


class StorageTest(unittest.TestCase):
    def test_clones_share_one_origin(self):
        rows = "graft 100 -\ngraft/seed 98 -\ngraft/a 5 graft/seed@one\n"
        with patch.object(lab, "command", return_value=rows):
            self.assertEqual(lab.allocations("graft/seed"), {"graft/a": 5})
        for origin in ("graft/other@one", "graft/seed@two", "-"):
            with (patch.object(lab, "command", return_value=rows + "graft/b 7 " + origin),
                  self.assertRaisesRegex(ValueError, "unexpected origin")):
                lab.allocations("graft/seed")

    def test_claims_and_clones_match_all_admissions(self):
        ready = lab.ready_branches(branches())
        claims = [{"metadata": {"labels": {"graft.dev/branch-uid": uid}},
                   "spec": {"volumeName": "pvc-" + uid}} for uid in ready]
        storage = {f"graft/pvc-{uid}": 12 for uid in ready}
        lab.verify_storage(claims, storage, ready)
        with self.assertRaises(ValueError):
            lab.verify_storage(claims, {**storage, "graft/orphan": 1}, ready)
        claims[1]["spec"]["volumeName"] = "pvc-0"
        with self.assertRaises(ValueError):
            lab.verify_storage(claims, storage, ready)
