# Optional CSI group restore

`graft-group` is an operator tool for a restricted ingest namespace. It creates one dynamic `VolumeGroupSnapshot` and one writable PVC per member, all in that namespace. It never starts PostgreSQL or publishes a template. Restores have the source's sensitivity. Keep them away from preview namespaces and use synthetic fixtures for qualification.

The branch manager and single-volume demo need no group CRDs, extra permissions or discovery probes.

## Requirements

Use a disposable cluster with the [v1 group snapshot API](https://kubernetes.io/blog/2026/05/08/kubernetes-v1-36-volume-group-snapshot-ga/), snapshot controller, external snapshotter and a CSI driver that implements group snapshots. The group class and restore storage class must use the same driver and delete reclaimed storage. Restores require immediate binding, filesystem volumes, positive per-member sizes and ReadWriteOnce support.

Use a separate trusted operator identity. Grant get, list, create and delete for PVCs, get, create and delete for group snapshots, and list for snapshots in the ingest namespace. Grant cluster-scoped get for PVs, storage classes, group snapshot classes and both kinds of snapshot content. Keep source claims, labels, classes and snapshot objects under exclusive operator control during the run. Restrict other workloads from mounting targets until the command succeeds.

## Run

Record the exact source names and UIDs from the trusted deployment. Check them against the live claims before submitting a plan. Both claims below must have the label `cluster=fixture` and no other claim in the namespace can share that label. Replace the example UIDs and class names with the approved values.

```json
{
  "namespace": "ingest",
  "name": "capture-01",
  "groupClass": "group",
  "storageClass": "immediate",
  "selector": {"cluster": "fixture"},
  "volumes": [
    {"source": "data", "uid": "approved-data-uid", "target": "restore-data"},
    {"source": "wal", "uid": "approved-wal-uid", "target": "restore-wal"}
  ]
}
```

Save the plan as `capture.json`. Confirm the current cluster and run from the repository root.

```sh
kubectl config current-context
go run ./cmd/graft-group -timeout 5m < capture.json
```

Only use the output claims on exit code zero. The command verifies source selection, CSI handles, [dynamic snapshot bindings](https://github.com/kubernetes-csi/external-snapshotter/blob/v8.7.0/pkg/common-controller/groupsnapshot_controller_helper.go), ownership and readiness. It checks the chain again after every destination is bound. The mapping from source names to targets determines which PVC to mount at each original path.

Kubernetes creates individual PVCs sequentially. On errors or cancellation the command requests deletion of this run's claims and group in reverse order. Backend deletion is asynchronous. A killed process or unavailable API server can interrupt rollback. Inspect the named resources and their `graft.dev/group-run` labels before retrying. After a successful test, stop the test writer, delete the target claims, then delete the group. Check PV, snapshot content and backend inventories against the baseline. Leave source claims intact.

## Reproduce the split WAL smoke test

The single-node lab passed on Linux arm64 with K3s v1.36.8+k3s1, PostgreSQL 18.7, [CSI hostpath v1.19.0](https://github.com/kubernetes-csi/csi-driver-host-path/tree/v1.19.0) and [v8.7.0](https://github.com/kubernetes-csi/external-snapshotter/tree/v8.7.0) snapshot CRDs, controller and snapshotter. The cluster used provisioner v6.4.0, attacher v4.13.0 and resizer v2.3.0.

The [test](../tools/group-restore/check.sh) cleanly stops a PostgreSQL fixture with data and WAL on separate 256 MiB volumes. A deliberate name conflict on the second restore checks partial rollback and preservation of the unrelated claim. A successful second capture restores both volumes, changes the ledger total from 100 to zero on the copy and checks that the original still totals 100. It checks Kubernetes objects, driver files and the driver's inventory after teardown.

The [installer](../tools/group-restore/install.sh) scales down the bundled OpenEBS controller, takes ownership of snapshot CRDs and installs a privileged test driver. Run it only in a fresh disposable guest. The following command uses the same host prerequisites as the M0 lab and deletes the guest on exit.

```sh
make m2-group
```

## Production driver qualification

The sample driver smoke test covers Kubernetes wiring and recovery of a stopped database. It establishes no live-write atomicity, performance or storage savings. The Go unit tests simulate additional CSI and API errors. Qualify each production stack separately.

1. Record exact Kubernetes, CRD, controller, sidecar, CSI and storage versions. Take a baseline inventory and use a synthetic PostgreSQL workload with data and WAL on separate volumes.
2. Run concurrent transactions that move balances between accounts and record matching ledger entries. Record a committed checkpoint row before each capture. Capture while writes continue.
3. Mount the complete restored set at the original paths in an isolated test Pod. Allow crash recovery. Verify the checkpoint row, sum of balances, ledger totals and foreign keys. Check that branch writes leave the source unchanged.
4. Exercise an extra selected PVC, a changed UID, failed second restore, missing member, cancellation and insufficient backend capacity. Check that no workload starts on failure and all resources are reclaimed. Never fall back to sequential independent snapshots.
