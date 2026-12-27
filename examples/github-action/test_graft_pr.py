import io
import json
import subprocess
import unittest
from unittest.mock import Mock, patch

import graft_pr


def pull(state="open"):
    return {
        "id": 97, "number": 412, "state": state,
        "base": {"repo": {"id": 42}},
        "head": {"repo": {"id": 42}, "ref": "$(untrusted)"},
    }


def event(action="opened"):
    return {
        "action": action, "repository": {"id": 42}, "number": 412,
        "pull_request": pull("closed" if action == "closed" else "open"),
    }


def branch(uid, **kwargs):
    return {
        "uid": uid, "requestId": "github:42:97", "name": "repo-42-pr-412",
        "namespace": "graft-alpha-preview", "phase": "Ready", **kwargs,
    }


class ReconcileTest(unittest.TestCase):
    def setUp(self):
        self.steps = []
        self.current = pull()
        self.responses = []
        self.enterContext(patch("graft_pr.subprocess.run", side_effect=self.cli))

    def cli(self, command, **kwargs):
        self.assertEqual(kwargs["env"], {})
        self.assertTrue(kwargs["capture_output"])
        self.assertEqual(command[2:11], [
            "repo-42-pr-412", "--namespace", "graft-alpha-preview", "--request-id", "github:42:97",
            "--kubeconfig", "/run/graft/kubeconfig", "--output", "json",
        ])
        self.steps.append([command[1], *command[11:]])
        result = self.responses.pop(0)
        if isinstance(result, int):
            return subprocess.CompletedProcess(command, result, "sensitive output", "sensitive details")
        return subprocess.CompletedProcess(command, 0, json.dumps(result))

    def read(self, number):
        self.assertEqual(number, 412)
        self.steps.append(["github"])
        return self.current

    def sync(self, payload):
        return graft_pr.reconcile(payload, 42, "graft-alpha-preview", self.read, "/run/graft/kubeconfig")

    def test_open_replay_sync_and_delayed_close_keep_current_allocation(self):
        for action in ("opened", "synchronize", "reopened", "closed"):
            with self.subTest(action=action):
                self.steps.clear()
                self.responses = [3 if action == "opened" else branch("new"), branch("new"), branch("new")]
                self.assertEqual(self.sync(event(action)), branch("new"))
                self.assertEqual(self.steps, [
                    ["status"], ["github"], ["create", "--template", "main-pg", "--ttl", "2h"],
                    ["wait", "--uid", "new"],
                ])

    @patch("graft_pr.time.sleep")
    def test_reopen_waits_for_previous_cleanup(self, sleep):
        self.responses = [branch("old", phase="Deleting"), 3, branch("new"), branch("new")]
        self.assertEqual(self.sync(event("reopened")), branch("new"))
        sleep.assert_called_once()
        self.assertEqual(self.steps[-1], ["wait", "--uid", "new"])

    def test_close_and_delayed_open_use_current_state(self):
        self.current = pull("closed")
        self.responses = [branch("old"), {}, 3]
        self.sync(event("closed"))
        self.sync(event("opened"))
        self.assertEqual(self.steps, [
            ["status"], ["github"], ["delete", "--uid", "old"], ["status"], ["github"],
        ])

    def test_replacement_during_api_read_never_retries_delete_with_new_uid(self):
        self.current = pull("closed")
        self.responses = [branch("old"), 4]
        with self.assertRaisesRegex(RuntimeError, "^graft delete exited 4$"):
            self.sync(event("closed"))
        self.assertEqual(self.steps, [["status"], ["github"], ["delete", "--uid", "old"]])

    def test_rejected_or_mismatched_status_stops_before_mutation(self):
        for status in (5, branch("old", requestId="another"), branch(""), branch("old", namespace="other")):
            self.steps.clear()
            self.responses = [status]
            with self.assertRaises(RuntimeError):
                self.sync(event("closed"))
            self.assertEqual(self.steps, [["status"]])

    def test_cancel_during_wait_leaves_ttl_as_fallback(self):
        self.responses = [3, branch("new"), 130]
        with self.assertRaisesRegex(RuntimeError, "^graft wait exited 130$"):
            self.sync(event())
        self.assertEqual(self.steps[-2:], [
            ["create", "--template", "main-pg", "--ttl", "2h"], ["wait", "--uid", "new"],
        ])

    def test_fork_or_missing_source_never_uses_credentials(self):
        for head in ({"repo": {"id": 8}}, {"repo": None}, {"repo": {}}, {}):
            payload = event()
            payload["pull_request"]["head"] = head
            self.assertIsNone(self.sync(payload))
        self.assertEqual(self.steps, [])

    def test_invalid_events_stop_before_io(self):
        for change in ({"number": 7}, {"action": "edited"}, {"repository": {"id": 7}},
                       {"pull_request": dict(pull(), id=True)}, {"pull_request": dict(pull(), id="97")}):
            with self.assertRaises(ValueError):
                self.sync(dict(event(), **change))
        self.assertEqual(self.steps, [])

    def test_changed_live_identity_or_unknown_state_never_deletes(self):
        for change in ({"head": {"repo": {"id": 4}}}, {"id": 98}, {"state": "unknown"}):
            self.steps.clear()
            self.current = dict(pull("closed"), **change)
            self.responses = [branch("old")]
            with self.assertRaises(ValueError):
                self.sync(event("closed"))
            self.assertEqual(self.steps, [["status"], ["github"]])


class GitHubTest(unittest.TestCase):
    @patch.dict("os.environ", GITHUB_REPOSITORY="owner/repo", GH_TOKEN="test-only")
    @patch("graft_pr.http.client.HTTPSConnection")
    def test_authenticated_read_refuses_redirects_and_api_failures(self, connect):
        connection = connect.return_value
        body = io.BytesIO(json.dumps(pull()).encode())
        body.status = 200
        connection.getresponse.side_effect = [body, Mock(status=302), Mock(status=403)]
        self.assertEqual(graft_pr.read_pull_request(412), pull())
        connect.assert_called_once_with("api.github.com", timeout=10)
        self.assertEqual(connection.request.call_args.args, ("GET", "/repos/owner/repo/pulls/412"))
        self.assertEqual(connection.request.call_args.kwargs["headers"]["Authorization"], "Bearer test-only")
        for code in (302, 403):
            with self.assertRaisesRegex(RuntimeError, f"^GitHub returned HTTP {code}$"):
                graft_pr.read_pull_request(412)
        self.assertEqual(connection.close.call_count, 3)
