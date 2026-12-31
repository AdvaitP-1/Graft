import json
import plistlib
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import sample as lab


class TelemetryTest(unittest.TestCase):
    def test_linux_counts_whole_disks_and_excludes_guest_ticks_and_partitions(self):
        with tempfile.TemporaryDirectory() as folder:
            proc = Path(folder)
            (proc / "stat").write_text("cpu  10 2 6 90 4 1 2 6 3 1\ncpu0 10 0\n")
            (proc / "meminfo").write_text("MemFree: 12 kB\nMemAvailable: 381 kB\n")
            (proc / "vmstat").write_text("pswpin 12\npswpout 3\n")
            (proc / "diskstats").write_text(
                "252 0 vda 2 0 32 1 2 0 16 4 0 0 0\n"
                "252 1 vda1 2 0 32 1 2 0 16 4 0 0 0\n"
                "7 0 loop0 9 0 99 1 8 0 99 4 0 0 0\n"
            )
            (proc / "pressure").mkdir()
            (proc / "pressure/io").write_text("some avg10=5.00 total=70\nfull avg10=0.00 total=3\n")
            self.assertEqual(lab.linux_counters(proc), lab.Counters(
                (100, 10, 2, 6, 1, 2), {"vda": (16384, 8192)}, 12 * 1024, 3, 381 * 1024, {"io": 70},
            ))

    def test_mac_uses_reported_page_size_and_keeps_device_ids_local(self):
        vm = "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 3.\nSwapouts: 2.\n"
        registry = plistlib.dumps([{
            "IORegistryEntryID": 123456, "IORegistryEntryName": "private",
            "Statistics": {"Bytes (Read)": 9, "Bytes (Write)": 4},
        }])
        with (patch.object(lab.subprocess, "check_output", side_effect=[vm, registry]),
              patch.object(lab, "darwin_ticks", return_value=(20, 8, 1, 0))):
            counters = lab.darwin_counters()
        self.assertEqual(counters, lab.Counters((20, 8, 1, 0), {123456: (9, 4)}, 49152, 2))
        metrics = json.dumps(lab.window(counters, counters, 1_000_000))
        self.assertNotIn("123456", metrics)
        self.assertNotIn("private", metrics)

    def test_window_measures_actual_elapsed_time_and_aggregates_disks(self):
        before = lab.Counters((40, 5), {"a": (5, 4), "b": (2, 0)}, 500, 1, stalls={"cpu": 100})
        after = lab.Counters((70, 15), {"a": (7, 4), "b": (6, 2)}, 400, 3, stalls={"cpu": 300_100})
        self.assertEqual(lab.window(before, after, 1_500_000), {
            "cpu_busy_pct": 25.0, "read_bytes": 6, "write_bytes": 2, "memory_free_bytes": 400,
            "memory_available_bytes": None, "swapout_pages": 2, "cpu_stall_pct": 20.0,
            "memory_stall_pct": None, "io_stall_pct": None,
        })

    def test_resets_and_absent_devices_cannot_report_false_zeroes(self):
        before = lab.Counters((20, 5), {"a": (8, 2), "b": (1, 2)}, 500, 1, stalls={"io": 120})
        after = lab.Counters((10, 40), {"a": (1, 4), "b": (10, 3)}, 500, 0, stalls={"io": 20})
        metrics = lab.window(before, after, 1_000_000)
        for key in ("cpu_busy_pct", "read_bytes", "io_stall_pct", "swapout_pages"):
            self.assertIsNone(metrics[key])
        self.assertEqual(metrics["write_bytes"], 3)
        for disks in ({}, {"a": (10, 6)}):
            after.disks = disks
            self.assertIsNone(lab.window(before, after, 1_000_000)["write_bytes"])
        self.assertIsNone(lab.window(after, after, 1_000_000)["cpu_busy_pct"])

    def test_final_window_stops_at_deadline(self):
        counters = lab.Counters((1, 0), {}, 100, 0)
        with patch.object(lab, "time") as clock:
            clock.time_ns.side_effect = [1_000_000_000, 3_000_000_000, 4_000_000_000]
            clock.monotonic_ns.side_effect = [0, 0, 2_000_000_000, 2_000_000_000, 3_000_000_000]
            records = list(lab.sample(lambda: counters, seconds=3, interval=2))
        self.assertEqual([(r["start_ms"], r["end_ms"]) for r in records], [(1000, 3000), (3000, 4000)])
        self.assertEqual([c.args[0] for c in clock.sleep.call_args_list], [2, 1])

    def test_slow_collection_skips_missed_window(self):
        counters = lab.Counters((1, 0), {}, 100, 0)
        with patch.object(lab, "time") as clock:
            clock.time_ns.side_effect = [0, 2_500_000_000, 3_000_000_000]
            clock.monotonic_ns.side_effect = [0, 0, 2_500_000_000, 2_500_000_000, 3_000_000_000]
            records = list(lab.sample(lambda: counters, seconds=3, interval=1))
        self.assertEqual([(r["start_ms"], r["end_ms"]) for r in records], [(0, 2500), (2500, 3000)])
        self.assertEqual([c.args[0] for c in clock.sleep.call_args_list], [1, 0.5])

    def test_wall_clock_regression_rejects_window(self):
        counters = lab.Counters((1, 0), {}, 100, 0)
        with patch.object(lab, "time") as clock, self.assertRaisesRegex(RuntimeError, "clock"):
            clock.time_ns.side_effect = [1_000_000_000, 0]
            clock.monotonic_ns.side_effect = [0, 0, 1_000_000_000]
            next(lab.sample(lambda: counters, seconds=1, interval=1))
