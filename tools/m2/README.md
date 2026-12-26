# Managed PostgreSQL templates

Run `make m2` in the repository root. This creates a temporary Lima VM using the same host requirements as [the M1 pilot](../m1/README.md). It installs K3s and OpenEBS, loads the locally built binaries and uses a synthetic PostgreSQL 18 source. No external database credentials are required.

## What the lab verifies

1. A branch referencing `masked-pg` waits for the first successful publication.
2. A read-only account streams 10,000 customers and 1,000 preferences over verified TLS. The importer writes transformed rows to an independent, empty volume.
3. PostgreSQL stops cleanly. The builder takes a snapshot and restores a temporary check volume. The verifier scans the restored files, including WAL, for a synthetic marker, checks database integrity and boots the same login and readiness scripts as the branch manager.
4. A client queries a real branch over TLS. Joined names must match across tables, names must be unique, notes must be null and regions must be redacted.
5. An unexpected source column, a deliberate marker hit and an interrupted worker each leave the approved generation unchanged. Two simultaneous builders must produce exactly one winning status update. The older branch keeps its original snapshot and pseudonyms.
6. The lab revokes both generations, waits for their branches to disappear and checks the Kubernetes, OpenEBS and ZFS inventories.

The marker check is a regression test for known values. It cannot prove the absence of all sensitive data. Use only synthetic fixtures in this pilot.

## Input contract

An operator supplies a [managed template](../../config/refresh/template.yaml), immutable by spec. Existing static M1 templates keep their snapshot name and UID. A managed template uses `managed: true` and a storage class. Both accept the same `DatabaseBranch.spec.templateRef` interface.

The [CronJob](../../config/refresh/cronjob.yaml) runs at 02:00 UTC with overlap forbidden. The demo suspends that schedule and starts Jobs explicitly. Its image names refer to guest-local containerd. Deployments outside the demo must supply their own trusted images and matching storage, networking and access controls.

| Input in `graft-db` | Purpose |
| --- | --- |
| Secret `graft-source` | A PostgreSQL URL in `source.dsn` with an explicit user and `sslmode=verify-full`. For a private CA include `ca.crt` and set `sslrootcert=/input/ca.crt`. |
| ConfigMap `graft-rules` | Exact [column policy](policy.json) and [trusted destination DDL](schema.sql). Only the operator may supply these. |
| Optional ConfigMap passed with `--checks` | A nonempty file named `canary` containing synthetic marker strings, one per line. Never use real secrets here. |

The trusted worker reads a single repeatable-read source snapshot. Define every public table and column, with parent tables first. Only plain persistent tables with integer and text columns are supported. The validator rejects unreviewed fields, views, sequences, triggers, large objects and unsupported types. Build the destination schema independently and recreate keys and constraints. The importer checks primary, unique and foreign key definitions. Other application semantics require review. User-provided SQL runs with destination administrator privileges.

| Action | Allowed input | Result |
| --- | --- | --- |
| `keep` | integer | Preserves an explicitly approved identifier |
| `hmac` | text | Produces 64 lowercase hexadecimal characters. Use the same domain for related keys. |
| `constant` | text | Substitutes the configured string |
| `nullify` | integer or text | Writes SQL NULL |

All actions preserve existing nulls. Each refresh creates an independent random key. Join consistency depends on matching input representations and domains. A uniqueness collision or foreign key failure aborts the import. Repeated values and preserved identifiers can still identify people. Treat policy review as a data-owner responsibility.

## Operations and recovery

The manager reads the published generation from template status. A refresh writes that status using the resource version read before building. An old Job cannot replace a newer publication. A head is eligible for new requests for 48 hours by default. Existing branches stay pinned until their own TTL, deletion or revocation. Refresh runs are bounded to 20 minutes for the build and 30 minutes overall. Size the fresh volume with `--size` and set the snapshot class with `--snapshot-class`.

Use the same trusted service account and arguments as the CronJob when running these operations. In the lab the runtime and preview namespaces are `graft-db` and `graft-preview`.

```sh
kubectl -n graft-db get databasetemplate masked-pg -o yaml
kubectl -n graft-preview get databasebranches -o custom-columns=NAME:.metadata.name,SNAPSHOT:.status.snapshotUID
graft-refresh --template=masked-pg --action=revoke --uid="$SNAPSHOT_UID"
graft-refresh --template=masked-pg --action=collect
```

Revocation blocks new pins and causes the controller to delete affected branches on reconciliation, normally within its 30-second audit interval plus teardown time. It is asynchronous. During an incident, suspend refreshes, restrict network access and revoke every affected UID. Replacing the active snapshot alone leaves older branches usable.

Collection runs before each refresh. It keeps the current snapshot and its base PVC, plus older generations while a branch is pinned. It counts terminating requests. If a publisher receives an ambiguous API response, it leaves the candidate intact for a later sweep. Unreferenced build volumes older than 40 minutes are eligible for cleanup. A stopped scheduler requires an explicit collection run. History is bounded at 128 records with room reserved to revoke the head.

Before uninstalling, suspend the schedule, finish or cancel outstanding Jobs, drain branch requests, revoke any remaining active generation and collect. Confirm the previous list and storage inventories are empty before removing templates, namespaces, roles or CRDs. The cleanup lookup depends on the template UID.

## Trust and scale limits

The importer and coordinator are privileged operator components. The source lives in `graft-ingest`. Only the build Pod in the operator-controlled `graft-db` namespace mounts the source Secret. Raw rows pass through importer memory. PostgreSQL on the new volume sees transformed values through a private Unix socket. The verifier and preview Pods do not mount source credentials. Keep database logs and core dumps restricted. Anyone able to create arbitrary Pods in the runtime namespace can mount Secrets. Enforce the [network policies](../../config/refresh/network.yaml) and keep users out of that namespace.

This pilot tracks one trusted preview namespace. Full refresh cost grows with the input size and includes verification on a restored volume. Branch startup uses the previously approved snapshot. No production scale, concurrent write consistency across volumes or anonymization guarantee is implied. See the separate [group restore guide](../../docs/group-restore.md).
