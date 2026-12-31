# Managed PostgreSQL templates

Run `make m2` in the repository root. This creates a temporary Lima VM using the same host requirements as [the M1 pilot](../m1/README.md). It installs K3s and OpenEBS, loads the locally built binaries and uses a synthetic PostgreSQL 18 source. No external database credentials are required.

## What the lab verifies

1. A branch referencing `masked-pg` waits for the first successful publication.
2. A read-only account streams 10,000 customers and 1,000 preferences over verified TLS. The importer writes transformed rows to an independent, empty volume.
3. PostgreSQL stops cleanly. The builder takes a snapshot and restores a temporary check volume. The verifier scans restored files including WAL and checks decoded rows for synthetic markers, checks database integrity and boots the same login and readiness scripts as the branch manager.
4. A client queries a real branch over TLS. Joined names must match across tables, names must be unique, notes must be null and regions must be redacted. The fixture also covers a composite UUID foreign key, an identity column, a serial column, dates, timestamps, numeric values, JSONB and arrays.
5. An unexpected source column, a deliberate marker hit and interruptions during import and verification each leave the approved generation unchanged. Two simultaneous builders must produce exactly one winning status update. The older branch keeps its original snapshot and pseudonyms.
6. The lab stops both managers, revokes the first generation twice, restarts the managers, revokes the second generation, waits for their branches to disappear and checks the Kubernetes, OpenEBS and ZFS inventories.

The marker check is a regression test for known values. It cannot prove the absence of all sensitive data. Use only synthetic fixtures in this pilot.

## Input contract

An operator supplies a [managed template](../../config/refresh/template.yaml), immutable by spec. Existing static M1 templates keep their snapshot name and UID. A managed template uses `managed: true` and a storage class. Both accept the same `DatabaseBranch.spec.templateRef` interface.

The [CronJob](../../config/refresh/cronjob.yaml) runs at 02:00 UTC with overlap forbidden. The demo suspends that schedule and starts Jobs explicitly. Its image names refer to guest-local containerd. Deployments outside the demo must supply their own trusted images and matching storage, networking and access controls.

| Input in `graft-db` | Purpose |
| --- | --- |
| Secret `graft-source` | A PostgreSQL URL in `source.dsn` with an explicit user and `sslmode=verify-full`. For a private CA include `ca.crt` and set `sslrootcert=/input/ca.crt`. |
| ConfigMap `graft-rules` | Exact [column policy](policy.json) and [trusted destination DDL](schema.sql). Only the operator may supply these. |
| Optional ConfigMap passed with `--checks` | A nonempty file named `canary` containing up to 64 synthetic markers, one per line. Each marker must be 1 to 256 ASCII letters, digits, underscores, periods or hyphens. Never use real secrets here. |

The worker reads one repeatable-read snapshot. Review the [masking rules and supported types](../../docs/masking.md) before writing a policy. Define every public table and column with parent tables first. Use the same domain for each corresponding pseudonymized foreign key. The importer checks constraints, reseeds owned sequences and refuses schema drift. Destination SQL runs with administrator privileges.

## Operations and recovery

The manager reads the published generation from template status. A refresh writes that status using the resource version read before building. An old Job cannot replace a newer publication. A head is eligible for new requests for 48 hours by default. Existing branches stay pinned until their own TTL, deletion or revocation. Refresh runs are bounded to 20 minutes for the build and 30 minutes overall. Size the fresh volume with `--size` and set the snapshot class with `--snapshot-class`.

Use the same trusted service account and arguments as the CronJob when running these operations. In the lab the runtime and preview namespaces are `graft-db` and `graft-preview`.

```sh
kubectl -n graft-db get databasetemplate masked-pg -o yaml
kubectl -n graft-preview get databasebranches -o custom-columns=NAME:.metadata.name,SNAPSHOT:.status.snapshotUID
graft-refresh --template=masked-pg --action=revoke --uid="$SNAPSHOT_UID"
graft-refresh --template=masked-pg --action=collect --zfs-namespace=openebs
```

Revocation first blocks new pins. The Job waits for the Services and writer Pods of matching branches to disappear, even if the manager is offline. The manager watches template updates and removes the remaining credentials, branch objects and storage. Retry the same UID while its history entry exists if the Job is interrupted. Inspect both the Job result and runtime inventories. An API deletion cannot prove that a process on an unreachable node has stopped. During an incident, suspend refreshes, restrict network access and revoke every affected UID. Publishing a replacement leaves older branches usable.

Collection runs before each refresh. It keeps the current snapshot and its base PVC, plus older generations while a branch is pinned. It counts terminating requests. The refresh removes a rejected candidate immediately when validation fails before publication or the status update conflicts. If the status write has an uncertain outcome, it preserves the candidate for a later sweep. Unreferenced build volumes older than 40 minutes are eligible for cleanup. A stopped scheduler requires an explicit collection run. History is bounded at 128 records with room reserved to revoke the head.

The lab CronJob enables `--zfs-namespace=openebs` for OpenEBS ZFS LocalPV. Pass the same flag to manual refresh and collection jobs. The driver can acknowledge snapshot deletion before its dependent clones have disappeared. The coordinator verifies the `snapshot-<VolumeSnapshot UID>` backend object against the source PV, records its namespace and name on the source claim and waits up to a minute for the driver to remove it before releasing that claim. This uses the lab snapshot naming convention. Other drivers can omit the flag.

The [refresh permissions](../../config/refresh/rbac.yaml) allow the coordinator to patch runtime PVCs and get individual ZFSSnapshot objects in the driver namespace. It cannot list or modify backend snapshots. If reclamation times out, keep the source PVC and its `graft.dev/zfs-snapshot` annotation intact. Inspect the driver and dependent clones, then retry collection after the orphan eligibility window. Never remove driver finalizers to accelerate cleanup.

Before uninstalling, suspend the schedule, finish or cancel outstanding Jobs, drain branch requests, revoke any remaining active generation and collect. Confirm the previous list and storage inventories are empty before removing templates, namespaces, roles or CRDs. The cleanup lookup depends on the template UID.

## Trust and scale limits

The importer and coordinator are privileged operator components. The source lives in `graft-ingest`. Only the build Pod in the operator-controlled `graft-db` namespace mounts the source Secret. Raw rows pass through importer memory. PostgreSQL on the new volume sees transformed values through a private Unix socket. The verifier and preview Pods do not mount source credentials. Keep database logs and core dumps restricted. Anyone able to create arbitrary Pods in the runtime namespace can mount Secrets. Enforce the [network policies](../../config/refresh/network.yaml) and keep users out of that namespace.

This pilot tracks one trusted preview namespace. Full refresh cost grows with the input size and includes verification on a restored volume. Branch startup uses the previously approved snapshot. No production scale, concurrent write consistency across volumes or anonymization guarantee is implied. See the separate [group restore guide](../../docs/group-restore.md).
