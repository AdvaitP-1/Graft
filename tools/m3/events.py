"""Replay local GitHub events against the installed CLI and operator."""

import io
import json
import os
import subprocess
import sys
from pathlib import Path
from unittest.mock import patch

from lifecycle import Team, check, lab_workspace

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "examples/github-action"))
import graft_pr

REPOSITORY = {"id": 42}
PR = {"number": 412, "id": 97, "base": {"repo": REPOSITORY}, "head": {"repo": REPOSITORY}}
BRANCH = "repo-42-pr-412"


def notify(action, state, *, payload=PR, status=200, failure=None):
    event = {"repository": REPOSITORY, "number": PR["number"], "action": action, "pull_request": payload}
    Path(os.environ["GITHUB_EVENT_PATH"]).write_text(json.dumps(event))
    response = io.BytesIO(json.dumps({**PR, "state": state}).encode())
    response.status = status
    with patch("graft_pr.http.client.HTTPSConnection") as connect:
        connection = connect.return_value
        connection.getresponse.return_value = response
        try:
            graft_pr.main()
        except SystemExit as error:
            check(error.code == failure, f"unexpected workflow result: {error.code}")
        else:
            check(failure is None, f"expected workflow failure: {failure}")
        if payload["head"]["repo"] != REPOSITORY:
            connect.assert_not_called()
            return
        connection.request.assert_called_once()
        check(connection.request.call_args.args == ("GET", "/repos/lab/example/pulls/412"),
              "unexpected GitHub lookup")


def ready(team):
    branch = team.cli("status", BRANCH, "--request-id", "github:42:97")
    check(branch["phase"] == "Ready" and branch["expiresAt"], "workflow did not wait for readiness")
    return branch["uid"], branch["expiresAt"]


def cancellation(team):
    run = subprocess.run

    def interrupt_wait(command, **kwargs):
        if command[1] == "wait":
            return subprocess.CompletedProcess(command, 130)
        return run(command, **kwargs)

    with patch.object(graft_pr, "TTL", "10s"), patch("graft_pr.subprocess.run", interrupt_wait):
        notify("opened", "open", failure="graft wait exited 130")
    abandoned = team.cli("status", BRANCH, "--request-id", "github:42:97")
    check(abandoned["ttl"] == "10s", "missing cancellation TTL")
    team.wait_gone(BRANCH)
    team.slots(0)


def exercise(team):
    notify("opened", "open", payload={**PR, "head": {"repo": {"id": 43}}})
    check(not team.cli("list"), "fork provisioned a branch")
    notify("opened", "open")
    first = ready(team)
    for action in ("opened", "synchronize"):
        notify(action, "open")
        check(ready(team) == first, "replay changed allocation or expiration")
    notify("closed", "closed", status=503, failure="GitHub returned HTTP 503")
    check(ready(team) == first, "API outage changed the allocation")
    notify("closed", "closed")
    team.wait_gone(BRANCH)
    notify("reopened", "open")
    second = ready(team)
    check(first[0] != second[0], "reopen reused the old database")
    notify("closed", "open")
    check(ready(team) == second, "stale close changed the new allocation")
    notify("closed", "closed")
    team.wait_gone(BRANCH)
    notify("closed", "closed")
    team.slots(0)
    cancellation(team)
    print("Local PR events, API outage, stale close and cancellation expiry passed", flush=True)


def run(directory):
    team = Team("alpha", directory)
    runner = Path(directory)
    (runner / "repository-id").write_text(str(REPOSITORY["id"]))
    (runner / "kubeconfig").symlink_to(team.config)
    env = {"GITHUB_REPOSITORY": "lab/example", "GITHUB_EVENT_PATH": str(runner / "event.json"),
           "GH_TOKEN": "synthetic", "GRAFT_NAMESPACE": team.preview}
    with (patch.dict(os.environ, env), patch.object(graft_pr, "RUNNER_DIR", runner),
          patch.object(graft_pr, "GRAFT", "./graft")):
        exercise(team)


if __name__ == "__main__":
    with lab_workspace() as workspace:
        run(workspace)
