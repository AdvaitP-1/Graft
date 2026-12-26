# M0 measurement guide

Run `make m0 > m0.json` from the repository root. Each run uses a new VM and an empty pool. A nonzero exit invalidates the run, even if some timings appeared on stderr.

## What runs

1. Create an isolated Ubuntu 24.04 guest with a 12 GiB sparse file as the sole ZFS pool device. Install K3s v1.36.8+k3s1 and OpenEBS ZFS LocalPV 2.11.2 using Helm 3.19.4. The [installer](setup.sh) checks the downloaded artifacts. The [classes](classes.yaml) select native ZFS datasets, 8 KiB records, immediate binding, no compression and deletion on release.
2. Create two separate 2 GiB claims and populate each PostgreSQL 18 database from scratch. The fixture contains 100,000 deterministic 960-byte payloads, an indexed flag and 1,000 related preference rows. Export the first database once with an uncompressed custom-format PostgreSQL dump. Restore the archive into a third, freshly initialized database. The dump stays inside the guest.
3. Stop PostgreSQL and require successful process exit before taking one CSI snapshot of the first volume. Restore two more claims from that snapshot. Verify each ZFS origin and require private usage at most 10% of referenced bytes before mounting. The test rejects a restored full copy.
4. Require authenticated TCP queries over loopback with SCRAM. Drop the preferences table and archive 1,000 customers on the warm clone. Run a checkpoint, measure the allocation change, then reread and verify the source. Request deletion of the parent and verify the migrated and original fixtures on their respective live clones. The assertions cover row counts, keys, relationships, flags and payload bytes.
5. Delete the namespace, wait for PVs, VolumeSnapshotContents, ZFSVolumes and ZFSSnapshots to disappear, and require the pool to contain only its root. The root's own allocation can change as ZFS updates metadata.

## Reading the report

Every trial starts immediately before PVC creation. Each timing is cumulative in milliseconds, including kubectl and the pre-boot storage measurement.

| Field | End of measurement |
|---|---|
| `bound_ms` | The claim becomes Bound. |
| `first_query_ms` | An authenticated SELECT 1 succeeds. A newly initialized database can still be empty here. |
| `populated_ms` | A known fixture row can be read after seeding, restoring or cloning. Use this for the primary comparison. |
| `verified_ms` | The full fixture passes validation. |
| `database_bytes` | PostgreSQL reports the database size, excluding cluster-wide files such as WAL. |
| `before_boot`, `after_load`, `after_migration` | ZFS reports used and referenced bytes after a pool sync. These include filesystem and database effects. |

`dump_ms` and `snapshot_ms` are one-time preparation costs, excluded from per-claim timings. The restore includes streaming the archive over kubectl exec. `migration_ms` includes the checkpoint. `reclaim_ms` starts just before namespace teardown, after the parent deletion request and final reads. VM startup and installation are reported separately on stderr.

The first seed starts with an empty image store. The probe removes the PostgreSQL image reference through the container runtime before the first clone. Cold in this report describes image availability, not empty network, page or ZFS caches. Remaining image layers may be reused. Warm trials reuse the locally available image. Use multiple independent runs for comparison. This small sequential workload does not predict a production latency percentile, throughput, or cloud bill.

## Why cleanup has an explicit order

On OpenEBS 2.11.2, deleting the last snapshot concurrently with its source PVC left a parent dataset behind in our initial tests. The [driver's deletion logic](https://github.com/openebs/zfs-localpv/blob/v2.11.2/pkg/driver/controller.go#L905-L940) checks whether the volume is already marked for deletion. The probe requests PVC deletion first and waits for that acknowledgment before requesting snapshot deletion. Both clones remain readable. The driver can finish reclamation after the clones disappear.

The lab deliberately fails if the driver does not acknowledge deletion or if either inventory remains nonempty. Never strip finalizers to make this check pass. If setup fails, inspect stderr for the failing stage, image pull, checksum or missing kernel module. If the host terminates abruptly, inspect `limactl list` and identify the exact disposable VM by the name in that run's log before removing it.

## Reference results

Two fresh Apple silicon VMs ran the same probe using Lima 2.0.3, Linux 6.8.0-90-generic, OpenZFS 2.2.2 and PostgreSQL 18.7. The Ubuntu image was cached. Other test VMs were running on the host during parts of these trials. The seeded PostgreSQL database measured 112,940,735 bytes. The whole ZFS dataset referenced about 257 MiB including cluster files and WAL.

| Measurement | Run A | Run B |
|---|---:|---:|
| VM and cluster setup | 44 s | 45 s |
| First seed to fixture query | 8.772 s | 8.243 s |
| Warm seed to fixture query | 5.721 s | 4.806 s |
| Warm logical restore to fixture query | 3.846 s | 4.307 s |
| First clone after image removal to fixture query | 2.377 s | 2.356 s |
| Warm clone to fixture query | 2.112 s | 2.065 s |
| One-time snapshot preparation | 2.074 s | 2.057 s |
| Private allocation per clone before boot | 8 KiB | 8 KiB |
| Warm clone after full verification | 416 KiB | 432 KiB |
| Warm clone after destructive migration | 23.68 MiB | 23.70 MiB |
| Namespace and backend reclamation | 28.255 s | 28.253 s |

Both runs preserved the source and sibling and reclaimed every child dataset and snapshot. The increase after the migration illustrates why a small initial footprint is insufficient for sizing a storage pool. Reproduce the probe on your own hardware before budgeting for a workload. Use the separate [scale lab](../scale/README.md) to test concurrent provisioning and larger synthetic payloads. The probe does not measure multi-node scheduling or live production snapshots.
