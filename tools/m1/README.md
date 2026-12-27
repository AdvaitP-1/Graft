# Operating the M1 lab

Run `make demo` from the repository root. The runner loads the Linux manager binary into the guest's containerd as `localhost/graft-manager:m1`. The [manager manifests](../../config/manager) expect this local image. The scripts inside the guest run as root and assume an empty lab.

## Resource ownership

| Namespace | Contents |
| --- | --- |
| `graft-system` | Two manager replicas, one service account and an election Lease |
| `graft-db` | Operator-controlled templates, snapshots, volumes, server Secrets, database Pods, Services and network policies |
| `graft-preview` | Branch requests, client Secrets and test clients |

The leader reconciles up to four branches concurrently. Indexed watches map template and labeled writer changes back to branch requests. The manager reads approval, credentials and ownership directly from the API. A system Role permits leader election. Drain older managers without leader election before starting this Deployment. Two replicas on one node protect against a manager exit only.

The runtime Role allows individual Secret reads. In the preview namespace, an ordinary Role permits branch deletion and client Secret creation and update. A separate RoleBinding named `graft-manager-cleanup` grants access through the `graft-preview-manager` ClusterRole only in that namespace. The manager can read and delete individual Secrets, finish branch requests and release the binding's finalizer. Keep unrelated credentials out of these namespaces. The demo verifies that the manager cannot list Secrets or read them in `kube-system`.

Only a trusted operator should manage the source and runtime objects. The [seed script](seed.sh) creates a synthetic PostgreSQL 18 fixture with 100,000 customers and 1,000 preferences, shuts it down cleanly and snapshots its single volume. The fixture uses local WAL, no external tablespaces, a single initial login and a one-row `public.graft_marker` table. The marker checks the fixture format. It cannot establish that arbitrary data is safe.

A `DatabaseTemplate` names a ready snapshot, its UID and the restore storage class. The controller records the template and snapshot UIDs before it creates resources. Keep the approved snapshot and template intact until every dependent branch is gone. The CSI restore request references a snapshot by name, so the UID check alone cannot guard against concurrent replacement. Use new names for new sources.

## Connecting

The branch spec is immutable. Its TTL starts at creation, defaults to two hours and must be between ten seconds and 24 hours. Inspect the Ready condition and its reason for progress. A stalled claim can remain in Provisioning until expiry.

1. Wait for Ready. Use the branch's `metadata.uid` as the value of the client Pod label `graft.dev/client` in `graft-preview`.
2. Mount the Secret named by `status.secretName` read-only. The manager first creates an empty, branch-owned Secret, rechecks branch and source identity, then publishes immutable credentials using the Secret UID and resource version. Waiting for the Secret name alone can race publication. It contains `host`, `port`, `database`, `username`, `password` and `ca.crt`. Keep values out of logs.
3. Use the supplied service DNS name with `sslmode=verify-full`, the mounted CA file as `sslrootcert` and SCRAM authentication. Allow for a short delay while Kubernetes updates Service endpoints after a restart.

[The client test](check.sh) mounts a sibling Secret solely to verify that both password and network isolation work. An application needs only its own Secret. Anyone able to create arbitrary Pods in this shared preview namespace can select labels and mount Secrets. Use one trusted team per installation and a CNI that enforces network policy. See the [separate team and quota lab](../scale/README.md) and the [managed template workflow](../m2/README.md).

## Teardown and recovery

For a planned uninstall, stop new requests, drain all branches, delete the preview namespace and wait for it to disappear. Keep the system namespace, runtime namespace, manager, CRDs and cleanup ClusterRole until then. Do not delete all the manifests in one operation. Removing the cleanup binding in an active namespace waits for every branch to disappear.

If the preview namespace is deleted with live branches, its cleanup RoleBinding retains the manager's access until all branches finish deletion. The controller releases the binding after a direct API read confirms the request list is empty. The manager needs no cluster-wide Secret access. Keep the manager running or restore it after an outage. Stripping finalizers or force-finalizing a namespace bypasses these guarantees.

After deletion completes, reapply the manager manifests and any namespace-specific controls before allowing new requests. A branch with the same name receives a new UID, storage and credentials. Run `make namespace-reuse` to exercise [deletion with both replicas offline and same-name recreation](../namespace/run.sh) in a disposable guest.

The branch finalizer removes access and waits for the writer Pod to disappear before deleting its PVC. Backend reclamation can finish later. The demo checks the PV, OpenEBS and ZFS inventories independently, then removes the source. A lost live volume or server identity requires investigation. Graft refuses to silently start over on a new volume after publishing credentials.

If the host process was killed before its cleanup trap ran, use `limactl list` to identify the exact `graft-m0-m1-*` or `graft-m0-namespace-*` guest printed by that run. Remove only that guest with `limactl delete --force <guest-name>`.
