import io
import json
import unittest
from concurrent.futures import ThreadPoolExecutor
from contextlib import nullcontext, redirect_stdout
from threading import Event
from types import SimpleNamespace
from unittest.mock import Mock, patch

import run as lab


class StorageTest(unittest.TestCase):
    def test_idle_counters_exclude_pool_root_and_keep_pending_frees_separate(self):
        rows = "graft\t1000\ngraft/seed-a\t600\ngraft/seed-b\t200\n"
        with (patch.object(lab.subprocess, "run") as sync,
              patch.object(lab.subprocess, "check_output", side_effect=["1000\t50\n", rows])):
            self.assertEqual(lab.idle_storage(), {
                "pool_idle_bytes": 1000, "pool_freeing_bytes": 50,
                "dataset_used_bytes": 800, "pool_residual_bytes": 200,
            })
            sync.assert_called_once_with(["zpool", "sync", "graft"], timeout=20, check=True)

    def test_idle_measurement_requires_both_seeds(self):
        for second in ("", "graft/seed-b\t0\n"):
            rows = "graft\t1000\ngraft/seed-a\t600\n" + second
            with (self.subTest(second=second), patch.object(lab.subprocess, "run"),
                  patch.object(lab.subprocess, "check_output", side_effect=["1000\t0", rows]),
                  self.assertRaisesRegex(RuntimeError, "seed")):
                lab.idle_storage()

    def test_clone_must_descend_from_the_team_snapshot(self):
        team = SimpleNamespace(name="alpha", runtime="graft-alpha-db", snapshot="gold")
        for source in ("seed@snapshot-gold", "seed@snapshot-stale", "peer@snapshot-gold"):
            storage = {"graft/seed": (7000, "-"), "graft/seed@snapshot-gold": (0, "-"),
                       "graft/clone": (6000, "graft/" + source)}
            with self.subTest(source=source), patch.object(lab, "kubectl", side_effect=["seed", "clone"]):
                if source == "seed@snapshot-gold":
                    self.assertEqual(lab.private_bytes(team, "uid", storage), 6000)
                else:
                    with self.assertRaisesRegex(RuntimeError, "unexpected origin"):
                        lab.private_bytes(team, "uid", storage)

    def test_private_measurement_requires_complete_storage_inventory(self):
        team = SimpleNamespace(name="alpha", runtime="graft-alpha-db", snapshot="gold")
        storage = {"graft/seed": (7000, "-"), "graft/seed@snapshot-gold": (0, "-"),
                   "graft/clone": (6000, "graft/seed@snapshot-gold")}
        for missing in storage:
            incomplete = storage.copy()
            del incomplete[missing]
            with (self.subTest(missing=missing), patch.object(lab, "kubectl", side_effect=["seed", "clone"]),
                  self.assertRaisesRegex(RuntimeError, "missing dataset")):
                lab.private_bytes(team, "uid", incomplete)

    @patch.object(lab, "time")
    def test_wait_for_reclamation_without_losing_the_seed(self, clock):
        seed = {"seed"}
        busy = seed | {"clone"}
        clock.monotonic.return_value = 0
        with patch.object(lab, "inventory", side_effect=[busy, seed]):
            lab.reclaimed(seed)
            clock.sleep.assert_called_once_with(1)
        with patch.object(lab, "inventory", return_value=set()), self.assertRaisesRegex(RuntimeError, "lost seed"):
            lab.reclaimed(seed)
        clock.monotonic.side_effect = [0, 61]
        with patch.object(lab, "inventory", return_value=busy), self.assertRaisesRegex(TimeoutError, "clone"):
            lab.reclaimed(seed)

    def test_rotation_permits_only_three_specific_inventory_changes(self):
        inventory = {"pv/seed", "graft/seed@snapshot-old", "zfssnapshot/snapshot-old", "content/snapcontent-old"}
        replacement = {"pv/seed", "graft/seed@snapshot-gold", "zfssnapshot/snapshot-gold", "content/snapcontent-gold"}
        with (patch.object(lab, "kubectl", side_effect=["old", "gold", "gold", "", ""]),
              patch.object(lab.subprocess, "run"), patch.object(lab, "reclaimed") as reclaimed,
              patch.object(lab, "managers"), patch.object(lab, "emit")):
            updated, _ = lab.rotate("alpha", inventory, {})
            reclaimed.assert_called_once_with(replacement)
            self.assertEqual(updated, replacement)
        with (patch.object(lab, "kubectl", side_effect=["old", "gold", "old"]),
              patch.object(lab.subprocess, "run"), self.assertRaisesRegex(RuntimeError, "did not rotate")):
            lab.rotate("alpha", inventory, {})


class ObservationTest(unittest.TestCase):
    def test_manager_identity_includes_process_start_time(self):
        pods = [
            {"podRef": {"namespace": f"graft-{team}-system", "uid": str(i)},
             "containers": [{"name": "manager", "startTime": "boot", "memory": {"workingSetBytes": i}}]}
            for team in lab.TEAMS for i in (1, 2)
        ]
        with patch.object(lab, "kubectl", return_value=json.dumps({"pods": pods})):
            original = lab.managers()
        self.assertEqual(original["beta/2/boot"], 2)
        changed = original.copy()
        changed["beta/2/restart"] = changed.pop("beta/2/boot")
        with patch.object(lab, "manager_sample", return_value=changed), self.assertRaisesRegex(RuntimeError, "beta"):
            lab.managers(original, restarted="alpha")

    def test_rollout_waits_for_both_replicas(self):
        old = {"alpha/1": 6, "alpha/2": 7, "beta/1": 8, "beta/2": 9}
        new = {"alpha/3": 7, "alpha/4": 6, "beta/1": 9, "beta/2": 8}
        with (patch.object(lab, "manager_sample", side_effect=[old, {**old, **new}, new]),
              patch.object(lab.time, "sleep")):
            self.assertEqual(lab.managers(old, restarted="alpha"), new)

    def test_query_latency_uses_one_authenticated_sample_after_readiness(self):
        team = SimpleNamespace(name="alpha")
        sample = {"uid": "uid", "request_ms": 100, "ready_ms": 10}
        with (patch.object(lab.subprocess, "run") as run,
              patch.object(lab.time, "time_ns", return_value=120_000_000)):
            run.return_value.stdout = "pod ready\nauthenticated_ms=140\nconnection_attempts=2\n"
            lab.migrate(team, team, sample)
            self.assertEqual(run.call_args.args[0][-1], "independent")
            self.assertEqual(sample["query_ms"], 40)
            self.assertEqual(sample["launch_delay_ms"], 10)
            self.assertEqual(sample["client_ms"], 20)
            self.assertEqual(sample["retries"], 1)
            for count in ("", "0", "6", "a"):
                run.return_value.stdout = f"authenticated_ms=140\nconnection_attempts={count}"
                with self.subTest(count=count), self.assertRaises(RuntimeError):
                    lab.migrate(team, team, sample)
            for bad in ("", "n/a", "109", "119", "130\nauthenticated_ms=140"):
                run.return_value.stdout = f"authenticated_ms={bad}\nconnection_attempts=1"
                with self.subTest(bad=bad), self.assertRaises(RuntimeError):
                    lab.migrate(team, team, sample)

    def test_early_disappearance_does_not_count_as_ttl_cleanup(self):
        team = Mock()
        sample = {"expiry": True, "uid": "uid", "request_ms": 0}
        with patch.object(lab.time, "time_ns", return_value=5_000_000_000), self.assertRaisesRegex(RuntimeError, "early"):
            lab.close(team, sample)
        team.wait_gone.assert_called_once_with("pr-412")
        team.remove.assert_not_called()


class ClientTimingTest(unittest.TestCase):
    def setUp(self):
        self.teams = [
            SimpleNamespace(name=name, request=Mock(return_value={"uid": name + "-uid"}),
                            ready=Mock(), slots=Mock(), client=Mock())
            for name in lab.TEAMS
        ]
        self.identities = set()

    def exercise(self):
        with ThreadPoolExecutor(max_workers=2) as pool:
            return lab.exercise(pool, self.teams, 1, self.identities)

    def test_fast_client_migrates_while_peer_waits_for_readiness(self):
        alpha, beta = self.teams
        waiting, first_done, second_done = Event(), Event(), Event()

        def slow_ready(uid):
            waiting.set()
            self.assertTrue(first_done.wait(5), "alpha waited for beta to become ready")

        def migrate(team, peer, sample):
            self.assertTrue(waiting.wait(5))
            if team is alpha:
                first_done.set()
            else:
                second_done.set()

        def deny(uid, peer, mode):
            self.assertTrue(first_done.is_set() and second_done.is_set())

        beta.ready.side_effect = slow_ready
        alpha.client.side_effect = beta.client.side_effect = deny
        with patch.object(lab, "migrate", migrate):
            samples = self.exercise()
        self.assertEqual([s["uid"] for s in samples], ["alpha-uid", "beta-uid"])
        self.assertEqual(self.identities, {"alpha-uid", "beta-uid"})
        alpha.client.assert_called_once_with("alpha-uid", beta, "deny")
        beta.client.assert_called_once_with("beta-uid", alpha, "deny")
        alpha.request.assert_called_once_with(ttl="45s")
        beta.request.assert_called_once_with(ttl="30m")
        for team in self.teams:
            team.slots.assert_called_once_with(1)

    def test_failed_migration_skips_denial_probes(self):
        with (patch.object(lab, "migrate", side_effect=RuntimeError("write failed")),
              self.assertRaisesRegex(RuntimeError, "write failed")):
            self.exercise()
        for team in self.teams:
            team.client.assert_not_called()
        self.assertFalse(self.identities)

    def test_failed_denial_probe_aborts_cycle(self):
        self.teams[1].client.side_effect = RuntimeError("peer reachable")
        with (patch.object(lab, "migrate"), self.assertRaisesRegex(RuntimeError, "peer reachable")):
            self.exercise()
        self.assertFalse(self.identities)

    def test_missing_previous_or_duplicate_uid_never_reaches_second_migration(self):
        self.identities.add("previous")
        for uid in ("", None, "previous", "alpha-uid"):
            self.teams[1].request.return_value = {"uid": uid}
            with self.subTest(uid=uid), patch.object(lab, "migrate") as migrate:
                with self.assertRaisesRegex(RuntimeError, "branch identity"):
                    self.exercise()
                self.assertEqual(migrate.call_count, 1)
                self.assertEqual(self.identities, {"previous"})


class ScheduleTest(unittest.TestCase):
    def test_duration_bounds_precede_cluster_access(self):
        for seconds in (119, 86401):
            with self.assertRaises(ValueError):
                lab.run(seconds)

    def test_rotation_setting_is_explicit(self):
        with self.assertRaisesRegex(ValueError, "GRAFT_SOAK_ROTATE"):
            lab.run(120, "false")

    def simulate(self, seconds, fail=False, rotation="1"):
        elapsed = 0

        def advance(amount):
            nonlocal elapsed
            elapsed += amount

        def cycle(number, baseline, identities):
            if fail and number == 2:
                raise RuntimeError("migration failed")
            identities.update((2 * number, 2 * number + 1))
            advance(45)
            return {}

        self.output = io.StringIO()
        with (patch.object(lab, "lab_workspace", return_value=nullcontext()),
              patch.object(lab, "inventory", return_value={"seed"}), patch.object(lab, "idle_storage", return_value={}),
              patch.object(lab, "time") as clock, patch.object(lab, "cycle", cycle),
              patch.object(lab, "managers", return_value={}), patch.object(lab, "rotate") as rotate,
              patch.object(lab, "block_usage", return_value={"total_bytes": 123}) as blocks,
              patch.object(lab, "manager_metrics", return_value={}), redirect_stdout(self.output)):
            rotate.return_value = ({"seed"}, {})
            clock.monotonic.side_effect = clock.time.side_effect = lambda: elapsed
            clock.sleep.side_effect = advance
            lab.run(seconds, rotation)
            self.assertEqual(blocks.call_count, 2 + (seconds - 1) // 3600)
            self.assertTrue(all(call.args[0] == "alpha" for call in rotate.call_args_list))
        return json.loads(self.output.getvalue().splitlines()[-1])

    def test_smoke_is_distinct_from_a_full_day(self):
        smoke = self.simulate(120)
        self.assertFalse(smoke["full_day"])
        self.assertEqual(smoke["branches"], 4)
        self.assertEqual(smoke["rotations"], 1)
        full = self.simulate(86400)
        self.assertTrue(full["full_day"])
        self.assertEqual(full["branches"], 2880)
        self.assertEqual(full["rotations"], 24)
        self.assertEqual(full["elapsed_seconds"], 86400)

    def test_control_runs_the_same_workload_without_qualifying(self):
        control = self.simulate(86400, rotation="0")
        self.assertFalse(control["rotation_enabled"])
        self.assertFalse(control["full_day"])
        self.assertEqual(control["rotations"], 0)
        self.assertEqual(control["branches"], 2880)

    def test_aborted_cycle_cannot_announce_completion(self):
        with self.assertRaisesRegex(RuntimeError, "migration failed"):
            self.simulate(120, fail=True)
        self.assertNotIn("complete", self.output.getvalue())
