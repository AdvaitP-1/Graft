# Capacity and namespace checks

Run `make scale` on a host that can run [the demo](../m1/README.md). Use an idle host and run one lab at a time for timing comparisons. The guest starts a local K3s cluster with ZFS, installs two managers per team and populates the default team's synthetic template. Setup, seeding and image downloads are outside the reported branch times.

The default inserts 1 GiB of payload in addition to the ordinary fixture. Each row has a 1 KiB body stored inline without PostgreSQL or ZFS compression. The database size also includes row, page and index overhead. For a larger trial use `GRAFT_SCALE_GIB=10 make scale` or `GRAFT_SCALE_GIB=50 make scale`. These sizes use a 112 GiB sparse guest disk with an 84 GiB pool. Allow space for the full disk and separate headroom on the host. The larger trials have a one-hour guest timeout.

## Capture a 50 GiB run

Run these commands from the repository root. Keep a separate log per trial.

```sh
GRAFT_SCALE_GIB=50 make scale > scale-50.log 2>&1 &&
    go run ./tools/scale/report -gib 50 scale-50.log
```

The fixture inserts 52,428,800 rows into a 64 GiB claim. The report reads the log locally, checks that the source and ten distinct clones are large enough for the requested payload, verifies a shared snapshot origin and rejects any clone whose private allocation equals or exceeds the source database size. It requires successful quota, connection, isolation and cleanup checks. It emits JSON with the database size, all ten readiness observations and the sum of the clones’ private allocations before client queries. Use `-gib 1` or `-gib 10` with the corresponding log for smaller trials.

## What counts as a pass

1. The requester can create and delete branch requests but cannot patch their status, use another team's namespace, read Secrets, create Pods or publish a template. The independent managers cannot access the other team's protected resources.
2. A namespace ResourceQuota reports zero used slots. Registration of a new CRD can precede quota discovery. Wait for the controller to populate `status.used` before enabling access.
3. A Go client impersonating the requester submits 100 concurrent creates. Exactly ten must succeed. Every other response must be a denial from the expected quota. A timeout, missing permission or uninitialized quota fails the test.
4. All ten branches become Ready with distinct ZFS datasets from the seed. The log reports the Kubernetes creation-to-Ready times at one-second resolution, then the dataset name, used bytes, referenced bytes and clone origin. Used bytes include startup writes. Compare on the same driver and workload.
5. Ten independent client Pods use TLS and SCRAM to query the final payload row. A client in the other namespace with a copied branch label must receive no PostgreSQL response.
6. Deleting a branch frees one slot. Its replacement must reach Ready. After teardown, the quota returns to zero and Kubernetes and ZFS report no remaining branch or source storage.

## Installation boundary

Inspect `bash config/tenancy/render.sh billing` to see the manager, Roles, quota and requester for a dedicated team. Install CRDs separately. The rendered resources use the demo image and omit the source and refresh pipeline. A platform operator must approve templates, manage client Pods and deliver credentials. Assign the requester identity to one trusted team. Its members can see and delete each other's requests. Anyone able to create arbitrary Pods in the team's preview namespace can mount its Secrets.

The limit counts requests in a single namespace including pending and terminating branches. It does not bound bytes, concurrent database connections, CPU or spending across installations. Enforce independent storage and compute limits and monitor available pool space. A local test cannot certify a particular production capacity, network plugin or failure domain.

## Reference runs

The reference runs used four virtual CPUs, 8 GiB of RAM, K3s 1.36.8, PostgreSQL 18.7 and OpenEBS ZFS LocalPV 2.11.2 on Linux arm64. Each admitted ten of 100 requests, rejected 90 on quota, passed all ten authenticated queries and reclaimed storage.

| Synthetic payload | Database bytes before shutdown | Creation to Ready across ten branches | Sum of ZFS used bytes for ten clones |
| --- | ---: | ---: | ---: |
| 1 GiB | 1,266,652,863 | 3–5 s | 9,584,640 |
| 10 GiB | 12,525,557,439 | 2–4 s | 9,953,280 |
| 50 GiB | 62,565,054,143 | 4–7 s | 10,194,944 |

The 50 GiB run includes the branch identity flushes added after the worker recovery test. The 1 and 10 GiB results predate that change. All three runs used warm images and different host loads. The samples cannot establish a relationship between payload size and latency. The allocation sample excludes the shared source and precedes client queries and migrations. Measure write-heavy workloads separately.
