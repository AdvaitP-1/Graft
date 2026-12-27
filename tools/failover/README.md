# PostgreSQL recovery after losing a worker

Run `make failover` from the repository root with the [demo prerequisites](../../README.md#run-the-demo). The runner creates two disposable Linux guests on the same host using [Lima user-v2 networking](https://lima-vm.io/docs/config/network/user-v2/). Each guest needs three virtual CPUs, 6 GiB of memory and a 36 GiB sparse disk.

The K3s server stays online. The agent runs the branch writer. Longhorn stores a replica on each node. Both Graft managers run on the server so that this exercise isolates storage failure from [manager failover](../m1/recovery.sh).

Use only the host runner. The guest scripts expect a fresh cluster, grant themselves no access to an existing deployment and use a synthetic PostgreSQL fixture. Never apply these recovery steps to a production node that may still be running.

## What the test checks

1. Create a `DatabaseBranch` from a stopped fixture using a Longhorn snapshot. Confirm the writer runs on the agent, the volume reports healthy and a running replica is present on each node.
2. Use a client Pod on the server with the original client Secret, TLS hostname verification and SCRAM. Commit one transaction with two transfer rows. Check the exact rows and record the branch, worker, Pod, claim, PV and server identity before the outage.
3. Cut power to the agent. The host must confirm the VM is stopped before permitting recovery. The test also waits for Kubernetes to report node readiness as unknown and checks that the node UID still matches. Only then does it apply the [out-of-service taint](https://kubernetes.io/docs/concepts/cluster-administration/node-shutdown/#non-graceful-node-shutdown) to allow detachment. A timeout or a missing heartbeat alone cannot establish safe detachment.
4. Require a replacement writer Pod with a new UID on the server and the same claim, PV, CSI volume and server Secret. While Longhorn reports degraded replication, reconnect with the original client, confirm the acknowledged transaction and commit a second transaction.
5. Restart the agent, wait for node readiness and remove the taint. Wait for both replicas to run on separate nodes and Longhorn to report healthy. Verify all four rows. Delete the branch and template and check Kubernetes and Longhorn storage inventories.

## Branch identity after a crash

The database stores the branch CA certificate in its data directory. PostgreSQL's transaction log does not cover this file. The startup script flushes the file before renaming it, then flushes the directory after each rename. A failed flush stops startup. A retry checks the existing identity before continuing.

An empty or mismatched marker blocks startup even if the PVC still exists. Preserve the volume and original Secret for investigation. Never replace a damaged marker with the current certificate to bypass the check.

## Scope

This is an operator-assisted recovery test for one application writer and one worker outage. Recovery includes a connection interruption. The two guests share a physical host and a single control plane. The test cannot establish safe recovery during a network partition, control-plane loss, simultaneous replica failure or physical host failure. A healthy volume after a rebuild does not independently verify every block on the repaired replica.
