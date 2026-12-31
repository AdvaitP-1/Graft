"""Run the installed CLI as two requesters in the disposable K3s guest."""

import json
import os
import socket
import subprocess
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path


def kubectl(*args):
    return subprocess.check_output(["kubectl", *args], text=True, timeout=130).strip()


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def credentials(namespace, directory):
    cluster = json.loads(kubectl("config", "view", "--raw", "--minify", "-o", "jsonpath={.clusters[0]}"))
    token = kubectl("-n", namespace, "create", "token", "graft-requester", "--duration=10m")
    config = {
        "apiVersion": "v1", "kind": "Config", "clusters": [cluster],
        "users": [{"name": "requester", "user": {"token": token}}],
        "contexts": [{"name": "lab", "context": {"cluster": cluster["name"], "user": "requester"}}],
        "current-context": "lab",
    }
    path = Path(directory, namespace)
    path.touch(mode=0o600, exist_ok=False)
    path.write_text(json.dumps(config))
    return path


class Team:
    def __init__(self, name, directory):
        self.name = name
        self.preview = f"graft-{name}-preview"
        self.runtime = f"graft-{name}-db"
        self.config = credentials(self.preview, directory)
        self.snapshot = kubectl("-n", self.runtime, "get", "volumesnapshot/golden", "-o", "jsonpath={.metadata.uid}")
        self.request_id = f"{name}/billing:412"

    def cli(self, *args, namespace=None, codes=(0,)):
        result = subprocess.run(
            ["./graft", *args, "--namespace", namespace or self.preview, "--output", "json"],
            env={**os.environ, "KUBECONFIG": str(self.config)},
            capture_output=True, text=True, timeout=100, check=False,
        )
        check(result.returncode in codes, f"{self.name} {args[0]} exited {result.returncode}: {result.stderr}")
        return json.loads(result.stdout) if result.returncode == 0 else None

    def request(self, ttl="30m", codes=(0,)):
        return self.cli("create", "pr-412", "--template", "main-pg", "--ttl", ttl,
                        "--request-id", self.request_id, codes=codes)

    def ready(self, uid):
        branch = self.cli("wait", "pr-412", "--uid", uid, "--request-id", self.request_id)
        check(branch["secretName"] == f"graft-{uid}", "unexpected client Secret reference")
        check(branch["endpoint"] == f"graft-{uid}.{self.runtime}.svc", "unexpected endpoint")
        pin = kubectl("-n", self.preview, "get", "databasebranch/pr-412", "-o", "jsonpath={.status.snapshotUID}")
        check(pin == self.snapshot and pin, "branch lost its snapshot pin")

    def client(self, uid, peer, mode):
        subprocess.run(["bash", "tools/m3/client.sh", self.name, uid, peer.name, mode],
                       timeout=150, check=True)

    def remove(self, name, uid):
        self.cli("delete", name, "--uid", uid)
        self.wait_gone(name)

    def wait_gone(self, name):
        kubectl("-n", self.preview, "wait", "--for=delete", f"databasebranch/{name}", "--timeout=90s")

    def slots(self, expected):
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline:
            quota = json.loads(kubectl("-n", self.preview, "get", "quota/branch-limit", "-o", "json"))
            if quota["status"]["used"]["count/databasebranches.graft.dev"] == str(expected):
                return
            time.sleep(1)
        raise TimeoutError(f"{self.name} quota did not settle at {expected}")


def upgrade_and_race(team, uid):
    refused = subprocess.run(["bash", "tools/helm/uninstall.sh", team.name], capture_output=True,
                             text=True, timeout=45, check=False)
    check(refused.returncode != 0 and "Drain" in refused.stderr, "expected live uninstall refusal")
    system = f"graft-{team.name}-system"
    subprocess.run(["helm", "upgrade", team.name, "charts/graft", "-n", system, "--reuse-values",
                    "--set", "policy.maxBranches=3", "--wait"], check=True, timeout=180)
    kubectl("-n", system, "rollout", "restart", "deployment/graft-manager")
    kubectl("-n", system, "rollout", "status", "deployment/graft-manager", "--timeout=120s")
    team.ready(uid)
    team.slots(1)

    def compete(index):
        return team.cli("create", f"race-{index}", "--template", "main-pg", codes=(0, 5))

    with ThreadPoolExecutor(max_workers=12) as pool:
        admitted = list(filter(None, pool.map(compete, range(12))))
    check(len(admitted) == 2 and len(team.cli("list")) == 3, "expected two remaining slots")
    team.slots(3)
    check(team.request()["uid"] == uid, "full quota broke idempotent create")
    for branch in admitted:
        team.remove(branch["name"], branch["uid"])
    team.slots(1)
    print("Live upgrade, manager restart, admission race and replay passed", flush=True)


def run(directory):
    alpha, beta = Team("alpha", directory), Team("beta", directory)
    check(alpha.snapshot != beta.snapshot, "teams share a snapshot")
    with ThreadPoolExecutor(max_workers=2) as pool:
        first, second = pool.map(lambda team: team.request()["uid"], [alpha, beta])
        check(first != second, "teams share a request identity")
        alpha.ready(first)
        beta.ready(second)
        for team, peer in ((alpha, beta), (beta, alpha)):
            team.cli("status", "pr-412", namespace=peer.preview, codes=(5,))
            team.request(ttl="20m", codes=(4,))
        jobs = [pool.submit(alpha.client, first, beta, "migrate"),
                pool.submit(beta.client, second, alpha, "migrate")]
        for job in jobs:
            job.result()

    upgrade_and_race(alpha, first)
    alpha.client(first, beta, "verify")
    alpha.remove("pr-412", first)
    beta.ready(second)
    beta.client(second, alpha, "verify")
    replacement = alpha.request()["uid"]
    check(replacement != first, "reopened branch reused an identity")
    alpha.cli("delete", "pr-412", "--uid", first, codes=(4,))
    alpha.ready(replacement)
    alpha.remove("pr-412", replacement)
    beta.remove("pr-412", second)
    alpha.request(ttl="10s")
    alpha.wait_gone("pr-412")
    for team in (alpha, beta):
        team.slots(0)
    print("Reopen, stale close, sibling pin and TTL cleanup passed", flush=True)


def lab_workspace():
    if (not socket.gethostname().startswith("lima-graft-m0-m3-")
            or os.environ.get("KUBECONFIG") != "/etc/rancher/k3s/k3s.yaml"
            or Path.cwd() != Path("/tmp/graft-lab")):
        raise SystemExit("requires disposable Graft pilot guest")
    return tempfile.TemporaryDirectory()


if __name__ == "__main__":
    with lab_workspace() as workspace:
        run(workspace)
