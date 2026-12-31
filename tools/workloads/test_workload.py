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
        report = f"{available+200} {available+200} {available+470} {available+525} {available+1950} 1"
        sample = lab.measurements(start + 50, ready, {"0": available + 80}, [client("0", report)])
        self.assertEqual(available - start, 3000)
        self.assertEqual(sample["0"], {
            "ready_ms": 3000, "ready_to_launch_ms": 80, "client_startup_ms": 120,
            "retries": 0, "retry_ms": 0, "connect_ms": 270, "query_return_ms": 55,
            "query_ms": 3525, "submitted_query_ms": 3475, "commit_ms": 4950, "migration_ms": 1425,
        })

    def test_submission_respects_creation_timestamp_precision(self):
        pod = client("0", "3100 3100 3110 3115 3140 1")
        ready = {"0": (1000, 2000)}
        launch = {"0": 3000}
        sample = lab.measurements(1999, ready, launch, [pod])["0"]
        self.assertEqual(sample["submitted_query_ms"], 1116)
        for submitted in (0, 2000, 4000):
            with self.subTest(submitted=submitted), self.assertRaisesRegex(ValueError, "submission"):
                lab.measurements(submitted, ready, launch, [pod])

    def test_admitted_failure_is_not_a_quota_denial(self):
        admitted = branches()
        admitted[0]["status"]["phase"] = "Failed"
        with self.assertRaisesRegex(RuntimeError, "admitted branch failed"):
            lab.ready_branches(admitted)
        with self.assertRaisesRegex(RuntimeError, "failed during integrity"):
            lab.measurements(1, {"0": (0, 1)}, {"0": 1}, [client("0", "integrity", "Failed")])

    def test_failed_attempts_are_separate_from_successful_connection(self):
        pod = client("0", "10 2040 2050 2070 2100 3")
        sample = lab.measurements(1, {"0": (0, 2)}, {"0": 4}, [pod])["0"]
        self.assertEqual(sample["retries"], 2)
        self.assertEqual(sample["retry_ms"], 2030)
        self.assertEqual(sample["connect_ms"], 10)
        self.assertEqual(sample["query_return_ms"], 20)

    def test_unreliable_samples_are_rejected(self):
        valid = client("0", "4 4 5 6 7 1")
        for pods in (
            [client("1", "4 4 5 6 7 1")],
            [client("0", "2 2 5 6 7 1")],
            [client("0", "4 4 3 6 7 1")],
            [client("0", "4 4 5 6 5 1")],
            [client("0", "4 4 5 6 7 2")],
            [client("0", "4 5 5 6 7 1")],
            [client("0", "4 5 5 6 7 6")],
            [client("0", "3")],
            [valid, valid],
        ):
            with self.subTest(pods=pods), self.assertRaises(ValueError):
                lab.measurements(1, {"0": (0, 2)}, {"0": 3}, pods)

    def test_failed_round_never_emits_a_summary(self):
        output = io.StringIO()
        with (patch.object(lab, "command", return_value='{"submitted_ms": 1}'),
              patch.object(lab, "wait_quota"),
              patch.object(lab, "exercise", side_effect=TimeoutError("migration timeout")),
              redirect_stdout(output), self.assertRaisesRegex(TimeoutError, "migration timeout")):
            lab.run(1, 10)
        self.assertNotIn('"workload"', output.getvalue())

    def test_summary_counts_each_completed_branch_once(self):
        output = io.StringIO()
        results = [({f"{r}-{i}": {"ready_ms": 3, "query_ms": 4, "submitted_query_ms": i + 1,
                                  "publish_ms": 0 if i else None, "pod_start_ms": None}
                     for i in range(10)}, 900) for r in range(10)]
        with (patch.object(lab, "command", return_value='{"submitted_ms": 1}'),
              patch.object(lab, "wait_quota"),
              patch.object(lab, "exercise", side_effect=results),
              patch.object(lab, "cleanup", return_value=20),
              redirect_stdout(output)):
            lab.run(1, 10)
        summary = json.loads(output.getvalue().splitlines()[-1])["workload"]
        self.assertEqual(summary["admitted"], 100)
        self.assertEqual(summary["quota_denials"], 900)
        self.assertEqual(summary["query_ms"]["p95"], 4)
        self.assertEqual(summary["submitted_query_ms"], {"count": 100, "median": 5.5, "p95": 10, "max": 10})
        self.assertIsNone(summary["pod_start_ms"])
        self.assertEqual(summary["publish_ms"], {"count": 90, "max": 0})
        self.assertEqual(summary["cleanup_ms"], {"count": 10, "max": 20})

    def test_repeated_identity_in_a_later_round_is_rejected(self):
        samples = {str(i): {"ready_ms": 1} for i in range(lab.SLOTS)}
        with (patch.object(lab, "command", return_value='{"submitted_ms": 1}'),
              patch.object(lab, "wait_quota"),
              patch.object(lab, "exercise", return_value=(samples, 900)),
              patch.object(lab, "cleanup", return_value=20),
              redirect_stdout(io.StringIO()), self.assertRaisesRegex(ValueError, "identity reused")):
            lab.run(1, 2)

    def test_out_of_bounds_parameters_fail_before_cluster_access(self):
        for gib, rounds in ((0, 10), (1, 0), (50, 5001)):
            with self.subTest(gib=gib, rounds=rounds), self.assertRaises(ValueError):
                lab.run(gib, rounds)


class StorageTest(unittest.TestCase):
    def test_binding_requires_matching_claim_and_ordered_timestamps(self):
        ready = lab.ready_branches(branches())
        claim = {"metadata": {"labels": {"graft.dev/branch-uid": "0"}, "uid": "claim",
                              "creationTimestamp": "2026-01-01T00:00:01Z"},
                 "spec": {"volumeName": "disk"}}
        volume = {"metadata": {"name": "disk"}, "spec": {"claimRef": {"uid": "claim"}},
                  "status": {"phase": "Bound", "lastPhaseTransitionTime": "2026-01-01T00:00:02Z"}}
        self.assertEqual(dict(lab.provisioning(ready, [claim], [volume])), {
            "0": {"claim_ms": 1000, "binding_ms": 1000, "bound_to_ready_ms": 1000},
        })
        claim["metadata"]["uid"] = "replacement"
        with self.assertRaisesRegex(ValueError, "bound volume"):
            dict(lab.provisioning(ready, [claim], [volume]))
        claim["metadata"]["uid"] = "claim"
        volume["status"]["lastPhaseTransitionTime"] = "2026-01-01T00:00:04Z"
        with self.assertRaisesRegex(ValueError, "provisioning timestamps"):
            dict(lab.provisioning(ready, [claim], [volume]))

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
