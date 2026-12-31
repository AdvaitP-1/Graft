# Two-team pilot lab

Run `make m3` from the repository root with the [demo prerequisites](../../README.md#run-the-demo). The host builds the CLI and manager for Linux. The disposable guest installs K3s, Helm and OpenEBS ZFS LocalPV and imports a local manager image. The lab uses synthetic PostgreSQL data and requires no existing cluster credentials.

## What the test checks

1. Install the shared CRDs once. Install each team's release with the requester disabled. Check admission, create a separate golden snapshot, enable the requester and test allowed and rejected requests. Server dry runs test the storage class, CPU, memory and storage limits.
2. Issue a ten-minute service account token per team into a private temporary kubeconfig. The CLI runs as that requester. The lab administrator separately verifies access denials, provisions test clients and inspects storage.
3. Create `pr-412` in both teams concurrently. Check distinct identities and snapshot pins. Each trusted client builds an indexed table of 100,000 rows over authenticated TLS. A probe from the other namespace copies the correct client label. It must fail three times with pauses between attempts, since even an authorized new Pod can be briefly unreachable while network policy propagates.
4. Refuse a live uninstall. Upgrade one release to three branch slots, restart its managers and race twelve creates for the two spare slots. Replaying the original request must succeed at full quota. Query both migrations again, including the sibling after deletion of the first branch.
5. Recreate a branch, reject a stale deletion and verify expiration without a close request. Pass local event files through the [trusted helper](../../examples/github-action/README.md) with simulated GitHub responses. Verify that an API outage preserves the allocation. Interrupt the wait after a real create and check that a shortened TTL releases the slot.
6. Stop both alpha managers. Queue a deletion and a new request, fill the quota and reject overflow. Provision a beta database and run both migrations while alpha reconciliation is offline. Restore the managers, check the queued requests and confirm the original claim, Secrets and migrated rows survived.
7. Require both quotas to return to zero. Remove the synthetic templates and sources and use the guarded uninstall helper. Check the released access controls, storage inventories and ZFS datasets before removing the VM.

## Interpreting the result

A successful run exits zero and prints `Team isolation, migration and cleanup passed`. The GitHub API response is supplied by the lab. This run cannot establish actual workflow dispatch, runner isolation or cancellation on GitHub. Use the [disposable repository procedure](../../examples/github-action/README.md#qualify-live-dispatch) before enabling a real workflow.

The two releases share one physical host. Review [installation requirements](../../docs/installation.md) before a pilot. For sustained testing, run the separate [endurance lab](../endurance/README.md). It uses the same two releases with their original quotas.
