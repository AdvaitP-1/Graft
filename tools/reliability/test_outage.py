import unittest
from unittest.mock import Mock, patch

from run import Team, check_backlog, identities, lab_workspace, outage


class OutageTests(unittest.TestCase):
    def test_refuses_non_lab_hosts(self):
        with (patch("lifecycle.socket.gethostname", return_value="production"),
              self.assertRaisesRegex(SystemExit, "disposable")):
            lab_workspace()

    def test_recovery_after_failure(self):
        for fail_at in ("before_scale", "waiting", "residual", "workload"):
            with self.subTest(fail_at=fail_at):
                self.assert_recovery(fail_at)

    @patch("run.kubectl")
    def assert_recovery(self, fail_at, kubectl):
        actions = []

        def respond(*args):
            self.assertEqual(args[:2], ("-n", "graft-alpha-system"))
            verb = args[2]
            if verb == "scale":
                actions.append(args[-1])
            if verb == "rollout":
                actions.append("rollout")
            if verb == "get" and args[3] == "deployment/graft-manager":
                return "3" if fail_at == "before_scale" else "2"
            if verb == "wait" and fail_at == "waiting":
                raise RuntimeError("manager shutdown timeout")
            if verb == "get" and args[3] == "pods" and fail_at == "residual":
                return "pod/manager"
            return ""

        kubectl.side_effect = respond
        with self.assertRaises(RuntimeError), outage():
            self.assertEqual(fail_at, "workload")
            raise RuntimeError("migration failed")
        expected = ["rollout"]
        if fail_at != "before_scale":
            expected.extend(["--replicas=0", "--replicas=2", "rollout"])
        self.assertEqual(actions, expected)

    def test_backlog_checks_identity_and_phase_at_capacity(self):
        alpha = Mock(spec=Team)
        rows = [{"name": "pr-412", "uid": "1", "phase": "Ready"},
                {"name": "retiring", "uid": "2", "phase": "Deleting"},
                {"name": "queued", "uid": "3", "phase": "Pending"}]
        alpha.cli.return_value = rows
        check_backlog(alpha, "1", "2", "3")
        alpha.slots.assert_called_once_with(3)
        alpha.cli.assert_called_with("create", "overflow", "--template", "main-pg", codes=(5,))
        for row in rows:
            for field in ("uid", "phase"):
                with (self.subTest(row=row, field=field), patch.dict(row, {field: "changed"}),
                      self.assertRaisesRegex(RuntimeError, "unexpected backlog")):
                    check_backlog(alpha, "1", "2", "3")

    def test_replaced_claim_or_secret_detected(self):
        team = Mock(spec=Team, runtime="db", preview="preview")
        with patch("run.kubectl", side_effect=["claim", "server", "client"]) as kubectl:
            before = identities(team, "abc")
            self.assertEqual(before, {("db", "pvc"): "claim", ("db", "secret"): "server",
                                      ("preview", "secret"): "client"})
            for call in kubectl.call_args_list:
                self.assertEqual(call.args[-1], "jsonpath={.metadata.uid}")
        for index in range(3):
            changed = ["claim", "server", "client"]
            changed[index] = "new"
            with self.subTest(index=index), patch("run.kubectl", side_effect=changed):
                self.assertNotEqual(before, identities(team, "abc"))
        with patch("run.kubectl", return_value=""), self.assertRaisesRegex(RuntimeError, "missing UID"):
            identities(team, "abc")
