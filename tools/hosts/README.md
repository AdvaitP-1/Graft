# Independent host recovery trial

Use this opt-in procedure on an isolated, operator-owned Longhorn lab with synthetic data. The [two-VM exercise](../failover/README.md) runs on a single physical host. It cannot establish that a cluster survives losing a physical machine.

`go run ./tools/hosts` reads local evidence and runs only `kubectl get` against the named context. It never changes nodes, mounts storage, executes in a Pod or reads Secrets. Use a dedicated observer allowed to read nodes, storage attachments, PVs, the trial branch and client, runtime Pods and claims, and Longhorn volumes and replicas. The separate operator controls the workload, network and power. Keep evidence outside the repository.

## Prepare the lab

1. Reserve a surviving control-plane host and two worker hosts. Verify physical independence and distinct disk serials against an asset register or provider inventory. Confirm out-of-band power control, automatic restart policy, storage budget and rollback procedure before testing. Record Kubernetes, CSI and network plugin versions, topology and storage policy. Use the control-plane label `node-role.kubernetes.io/control-plane`.
2. Install the [manager](../m1/README.md), approved synthetic template and a branch using a Longhorn storage class with two replicas. Pin managers and the test client away from both storage workers. This profile expects the client Pod `graft-preview/client` on the surviving control host, labelled `graft.dev/client` with the branch UID. Use the credentials, TLS and SCRAM settings from [the client fixture](../failover/check.sh). Schedule the writer on one worker, with one healthy replica per worker.
3. Record the initial Kubernetes and Longhorn inventories for teardown. Match node UIDs against `kubectl --context "$ctx" get nodes -o json`. Match each replica's `spec.nodeID` and `spec.diskID` in `replicas.longhorn.io` against the physical storage inventory. Replace the illustrative values in `inventory.json` below. Use stable opaque IDs without surrounding whitespace. Never include credentials.

```json
{
  "Source": "equipment register revision",
  "Kubernetes": "server version",
  "CNI": "plugin and version",
  "Longhorn": "version",
  "Control": {"Node":"c","UID":"c0","PhysicalID":"host-c"},
  "Writer": {"Node":"a","UID":"a0","PhysicalID":"host-a","DiskID":"disk-a","DeviceID":"serial-a"},
  "Standby": {"Node":"b","UID":"b0","PhysicalID":"host-b","DiskID":"disk-b","DeviceID":"serial-b"}
}
```

## Record three checkpoints

Use the [transfer table](../failover/check.sh) with one serial client. Insert two opposite nonzero deltas per transaction using consecutive IDs starting at 1. Set `synchronous_commit = on`. Append both rows to an independent ledger outside the workers only after a successful commit. Pause writes for each checkpoint. Export a fresh CSV from the authenticated client using `COPY (SELECT id, delta FROM public.transfers ORDER BY id) TO STDOUT WITH CSV`. Both files must have no header. The first pair could be `1,-100` and `2,100` on separate lines.

If a commit loses its response, preserve the request and response history and mark the run inconclusive. Do not reconstruct the acknowledgement ledger from SQL results. Every checkpoint must match the entire ledger and preserve previous transfers.

Run the commands from the repository root in Bash, with `ctx` set to the dedicated observer context and `out` to a new private evidence directory. Stop on any error and retain the evidence.

```bash
set -euo pipefail
umask 077
check() {
    go run ./tools/hosts -context "${ctx:?}" -branch pr-412 \
        -ack "${out:?}/ack.csv" -rows "$out/$1.csv" "${@:2}" >"$out/$1.json"
}
check healthy -inventory "$out/inventory.json"
```

Resume writes. During the workload the authorized operator powers off the writer worker through the independent management interface. Record the last successful transaction and time. Confirm the exact machine is off and cannot restart. An unreachable API, elapsed timeout or absent heartbeat cannot prove this. If shutdown is uncertain, stop the trial and do not force a detach. Follow the [Kubernetes non-graceful shutdown procedure](https://kubernetes.io/docs/concepts/cluster-administration/node-shutdown/#non-graceful-node-shutdown) only after independent confirmation. Keep the failed host off until the degraded checkpoint succeeds.

Save the actual power controller evidence and reference it from `off.json`. Use a UTC observation after preflight and before the degraded check.

```json
{"Node":"a","UID":"a0","PhysicalID":"host-a","PowerState":"off","Source":"power controller event ID","ObservedAt":"2026-01-01T00:00:00Z"}
```

Verify the old writer cannot accept writes. Confirm the replacement uses the original volume. Record time to first successful authenticated query and commit. Commit an additional transfer on the survivor, append both acknowledged rows, pause writes and export `degraded.csv`.

```bash
check degraded -previous "$out/healthy.json" -fence "$out/off.json"
```

Return the original host using the approved recovery procedure. Wait for both nodes to be Ready and both replicas to be healthy on their original devices. Keep the current writer in place. Export `rebuilt.csv`.

```bash
check rebuilt -previous "$out/degraded.json"
```

Repeat with a fresh branch and evidence directory for standby loss. Record the standby identity in `off.json`. In that trial the writer Pod must remain the original one. Both scenarios require a single attachment and one claim consumer. The checks compare branch, client, claim, PV, CSI handle and Longhorn volume identities across phases. A rebuilt replica may have a new replica object UID.

## Complete the trial

- Separately interrupt manager API connectivity during a create and during a delete, using the lab's reversible fault controls. Keep an independent observation path and automatic rollback. Restore connectivity and verify one allocation for each live branch and no remaining allocation for deleted or expired requests. Compare writer and claim UIDs before and after retries.
- Remove the trial resources in [teardown order](../m1/README.md#teardown-and-recovery). Compare PVs, attachments, snapshots, claims, Longhorn volumes, replicas and snapshots with the initial inventories. Record any leak as a failure.
- Keep the original asset and power records with the JSON files and client logs. The checker validates their consistency. It cannot independently authenticate hardware evidence, prove there was never a second writer between observations, or inspect every rebuilt block. Review continuous client observations and operator records before claiming a pass.
