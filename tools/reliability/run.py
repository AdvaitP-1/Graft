"""Queue work with both alpha managers stopped in the two-team pilot guest."""

import sys
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "m3"))
from lifecycle import Team, check, kubectl, lab_workspace


@contextmanager
def outage():
    def system(*args):
        return kubectl("-n", "graft-alpha-system", *args)

    deployment = "deployment/graft-manager"
    system("rollout", "status", deployment, "--timeout=90s")
    check(system("get", deployment, "-o", "jsonpath={.spec.replicas}") == "2", "expected two alpha managers")
    try:
        system("scale", deployment, "--current-replicas=2", "--replicas=0")
        system("wait", "--for=delete", "pods", "-l", "app=graft-manager", "--timeout=90s")
        check(not system("get", "pods", "-l", "app=graft-manager", "-o", "name"), "manager still running")
        yield
    finally:
        system("scale", deployment, "--replicas=2")
        system("rollout", "status", deployment, "--timeout=90s")


def identities(team, uid):
    resources = ((team.runtime, "pvc"), (team.runtime, "secret"), (team.preview, "secret"))
    result = {}
    for namespace, kind in resources:
        resource = f"{kind}/graft-{uid}"
        identity = kubectl("-n", namespace, "get", resource, "-o", "jsonpath={.metadata.uid}")
        check(identity, f"missing UID for {namespace}/{resource}")
        result[namespace, kind] = identity
    return result


def check_backlog(alpha, live, retiring, queued):
    alpha.slots(3)
    branches = alpha.cli("list")
    states = {branch["name"]: (branch["uid"], branch["phase"]) for branch in branches}
    expected = {"pr-412": (live, "Ready"), "retiring": (retiring, "Deleting"), "queued": (queued, "Pending")}
    check(states == expected, f"unexpected backlog while managers were stopped: {states}")
    alpha.cli("create", "overflow", "--template", "main-pg", codes=(5,))


def clients(alpha, beta, first, second, mode):
    with ThreadPoolExecutor(max_workers=2) as pool:
        jobs = [pool.submit(alpha.client, first, beta, mode), pool.submit(beta.client, second, alpha, mode)]
        for job in jobs:
            job.result()


def run(directory):
    alpha, beta = Team("alpha", directory), Team("beta", directory)
    live = alpha.request()["uid"]
    retiring = alpha.cli("create", "retiring", "--template", "main-pg")["uid"]
    alpha.ready(live)
    alpha.cli("wait", "retiring", "--uid", retiring)
    original = identities(alpha, live)

    with outage():
        alpha.cli("delete", "retiring", "--uid", retiring)
        queued = alpha.cli("create", "queued", "--template", "main-pg")["uid"]
        peer = beta.request()["uid"]
        beta.ready(peer)
        clients(alpha, beta, live, peer, "migrate")
        check_backlog(alpha, live, retiring, queued)
        print("Both migrations passed with alpha managers offline and quota full", flush=True)

    alpha.wait_gone("retiring")
    alpha.cli("wait", "queued", "--uid", queued)
    alpha.slots(2)
    alpha.ready(live)
    check(identities(alpha, live) == original, "recovery replaced the live claim or credentials")
    clients(alpha, beta, live, peer, "verify")

    replacement = alpha.cli("create", "retiring", "--template", "main-pg")["uid"]
    check(replacement != retiring, "reopened branch reused a retired UID")
    alpha.cli("delete", "retiring", "--uid", retiring, codes=(4,))
    alpha.cli("wait", "retiring", "--uid", replacement)
    alpha.remove("retiring", replacement)
    alpha.remove("queued", queued)
    alpha.remove("pr-412", live)
    beta.remove("pr-412", peer)
    for team in (alpha, beta):
        team.slots(0)
        check(not team.cli("list"), f"{team.name} retained branches after recovery")
    print("Queued creation, finalization, stale close and authenticated recovery passed", flush=True)


if __name__ == "__main__":
    with lab_workspace() as workspace:
        run(workspace)
