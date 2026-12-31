import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from startup import writer_trace


def record(at, message):
    return f'time="1970-01-01T00:00:{at}Z" level=info msg="' + message.replace('"', r'\"') + '"'


class StartupTest(unittest.TestCase):
    def setUp(self):
        self.pods = [{"metadata": {"uid": "pod"}, "status": {"containerStatuses": [
            {"name": "postgres", "containerID": "containerd://db"},
            {"name": "other", "containerID": "containerd://sidecar"},
        ]}}]
        self.events = [{"involvedObject": {"uid": "pod"}, "reason": "Scheduled",
                        "eventTime": "1970-01-01T00:00:01.000000Z"}]
        self.journal = [
            '1.001 VerifyControllerAttachedVolume started kubernetes.io/secret/id (UID: "pod")',
            '1.120 VerifyControllerAttachedVolume started kubernetes.io/csi/zfs (UID: "pod")',
            '1.180 MountVolume.MountDevice succeeded kubernetes.io/csi/zfs (UID: "stale")',
            '1.220 MountVolume.MountDevice succeeded kubernetes.io/csi/zfs (UID: "pod")',
        ]
        self.runtime = [
            record("01.230", 'RunPodSandbox for name:"writer" uid:"stale"'),
            record("01.240", 'StartContainer for "sidecar"'),
            record("01.250", 'RunPodSandbox for name:"writer" uid:"pod"'),
            record("01.310", 'RunPodSandbox for name:"writer" uid:"pod" returns sandbox id "id"'),
            record("01.320", 'StartContainer for "db"'),
            record("01.365", 'StartContainer for "db" returns successfully'),
        ]

    def trace(self):
        return writer_trace(self.pods, self.events, self.journal, self.runtime)["pod"]

    def test_current_writer_only(self):
        self.assertEqual(self.trace(), {
            "schedule_to_sandbox_ms": 250, "schedule_to_verify_ms": 120, "verify_to_mount_ms": 100,
            "mount_to_sandbox_ms": 30, "sandbox_ms": 60, "sandbox_to_start_ms": 10,
            "container_start_ms": 45, "mount_failures": 0, "unbound_claim_failures": 0,
            "unhealthy_events": 0, "attach_failures": 0, "mount_timeouts": 0, "other_mount_failures": 0,
        })

    def test_reused_volume_preserves_total_and_counts_only_own_failures(self):
        self.journal.clear()
        self.events.extend([
            {"regarding": {"uid": "pod"}, "reason": "FailedMount", "series": {"count": 3}, "count": 2},
            {"involvedObject": {"uid": "pod"}, "reason": "FailedAttachVolume"},
            {"involvedObject": {"uid": "stale"}, "reason": "FailedMount"},
        ])
        sample = self.trace()
        self.assertEqual(sample["schedule_to_sandbox_ms"], 250)
        self.assertEqual(sample["mount_failures"], 4)
        self.assertIsNone(sample["verify_to_mount_ms"])
        self.assertIsNone(sample["mount_to_sandbox_ms"])

    def test_unbound_claim_is_a_subset_of_mount_failures(self):
        self.events.extend([
            {"regarding": {"uid": "pod"}, "reason": "FailedMount", "note": "PVC is not bound", "count": 2},
            {"involvedObject": {"uid": "pod"}, "reason": "FailedMount", "message": "error: PVC is not bound"},
            {"involvedObject": {"uid": "pod"}, "reason": "FailedMount", "message": "missing secret"},
            {"involvedObject": {"uid": "old"}, "reason": "FailedMount", "message": "PVC is not bound"},
        ])
        sample = self.trace()
        self.assertEqual(sample["mount_failures"], 4)
        self.assertEqual(sample["unbound_claim_failures"], 3)

    def test_mount_categories_are_disjoint_and_redacted(self):
        for reason, message in (
            ("FailedAttachVolume", "timed out attaching"),
            ("FailedMount", "PVC is not bound"),
            ("FailedMount", "context deadline exceeded"),
            ("FailedMount", "secret content"),
        ):
            self.events.append({"reason": reason, "regarding": {"uid": "pod"}, "note": message})
        result = self.trace()
        self.assertEqual(result["mount_failures"], 4)
        for field in ("attach_failures", "unbound_claim_failures", "mount_timeouts", "other_mount_failures"):
            self.assertEqual(result[field], 1)
        self.assertNotIn("secret content", str(result))

    def test_missing_or_reversed_intervals_stay_unknown(self):
        self.runtime.pop()
        self.events[0]["eventTime"] = "1970-01-01T00:00:01.500Z"
        self.assertIsNone(self.trace()["schedule_to_sandbox_ms"])
        self.assertIsNone(self.trace()["container_start_ms"])
        self.assertEqual(self.trace()["sandbox_ms"], 60)

    def test_slow_sandbox_request_is_distinct_from_late_volume(self):
        self.runtime[3] = record("17.250", 'RunPodSandbox for uid:"pod" returns sandbox id "id"')
        self.assertEqual(self.trace()["sandbox_ms"], 16000)
        self.assertEqual(self.trace()["mount_to_sandbox_ms"], 30)
