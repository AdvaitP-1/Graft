# PostgreSQL previews for GitHub pull requests

This GitHub.com example manages a database for each same-repository PR. It requires a platform-managed, single-use runner. The job runs a reviewed helper from the runner image and never checks out PR code, runs migrations from the PR, downloads artifacts or restores caches. Keep builds and application tests on separate runners without cluster access.

## Prepare the trusted runner

1. Install the team release and verify its policy. The example uses team `alpha`, namespace `graft-alpha-preview`, approved template `main-pg` and a two-hour TTL. The requester's Role grants branch access within that namespace. The team shares this trust boundary. Request IDs protect against accidental reuse and provide no authorization between repositories. Use separate teams for mutually untrusted projects.
2. Restrict the [runner group](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/manage-access) to this repository and the exact trusted workflow on its protected default branch, for example `ORG/REPO/.github/workflows/graft.yaml@refs/heads/main`. Protect changes to that workflow and the runner image through review. A label or repository-wide runner group alone lets other workflows target the credentialed runner. If you cannot enforce this restriction, leave the workflow disabled.
3. Bake Python 3.11 or newer at `/usr/bin/python3`, the reviewed [CLI](../../docs/cli.md) at `/opt/graft/graft` and [helper](graft_pr.py) at `/opt/graft/graft_pr.py` into the image. Make the files read-only for the runner. Provision a clean runner per job and destroy it after the job, including cancellations.
4. Before dispatch, have the platform mount the expected numeric repository ID in `/run/graft/repository-id` and a read-only kubeconfig at `/run/graft/kubeconfig` accessible to the runner user only. Use a single context, verified API server CA and a short-lived TokenRequest bearer token for the team's `graft-requester` ServiceAccount. A ten-minute token covers the five-minute job. Embed the temporary token directly in that private file. The CLI receives an empty environment. Avoid exec plugins, administrator credentials and persistent runner volumes. The workflow has no permission to mint credentials.
5. Set the runner group and namespace in [graft.yaml](graft.yaml). Copy it to `.github/workflows/graft.yaml` on the protected default branch. Follow [GitHub's security guidance](https://docs.github.com/en/actions/reference/security/secure-use) for privileged triggers. This job only needs [read access to pull requests](https://docs.github.com/en/rest/pulls/pulls#get-a-pull-request).

## Lifecycle

Events trigger a fresh read of the PR. The helper rejects a different base repository, skips forks and validates the current repository and PR IDs. It names the branch `repo-<repository ID>-pr-<PR number>` and uses `github:<repository ID>:<PR ID>` as the request ID.

- **Open, synchronize or replay.** A matching live request keeps its UID and original expiration. A trusted deployment controller can use the returned Secret reference for a client Pod in the same preview namespace. The workflow publishes no credentials or connection details.
- **Close.** The helper captures the owned branch UID before reading GitHub. If the PR is still closed, deletion requires that UID. A replacement during the API read fails the precondition. The job stops without retrying against a new UID. The operator completes teardown asynchronously.
- **Reopen or delayed events.** The workflow serializes jobs for a PR. The latest GitHub state determines the operation. If a prior deletion is still draining, the helper waits up to one minute before failing. A delayed close while open preserves a live matching branch.
- **Cancellation or API outage.** GitHub and Kubernetes cannot update atomically. A change after the API read needs a subsequent event or a rerun to converge. The operator enforces expiration from the original creation time independently of the job. An open PR can outlive its database. Rerun the workflow to request a fresh one after expiration.

## Check the example

From the project root, run the offline event and API tests and lint the workflow.

```sh
python3 -B -m unittest discover -s examples/github-action
go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.9 examples/github-action/graft.yaml
```

Run `make m3` for a [local rehearsal](../../tools/m3/README.md). It feeds event files to the helper's entry point and substitutes a local HTTPS response for GitHub. The CLI, requester token, quota and cleanup controller are real. During cancellation the lab simulates exit 130 from the wait command and shortens the TTL to ten seconds. The API outage, stale close and cancellation checks run without contacting GitHub.

## Qualify live dispatch

Use a disposable repository and an isolated team with synthetic data. Require the runner restrictions above before enabling the workflow. Use a separate platform observer to record resource identities and times. Never expose that observer's credentials to jobs. Record the reviewed workflow revision, runner image digest, PR number, job IDs and starting quota and storage inventories.

| Trial | Pass criteria |
| --- | --- |
| Runner access | Review the group's allowed workflow and ref. Verify a different workflow cannot use the group with an uncredentialed test runner before issuing any tokens. A fork PR skips the privileged job. |
| Open | A same-repository PR creates exactly one Ready branch. Save its UID, request ID and expiration. A trusted client can query the synthetic fixture. |
| Replay | Rerun the open job and push a change to the same PR. After each job, UID and expiration match the original. |
| Close and reopen | Close and wait for cleanup. Reopen and require a fresh UID. Rerun the old close job while the PR is open. The new UID remains Ready. |
| Cancel | On a separate PR, cancel after observing creation and before the wait finishes. Confirm cancellation in Actions. Send no more events until the operator reclaims the branch at its original two-hour expiration. Record cleanup latency. A missed cancellation window requires another trial. |
| Teardown | Close all PRs and verify requester quota, database workloads, credentials, claims and backend storage match the starting inventory. Confirm every job used a fresh runner and all runners and credential mounts are gone. |

Review logs for leaked credentials and retain only redacted evidence. Stop if any control fails. Disable the workflow, withdraw runner access and have the platform operator investigate residual allocations before removing the test environment.
