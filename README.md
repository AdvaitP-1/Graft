# Graft

Graft is an experiment in giving each pull request a disposable, writable PostgreSQL database on Kubernetes. This repository currently contains the **M0 storage feasibility probe**. It uses synthetic data only.

The probe starts a disposable Linux VM, creates a PostgreSQL database, and restores two independent volumes from a single snapshot. It drops a table and updates 1% of the rows in one clone. It then reads every fixture row in the original and the sibling, requests deletion of the parent while both clones are live, and checks that the storage is reclaimed.

## Run the probe

Use Go 1.26, Make, Bash and Lima 2.x with hardware virtualization. The tested host is an Apple silicon Mac. Allow four virtual CPUs, 8 GiB of RAM, a 32 GiB sparse virtual disk and internet access for the Ubuntu image, packages and container images. The runner also has an amd64 build path.

```sh
make test
make m0 > m0.json
```

`make test` runs vet and the race-enabled unit tests. It does not require a cluster. `make m0` creates a fresh Lima guest in plain mode with no host mounts. It provisions K3s, OpenEBS and a file-backed ZFS pool **inside the guest**. The runner never targets your existing kubeconfig or formats host disks. It removes the VM on normal exit and on handled failures.

Progress goes to stderr. A successful run writes a JSON report to stdout. Check the exit status before using the report. See the [M0 measurement guide](tools/m0/README.md) for the test boundaries, results and cleanup behavior.

## Scope

The intended use is a repeatable single-node storage test. There is no operator, production data ingestion, tenant isolation, or credential rotation in this milestone. PostgreSQL listens on the Pod's loopback interface. The synthetic databases in a run share one randomly generated fixture password, which is discarded with the lab. Never supply production data or credentials.

[Apache License 2.0](LICENSE)
