"""Replay GitHub notifications against a real requester and database operator."""

import sys
from pathlib import Path

from lifecycle import check


def exercise(team):
    sys.path.insert(0, str(Path("examples/github-action").resolve()))
    from graft_pr import reconcile

    repository = {"id": 42}
    pr = {"number": 412, "id": 97, "base": {"repo": repository}, "head": {"repo": repository}}
    name = "repo-42-pr-412"

    def notify(action, current_state, payload=pr):
        event = {"repository": repository, "number": pr["number"], "action": action, "pull_request": payload}

        def read_pr(number):
            check(number == pr["number"], "unexpected GitHub lookup")
            return {**pr, "state": current_state}

        return reconcile(event, repository["id"], team.preview, read_pr, team.config, graft="./graft")

    fork = {**pr, "head": {"repo": {"id": 43}}}
    notify("opened", "open", fork)
    check(not team.cli("list"), "fork provisioned a branch")
    first = notify("opened", "open")["uid"]
    for action in ("opened", "synchronize"):
        check(notify(action, "open")["uid"] == first, "replay created a second allocation")
    notify("closed", "closed")
    second = notify("reopened", "open")["uid"]
    check(first != second, "reopen reused the old database")
    notify("closed", "open")
    check(team.cli("status", name, "--uid", second)["phase"] == "Ready", "stale close removed the branch")
    notify("closed", "closed")
    team.wait_gone(name)
    notify("closed", "closed")
    team.slots(0)
    print("Synthetic GitHub events passed with real requester credentials", flush=True)


if __name__ == "__main__":
    from lifecycle import Team, lab_workspace

    with lab_workspace() as workspace:
        exercise(Team("alpha", workspace))
