import sys
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from diagnostics import manager_metrics, parse_metrics

METRICS = """# HELP go_gc_heap_live_bytes ...
go_gc_heap_live_bytes 2.75e+06
go_gc_cycles_total_gc_cycles_total 9
process_resident_memory_bytes 4100000
go_goroutines 32
unrelated{label="test"} 7
"""


class ManagerMetricsTest(unittest.TestCase):
    def test_only_selected_metrics(self):
        self.assertEqual(parse_metrics(METRICS), {
            "live_heap_bytes": 2750000, "collections": 9, "goroutines": 32, "rss_bytes": 4100000,
        })
        with self.assertRaisesRegex(ValueError, "goroutines"):
            parse_metrics(METRICS.replace("go_goroutines", "unexpected"))

    def test_matches_exact_pod_and_keeps_process_identity(self):
        key = "beta/a-b/start"
        with (patch("diagnostics.subprocess.check_output", side_effect=["12\n13", METRICS]) as command,
              patch.object(Path, "read_text", side_effect=["-poda_bc.slice/x", "-poda_b.slice/y"])):
            self.assertEqual(manager_metrics({key: 123}), {key: parse_metrics(METRICS)})
            self.assertEqual(command.call_args.args[0][:4], ["nsenter", "-t", "13", "-n"])

    def test_missing_or_duplicate_process_invalidates_sample(self):
        with (patch("diagnostics.subprocess.check_output", side_effect=["12", "12\n13", METRICS]),
              patch.object(Path, "read_text", return_value="-poda_b.slice/y")):
            with self.assertRaisesRegex(RuntimeError, "do not match"):
                manager_metrics({"alpha/c/start": 321})
            with self.assertRaisesRegex(RuntimeError, "multiple"):
                manager_metrics({"alpha/a-b/start": 321})
