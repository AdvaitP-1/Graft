"""Reconcile a same-repository GitHub pull request from a trusted runner."""

import http.client
import json
import os
from pathlib import Path
import subprocess
import time
from urllib.parse import quote

RUNNER_DIR = Path("/run/graft")
GRAFT = "/opt/graft/graft"
TTL = "2h"


def read_pull_request(number):
    repository = quote(os.environ["GITHUB_REPOSITORY"], safe="/")
    headers = {
        "Accept": "application/vnd.github+json",
        "Authorization": "Bearer " + os.environ["GH_TOKEN"],
        "User-Agent": "graft-pr",
    }
    connection = http.client.HTTPSConnection("api.github.com", timeout=10)
    try:
        connection.request("GET", f"/repos/{repository}/pulls/{number}", headers=headers)
        response = connection.getresponse()
        if response.status != 200:
            raise RuntimeError(f"GitHub returned HTTP {response.status}")
        return json.load(response)
    finally:
        connection.close()


def positive_id(value):
    if type(value) is not int or value <= 0:
        raise ValueError("invalid pull request identity")
    return value


def identity(pr):
    return positive_id(pr["base"]["repo"]["id"]), positive_id(pr["number"]), positive_id(pr["id"])


def from_repository(pr, repo_id):
    head = pr["head"].get("repo")
    return bool(head) and positive_id(head["id"]) == repo_id


def reconcile(event, repo_id, namespace, read_pr, kubeconfig):
    if event["action"] not in ("opened", "reopened", "synchronize", "closed"):
        raise ValueError("unexpected pull request event")
    pr = event["pull_request"]
    base, number, pr_id = identity(pr)
    if (base != positive_id(repo_id) or positive_id(event["repository"]["id"]) != repo_id
            or positive_id(event["number"]) != number):
        raise ValueError("unexpected event identity")
    if not from_repository(pr, repo_id):
        return None

    name = f"repo-{repo_id}-pr-{number}"
    request_id = f"github:{repo_id}:{pr_id}"

    def cli(command, *args):
        result = subprocess.run(
            [GRAFT, command, name, "--namespace", namespace, "--request-id", request_id,
             "--kubeconfig", kubeconfig, "--output", "json", *args],
            env={}, capture_output=True, text=True, timeout=100, check=False,
        )
        if command == "status" and result.returncode == 3:
            return None
        if result.returncode != 0:
            raise RuntimeError(f"graft {command} exited {result.returncode}")
        branch = json.loads(result.stdout)
        if command != "delete" and (branch["requestId"] != request_id or not branch["uid"]
                                    or branch["name"] != name or branch["namespace"] != namespace):
            raise RuntimeError("unexpected branch identity")
        return branch

    # Pin the allocation before asking GitHub whether it should still exist.
    existing = cli("status")
    current = read_pr(number)
    if identity(current) != (base, number, pr_id) or not from_repository(current, repo_id):
        raise ValueError("unexpected GitHub response")
    if current["state"] == "closed":
        if existing:
            cli("delete", "--uid", existing["uid"])
        return None
    if current["state"] != "open":
        raise ValueError("unexpected pull request state")

    deadline = time.monotonic() + 60
    while existing and existing["phase"] == "Deleting":
        if time.monotonic() >= deadline:
            raise TimeoutError("previous allocation is still terminating")
        time.sleep(1)
        existing = cli("status")

    branch = cli("create", "--template", "main-pg", "--ttl", TTL)
    return cli("wait", "--uid", branch["uid"])


def main():
    try:
        event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
        repo_id = int((RUNNER_DIR / "repository-id").read_text())
        reconcile(event, repo_id, os.environ["GRAFT_NAMESPACE"], read_pull_request,
                  str(RUNNER_DIR / "kubeconfig"))
    except RuntimeError as error:
        raise SystemExit(str(error)) from None
    except (KeyError, TypeError, ValueError, OSError, http.client.HTTPException, subprocess.TimeoutExpired):
        raise SystemExit("Check the event identity, runner configuration and API connectivity") from None


if __name__ == "__main__":
    main()
