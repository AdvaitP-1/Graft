# Graft

Graft gives a pull request its own writable PostgreSQL database on Kubernetes. A small operator restores a copy-on-write volume from an approved snapshot, provisions a branch login and deletes the database when its lifetime ends.

**Graft is a single-node pilot for trusted developers using synthetic data.** The demo uses PostgreSQL 18, K3s and OpenEBS ZFS LocalPV. Do not use production snapshots or credentials.

## Run the demo

```sh
make demo
```

Use Go 1.26, Make, Bash and Lima 2.x with hardware virtualization. The tested host is an Apple silicon Mac. Allow four virtual CPUs, 8 GiB of RAM, a 32 GiB sparse disk and internet access for the Ubuntu guest, packages and images.

The runner builds the manager and creates a disposable Linux VM without host mounts. It uses the guest's kubeconfig and a file-backed ZFS pool inside that VM. It removes the VM on exit, including handled failures.

Watch two branches start from the same snapshot. The demo drops a table in one branch, checks the sibling, restarts PostgreSQL and verifies that the change persisted. It also checks network isolation, failed provisioning, manager recovery, TTL expiry and the final ZFS inventory. The ten-second target measures branch creation through readiness with the image already present. VM setup and seeding are separate.

## Refresh a masked template

Run `make m2` to exercise the [managed template workflow](tools/m2/README.md). It reads a synthetic source over TLS, masks rows in memory and writes a new PostgreSQL database on independent storage. The operator publishes a generation only after a test restore, integrity checks and an authenticated branch login. Existing branches keep their original data through a refresh.

The [masking policy](tools/m2/policy.json) explicitly lists every supported column. The lab tests schema drift, an interrupted import, physical and logical marker scans, competing publishers, revocation and reclamation. The [masking guide](docs/masking.md) covers supported types, composite keys and sequence handling. Review the [trust and scale limits](tools/m2/README.md#trust-and-scale-limits) before evaluating a larger dataset.

The optional [group restore lab](docs/group-restore.md) uses a separate guest and CSI driver. Single-volume branches require no group snapshot APIs.

## Try two teams

```sh
make m3
```

The [two-team lab](tools/m3/README.md) installs two Helm releases in one disposable VM. It uses short-lived requester credentials to create two branches named `pr-412`, runs a separate migration in each and checks that neither team can reach the other's database. It also replays synthetic GitHub events against the real CLI and cluster. No GitHub account is needed.

## Request a branch with the CLI

After a platform operator [installs the chart](docs/installation.md), approves a synthetic template and checks the [team policy](docs/policy.md), use a kubeconfig for the team's requester. This example uses Bash and jq.

```bash
set -euo pipefail
go install ./cmd/graft
ns=graft-alpha-preview
branch=$(graft create pr-412 --namespace "$ns" --template main-pg --request-id billing:412 --output json)
uid=$(jq -er '.uid | select(length > 0)' <<<"$branch")
graft wait pr-412 --namespace "$ns" --uid "$uid"
```

The [CLI](docs/cli.md) returns the endpoint and Secret name. A trusted deployment controller can mount that Secret in a client Pod labeled `graft.dev/client` with the branch UID in the preview namespace. Keep the UID for cleanup.

A Ready branch has published its credentials and passed a local database check. A new client Pod may still be waiting for network policy updates. Before applying a migration, run an [authenticated read](tools/connectivity/README.md#first-client-read) from the client Pod.

```bash
graft delete pr-412 --namespace "$ns" --uid "$uid" --request-id billing:412
```

For automation, see the [GitHub workflow example](examples/github-action/README.md). It requires a dedicated runner restricted to the reviewed workflow. Anyone with the team requester identity can manage all branches in that team. Use separate installations for mutually untrusted repositories.

## Request a branch in the original demo

The demo installs the operator and prepares a template called `main-pg`. In a lab with that setup, the [example request](examples/branch.yaml) creates a two-hour branch.

```sh
kubectl create -f examples/branch.yaml
kubectl -n graft-preview wait --for=condition=Ready databasebranch/pr-412 --timeout=60s
kubectl -n graft-preview get databasebranch pr-412 -o yaml
kubectl delete -f examples/branch.yaml
```

Read the [operator guide](tools/m1/README.md) for the client Secret, TLS configuration, template requirements and teardown order.

## Development

| Command | What it checks |
| --- | --- |
| `make test` | Go vet and race-enabled unit tests without a cluster |
| `make envtest` | CRD defaults, validation and status behavior on a local API server and etcd |
| `make generate manifests` | Regenerates Go deep copies and CRDs for review |
| `make test-helm` | Chart lint, rendered RBAC, admission settings and isolation tests with Helm 3.19.4 |
| `make m3` | Two Helm releases, live migrations, quota enforcement, upgrade, local PR events, manager outage and ordered teardown |
| `make endurance` | [24 hours of migrations](tools/endurance/README.md), expiry, snapshot rotation, memory sampling and storage checks in two teams |
| `make test-postgres` | Importer and restored-data checks with local `initdb` and `pg_ctl` on PATH |
| `make m2` | Refresh and revoke managed snapshots in a fresh VM |
| `make m2-group` | Optional CSI group capture, partial rollback and split WAL restore |
| `make m2-group-live` | Longhorn split data and WAL restore under concurrent transactions in a separate 40 GiB guest |
| `make scale` | [100 concurrent requests for ten slots](tools/scale/README.md), cross-team denials, authenticated queries and quota recovery |
| `GRAFT_SCALE_GIB=50 make scale` | Ten clones of a 50 GiB synthetic payload in a 112 GiB guest, with readiness and ZFS allocation measurements |
| `make namespace-reuse` | Delete a live preview namespace with both managers offline, restore them and verify that the replacement database rejects the old password |
| `make failover` | [Recover PostgreSQL after worker power loss](tools/failover/README.md) using two Longhorn replicas in two VMs on one host |
| `make partitions` | [Interrupt worker API and replica connectivity](tools/failover/README.md#connectivity-failures) three times each, verify acknowledged writes, then test worker power loss |
| `make pressure` | [Cold and cached startup, storage exhaustion and manager API interruption](tools/pressure/README.md) inside a single disposable VM |
| `make zfscheck` | [Compare ZFS metadata and reclamation](tools/zfscheck/README.md) with a fixed snapshot and periodic replacement |
| `make workloads` | [Ten bursts of 100 requests](tools/workloads/README.md), authenticated queries, migrations, measured write allocation and quota reuse |
| `make demo` | Real PostgreSQL, networking, reconciliation and storage cleanup in a fresh VM |
| `make m0 > m0.json` | Standalone [storage feasibility probe](tools/m0/README.md) with block usage and timing data |

The first envtest run downloads control plane binaries. CI also runs `make envtest ENVTEST_K8S_VERSION=1.37.0` and checks that generated files are current.

For independent physical machines, follow the [Longhorn host recovery procedure](tools/hosts/README.md). Its read-only checker requires an explicit Kubernetes context, operator inventory and external transaction records. Local VM tests share one physical host.

[Apache License 2.0](LICENSE)
