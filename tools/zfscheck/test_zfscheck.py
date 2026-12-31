import io
import json
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest.mock import call, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from zfscheck import parse_blocks, run

SUMMARY = """
 - - - - - - - SPA space map header
 15 1966080 15360 46080 3072 128.00 21.13 SPA space map
 - - - - - - - ZFS plain file
 1 131072 2560 7680 7680 51.20 3.52 SPA history
 - - - - - - - SPA history offsets
 102 4252672 80896 218112 2138 52.57 100.00 Total
 58 3900928 64512 168960 2913 60.47 77.46 Metadata Total
"""


class BlockTest(unittest.TestCase):
    def test_allocated_column_and_exact_categories(self):
        self.assertEqual(parse_blocks(SUMMARY), {
            "total_bytes": 218112, "metadata_bytes": 168960, "history_bytes": 7680,
            "space_map_bytes": 46080, "plain_file_bytes": 0,
        })

    def test_incomplete_or_ambiguous_summary_fails(self):
        for text in (SUMMARY * 2, SUMMARY.replace("SPA history", "unknown"),
                     SUMMARY.replace("168960", "bad"), SUMMARY.replace("218112", "1")):
            with self.subTest(text=text), self.assertRaises(ValueError):
                parse_blocks(text)

    def test_sampling_rejects_lost_seed_and_leftover_clone(self):
        inventory = "pool\npool/seed\npool/seed@base"
        for rows in (inventory.replace("pool/seed\n", ""), inventory + "\npool/branch"):
            with (patch.object(run, "command", return_value=rows),
                  self.assertRaisesRegex(RuntimeError, "inventory")):
                run.sample("pool", "pool/seed@base")

    def test_sample_syncs_and_reports_pending_frees(self):
        with (patch.object(run, "command", side_effect=["pool\npool/seed\npool/seed@base",
                                                       "", "", "", "218112\t100"]) as command,
              patch.object(run, "block_usage", return_value=parse_blocks(SUMMARY)) as blocks):
            usage = run.sample("pool", "pool/seed@base")
        self.assertEqual(usage["allocated_bytes"], 218112)
        self.assertEqual(usage["freeing_bytes"], 100)
        self.assertEqual(command.call_args_list[1:4], [call("zpool", "sync", "-f", "pool")] * 3)
        blocks.assert_called_once_with("pool")


class GuardTest(unittest.TestCase):
    def test_outside_guest_refuses_before_allocating(self):
        with (patch.object(run.socket, "gethostname", return_value="lima-graft-m0-m3-dev.local"),
              patch.object(run.sys, "platform", "linux"), patch.object(run.os, "geteuid", return_value=0),
              patch.object(Path, "cwd", return_value=Path("/tmp/graft-lab")),
              patch.object(Path, "is_file", return_value=True), self.assertRaises(SystemExit)):
            run.require_guest()


class PrivatePoolTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())) / "pool"
        self.root.mkdir()
        self.enterContext(patch.object(run, "require_guest"))
        self.enterContext(patch.object(run.tempfile, "mkdtemp", return_value=str(self.root)))
        self.command = self.enterContext(patch.object(run, "command"))

    def test_failed_creation_never_calls_destroy(self):
        self.command.side_effect = subprocess.CalledProcessError(1, "zpool")
        with self.assertRaises(subprocess.CalledProcessError), run.private_pool():
            self.fail("entered pool after a name collision")
        self.command.assert_called_once()
        self.assertEqual(self.command.call_args.args[:2], ("zpool", "create"))

    def test_unexpected_backing_file_blocks_cleanup(self):
        self.command.side_effect = ["", "/var/tmp/unrelated"]
        with self.assertRaisesRegex(RuntimeError, "unexpected device"), run.private_pool():
            pass
        self.assertEqual(self.command.call_count, 2)
        self.assertTrue((self.root / "disk").exists())

    def test_failed_trial_cleans_only_its_pool(self):
        self.command.side_effect = ["", str(self.root / "disk"), ""]
        with self.assertRaisesRegex(RuntimeError, "sample failed"), run.private_pool() as (pool, _):
            raise RuntimeError("sample failed")
        self.assertTrue(pool.startswith("graftcheck"))
        self.command.assert_called_with("zpool", "destroy", pool)
        self.assertFalse(self.root.exists())


class ExperimentTest(unittest.TestCase):
    def test_reject_invalid_controls(self):
        for args in (["--cycles", "10001"], ["--rotate-every", "0"], ["--interval", "0"],
                     ["--cycles", "10", "--rotate-every", "11"]):
            with self.subTest(args=args), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                run.options(args)

    def test_writes_require_a_mounted_clone_and_sync_the_payload(self):
        args = run.options(["--cycles", "1", "--rotate-every", "1"])
        with (tempfile.TemporaryDirectory() as directory, patch.object(run, "command"),
              patch.object(run, "sample", return_value={}), patch.object(run.time, "sleep"),
              redirect_stdout(io.StringIO()), patch.object(Path, "is_mount") as mounted,
              patch.object(run.os, "fsync") as sync):
            root = Path(directory)
            (root / "branch").mkdir()
            payload = root / "branch" / "payload"
            mounted.return_value = False
            with self.assertRaisesRegex(RuntimeError, "not mounted"):
                run.experiment("pool", root, args, False)
            self.assertFalse(payload.exists())
            mounted.return_value = True
            run.experiment("pool", root, args, False)
            self.assertEqual(payload.stat().st_size, 65536)
            sync.assert_called_once()

    def test_rotation_matches_workload_and_updates_snapshot(self):
        args = run.options(["--cycles", "5", "--rotate-every", "2", "--interval", "3", "--no-write"])
        for rotate in (False, True):
            with (self.subTest(rotate=rotate), patch.object(run, "command") as command,
                  patch.object(run, "sample", return_value={}), patch.object(run.time, "sleep") as sleep,
                  redirect_stdout(io.StringIO()) as output):
                run.experiment("pool", Path("/unused"), args, rotate)
            records = [json.loads(line) for line in output.getvalue().splitlines()]
            self.assertEqual([r["cycle"] for r in records], [0, 3, 5, 5])
            self.assertEqual(records[-1]["rotations"], 2 if rotate else 0)
            self.assertTrue(records[-1]["cooled"])
            sleep.assert_called_once_with(20)
            snapshots = [c.args[2] for c in command.call_args_list if c.args[1] == "snapshot"]
            origins = [c.args[-2] for c in command.call_args_list if c.args[1] == "clone"]
            self.assertEqual(len(snapshots), 3 if rotate else 1)
            self.assertEqual(origins, [snapshots[i // 2 if rotate else 0] for i in range(5)])
