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

## First attachment

Before cutting power, the lab prints Kubernetes events for the new claim and writer. Compare provisioning, failed attachment attempts and the first successful attachment. Events can be aggregated or expire. Use the count and first and last timestamps when interpreting retries. Report this startup interval separately from the recovery timer, which starts after the worker is confirmed off.

## Connectivity failures

Run `make partitions` to exercise the same two guests before the power cut. Allow extra time for three rounds of both faults and replica rebuilds. The host runner never changes the host firewall. It adds one temporary rule in the disposable worker at a time, removes it on exit and schedules a separate worker rollback after 210 seconds. Use only the runner in an isolated lab.

- **Worker API loss.** Interrupt the worker's connection to the configured K3s server. Wait until Kubernetes reports unknown worker readiness. Restart the managers while the original writer is still serving. The test must retain that writer and its attachment. This path never applies an out-of-service taint.
- **Replica loss.** Interrupt forwarded traffic to the remote Longhorn replica's control and data ports. Require degraded replication while the worker remains Ready. After restoring connectivity, wait for two healthy replicas on separate nodes.

A persistent TLS client on the server connects directly to the original Pod IP with the Service name for certificate verification. It records transaction IDs on the server VM after commit. A second client inside the writer records the latest visible ID during each interruption. Each round checks the original Pod, its restart count, the attachment and the storage identity. A fresh Service connection then verifies the worker's write. The first timer starts immediately before applying the rule and ends when the external client reports a new committed write and read. Reported recovery times include replica health checks and client verification after the rule is removed.

The test compares the complete transaction ledger before power loss, after fenced recovery and after the worker rejoins. Missing or unexpected records fail the test. The probes cover these specific interruptions. They cannot prove exclusive access across every network topology or continuous availability through the Service.

Run `go test ./tools/failover` for isolated checks of rollback, transaction accounting and writer identity. These tests use simulated commands and require no cluster.

## Branch identity after a crash

The database stores the branch CA certificate in its data directory. PostgreSQL's transaction log does not cover this file. The startup script flushes the file before renaming it, then flushes the directory after each rename. A failed flush stops startup. A retry checks the existing identity before continuing.

An empty or mismatched marker blocks startup even if the PVC still exists. Preserve the volume and original Secret for investigation. Never replace a damaged marker with the current certificate to bypass the check.

## Scope

This is an operator-assisted recovery test for one application writer and one worker outage. Recovery includes a connection interruption. The two guests share a physical host and a single control plane. The test does not cover a complete network partition, control-plane loss, simultaneous replica failure or physical host failure. A healthy volume after a rebuild does not independently verify every block on the repaired replica.
