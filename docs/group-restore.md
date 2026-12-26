# Optional CSI group restore

`graft-group` is an operator tool for a restricted ingest namespace. It creates one dynamic `VolumeGroupSnapshot` and one writable PVC per member, all in that namespace. It never starts PostgreSQL or publishes a template. Restores have the source's sensitivity. Keep them away from preview namespaces and use synthetic fixtures for qualification.

The branch manager and single-volume demo need no group CRDs, extra permissions or discovery probes.

## Requirements

Use a disposable cluster with the [v1 group snapshot API](https://kubernetes.io/blog/2026/05/08/kubernetes-v1-36-volume-group-snapshot-ga/), snapshot controller, external snapshotter and a CSI driver that implements group snapshots. The group class and restore storage class must use the same driver and delete reclaimed storage. Restores require immediate binding, filesystem volumes, positive per-member sizes and ReadWriteOnce support.

For `driver.longhorn.io`, some group captures omit all restore sizes. In that case Graft uses the bound capacity of each source only if the PVC status and PV specification agree on a positive byte count before and after capture. A partial set of sizes, mismatched values or a capacity change aborts the restore. All other drivers must report positive, matching sizes on the group member, snapshot and snapshot content.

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

Save the plan as `capture.json`. Use UTF-8 JSON up to 1 MiB. Field names are case sensitive. Duplicate keys, unknown fields and repeated source UIDs are rejected. Confirm the current cluster and run from the repository root.

```sh
kubectl config current-context
go run ./cmd/graft-group -timeout 5m < capture.json
```

Only use the output claims on exit code zero. The command verifies source selection, CSI handles, [dynamic snapshot bindings](https://github.com/kubernetes-csi/external-snapshotter/blob/v8.7.0/pkg/common-controller/groupsnapshot_controller_helper.go), ownership and readiness. It checks the chain again after every destination is bound. The mapping from source names to targets determines which PVC to mount at each original path.

Kubernetes creates individual PVCs sequentially. On errors or cancellation the command requests deletion of this run's claims and group in reverse order. Rollback checks the run label, UID and resource version again on a conflict. Backend deletion is asynchronous. A killed process or unavailable API server can interrupt rollback. Inspect the named resources and their `graft.dev/group-run` labels before retrying. After a successful test, stop the test writer, delete the target claims, then delete the group. Check PV, snapshot content and backend inventories against the baseline. Leave source claims intact.

## Reproduce the split WAL smoke test

The single-node lab passed on Linux arm64 with K3s v1.36.8+k3s1, PostgreSQL 18.7, [CSI hostpath v1.19.0](https://github.com/kubernetes-csi/csi-driver-host-path/tree/v1.19.0) and [v8.7.0](https://github.com/kubernetes-csi/external-snapshotter/tree/v8.7.0) snapshot CRDs, controller and snapshotter. The cluster used provisioner v6.4.0, attacher v4.13.0 and resizer v2.3.0.

The [test](../tools/group-restore/check.sh) cleanly stops a PostgreSQL fixture with data and WAL on separate 256 MiB volumes. A deliberate name conflict on the second restore checks partial rollback and preservation of the unrelated claim. A successful second capture restores both volumes, changes the ledger total from 100 to zero on the copy and checks that the original still totals 100. It checks Kubernetes objects, driver files and the driver's inventory after teardown.

The [installer](../tools/group-restore/install.sh) scales down the bundled OpenEBS controller, takes ownership of snapshot CRDs and installs a privileged test driver. Run it only in a fresh disposable guest. The following command uses the same host prerequisites as the M0 lab and deletes the guest on exit.

```sh
make m2-group
```

## Test live crash recovery

Use a disposable cluster. This exercise starts a synthetic PostgreSQL instance and a separate recovery Pod. The [writer](../tools/group-restore/ledger.sh) checkpoints the schema, commits a marker and transfers one unit between two accounts every 20 ms. Each transfer records a matching ledger row in the same transaction. The source keeps running while Graft captures and restores its separate data and WAL volumes.

```sh
make m2-group-live
```

The [Longhorn guest](../tools/longhorn/install.sh) uses Longhorn 1.13.1 with one replica on a single node. It runs the stopped and rollback checks before live recovery, keeping the stopped source mounted across captures. A bound claim may still be cloning. The test waits for a successful database query and checks Kubernetes and Longhorn inventories at teardown. The default `make m2-group` stays on the stopped fixture. During a live hostpath trial, the driver reported that the WAL file changed while being archived. The command failed and removed the Kubernetes objects. Partial archives remained on the guest disk until the VM was destroyed.

The [live check](../tools/group-restore/live.sh) verifies an interrupted cluster state on the restored data volume before starting PostgreSQL. Recovery must preserve the post-checkpoint marker, contiguous ledger IDs, account references and both balances. The recovered transfer count must fall within the committed counts observed immediately before capture and after binding. The test runs `pg_amcheck`, creates a table on the clone and verifies continued source progress without that table.

### Qualify a preinstalled CSI driver

Use a dedicated test kubeconfig with a single current context and exclusive access for the duration of the run. Provision the driver and both classes first. Both classes must have Delete policies and the storage class must bind immediately. Allow at least four 1 GiB claims plus snapshot overhead. Record driver, sidecar and Kubernetes versions and inventory backend volumes and snapshots before the test.

The script also needs permission to create, read and delete test namespaces, manage Pods, ConfigMaps and NetworkPolicies in the generated namespace, read logs, execute commands in the source Pod and list PVs and snapshot contents cluster-wide. The script creates a fresh restricted namespace, disables service account token mounts and requests default-deny networking. Keep this test identity separate from the branch manager.

From the repository root, substitute the exact expected context, group snapshot class and storage class in that order. The script checks the current context before creating anything. It leaves cluster configuration and classes intact.

```sh
go build -o ./graft-group ./cmd/graft-group
KUBECONFIG=/path/to/disposable-test.yaml bash tools/group-restore/live.sh \
  --test-cluster storage-lab group-class immediate-class
```

The script verifies the namespace UID before deleting the namespace on exit. It waits for PV and snapshot content references to disappear. If interrupted, inspect the printed namespace before retrying. Always compare backend inventories against the baseline, including after failures.

A successful run demonstrates recovery for one capture and workload. It cannot establish general cross-volume atomicity, performance or storage savings. Repeat under representative load, storage pressure and failure scenarios before approving any driver. Keep the source stopped where the backend cannot guarantee consistent group capture. Never fall back to sequential independent snapshots.
