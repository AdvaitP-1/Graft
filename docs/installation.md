# Install Graft for one team

Use a dedicated Kubernetes context with trusted synthetic PostgreSQL 18 data. The platform operator owns the installation, source snapshots and template approvals. One team shares a preview namespace. Anyone who can create arbitrary Pods there can mount other branch Secrets.

## Rehearse a clean install

Run `make m3` from the repository root with Go 1.26, Make, Bash, Lima 2.x and internet access. Allow four virtual CPUs, 8 GiB of memory and a 32 GiB sparse disk. The [two-team lab](../tools/m3/README.md) creates its own VM, loads the manager image, installs the CRDs, checks admission and seeds both teams. It verifies authenticated queries before and after an upgrade and removes the VM on exit. No existing cluster or registry is required.

For an independent trial, record the checkout revision, host, time to first query, quota waits and every step requiring help. Report the first failed command and its diagnostic with credentials removed. Keep lab timing separate from an installation on your own cluster.

## Prerequisites for an existing cluster

- Kubernetes 1.36 or later, Helm 3.19.4, Bash and kubectl. Use an account that can install the shared CRDs, admission policies, namespaced RBAC and cleanup ClusterRoles and impersonate the requester for policy checks.
- An enforcing NetworkPolicy implementation, the CSI snapshot controller and CRDs, and OpenEBS ZFS LocalPV on a single node. The [lab classes](../tools/m0/classes.yaml) use a pool named `graft`. Both classes must be named `graft-zfs`, use `zfs.csi.openebs.io` and delete underlying assets on reclamation. Reserve capacity for the seed, branches and migration writes.
- A manager image containing the Linux binary at `/manager`. The lab imports `localhost/graft-manager:m3` into containerd. For your cluster, use a registry accessible from all nodes and set `MANAGER_IMAGE` to the full published image reference including its digest, e.g. `registry.example.org/graft/manager@sha256:…`.

A connected Helm install reads the StorageClass and sets `--immediate-storage-class` only for immediate binding. The manager then waits for a bound claim with a volume name before creating PostgreSQL. It watches branch claims in its own runtime namespace. Offline Helm renders omit this option. The static lab Deployment sets it for `graft-zfs`. Remove it if adapting that manifest to `WaitForFirstConsumer`, since that mode needs a Pod to schedule the volume. Reinstall or upgrade the configuration if the class is replaced.

For example, build an image for a Linux node using a matching architecture. Set `IMAGE` to a registry tag you control. Publish through your normal image pipeline and record its digest.

```sh
build=$(mktemp -d)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o "$build/manager" ./cmd/manager
docker build --platform linux/arm64 -t "$IMAGE" -f - "$build" <<'DOCKERFILE'
FROM scratch
COPY --chmod=0555 manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]
DOCKERFILE
```

## Install

Run from the repository root. Confirm that Helm and kubectl use the same dedicated context. Install the CRDs once per cluster and keep them installed across team upgrades and removals.

```sh
kubectl config current-context
bash tools/helm/crds.sh
```

The helper waits for both CRDs to become established. It allows up to 35 seconds for [quota discovery](policy.md#verify-admission-before-handing-out-access) when the branch CRD is new.

Choose a team name of at most 24 lowercase letters and digits starting with a letter. Reserve three fresh namespaces. Run each step only after the preceding command succeeds.

```sh
helm install alpha charts/graft -n graft-alpha-system --create-namespace \
  --set team=alpha --set-string image="${MANAGER_IMAGE:?set the published manager image}" --wait
bash tools/policy/check.sh --before-enable alpha
```

The chart checks the CRDs, storage classes and existing template storage settings during a connected install or upgrade. Offline rendering skips live checks. Admission restricts new templates to the supported storage class. The `graft-requester` service account has no binding until the operator enables access. If a dry run fails, leave access disabled and inspect the policy and API server events.

| Namespace | Purpose |
| --- | --- |
| graft-alpha-system | Helm release, manager and election lease |
| graft-alpha-db | Protected storage, templates, snapshots, database workloads and server credentials |
| graft-alpha-preview | Team requests, client credentials and trusted client Pods |

Prepare an approved synthetic PostgreSQL 18 source in `graft-alpha-db` before creating the template. The chart provides no source data. Use your platform's provisioning tools to reproduce the [fixture](../tools/m1/seed.sh). That script runs only inside a disposable Lima guest.

1. Use the [pinned PostgreSQL image](../internal/postgres/image.txt) and mount a 2 GiB `graft-zfs` claim at `/var/lib/postgresql`. Keep the default data directory, local WAL and no external tablespaces.
2. Keep `postgres` as the only login. Run the fixture SQL in the `postgres` database, including the single-row `public.graft_marker` table. Check the [startup requirements](../internal/postgres/start.sh) before taking the snapshot.
3. Shut PostgreSQL down cleanly and take a `VolumeSnapshot` named `golden` with the `graft-zfs` snapshot class. Keep the snapshot and its source claim intact while branches depend on them.

```sh
kubectl -n graft-alpha-db wait --for=jsonpath='{.status.readyToUse}'=true volumesnapshot/golden --timeout=180s
uid=$(kubectl -n graft-alpha-db get volumesnapshot golden -o jsonpath='{.metadata.uid}')
kubectl -n graft-alpha-db create -f - <<YAML
apiVersion: graft.dev/v1alpha1
kind: DatabaseTemplate
metadata:
  name: main-pg
spec:
  snapshotRef: golden
  snapshotUID: "$uid"
  storageClassName: graft-zfs
  engine: postgres
YAML
```

Enable requester access, then verify admission before issuing any short-lived tokens.

```sh
helm upgrade alpha charts/graft -n graft-alpha-system --reuse-values --set requesterEnabled=true --wait
bash tools/policy/check.sh alpha
```

If checks fail, disable access with the same upgrade command and `--set requesterEnabled=false`. After they pass, [request a branch](cli.md) with a dedicated requester kubeconfig. Repeat the install with `beta` in place of `alpha` for a second team. Give that team its own approved snapshot in `graft-beta-db`.

## Upgrade

Review the [policy controls](policy.md) and [default values](../charts/graft/values.yaml). The operator controls the template allowlist, maximum lifetime, concurrent branches and runtime request budgets. These budgets include seed and maintenance workloads. The TTL setting accepts one integer unit in seconds, minutes or hours from 10 seconds through 24 hours. CPU accepts an integer or millicores. Memory and storage accept positive integer Mi, Gi or Ti quantities.

Preserve the release name, team and namespace. Review CRD changes separately before upgrading. To change capacity within this chart version while keeping live branches, record their UIDs and snapshot pins, then run the upgrade.

```sh
kubectl -n graft-alpha-preview get databasebranches -o custom-columns='NAME:.metadata.name,UID:.metadata.uid,SNAPSHOT:.status.snapshotUID'
helm upgrade alpha charts/graft -n graft-alpha-system --reuse-values --set policy.maxBranches=3 --wait
kubectl -n graft-alpha-system rollout status deployment/graft-manager
```

Compare the same branch and snapshot UIDs, run an authenticated query and recheck admission when a slot is free. Tightening quotas can block new requests while existing usage exceeds the new limit. For changes to the approval rules, stop request traffic and disable requester access until the new policy has been verified.

## Uninstall safely

Stop request workflows. Remove clients and close branches using their recorded UIDs. Wait for branch deletion and storage reclamation. Keep the manager, system namespace and cleanup permissions intact throughout this step.

```sh
kubectl -n graft-alpha-preview get databasebranches
kubectl -n graft-alpha-db get pods,pvc,services,secrets,networkpolicies -l graft.dev/branch-uid
bash tools/helm/uninstall.sh alpha
```

Use the helper for every removal. A direct `helm uninstall` can remove the manager before its cleanup RoleBinding releases its finalizer. The helper refuses live branches and leftover runtime resources, revokes requester access, checks again for requests, then waits for the manager to release the binding before removing the release. On timeout restore the manager, investigate remaining requests and retry. Never strip finalizers.

All three namespaces, source assets and shared CRDs remain for operator review. Inspect the storage backend, archive any required data, and remove retained assets separately when safe. Check the other team's installation before making changes to any shared cluster resource.
