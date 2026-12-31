# PostgreSQL migration workload

Run `make workloads` with the [scale lab prerequisites](../scale/README.md). The host creates one disposable guest with a synthetic PostgreSQL fixture. Each round sends 100 simultaneous requests to a namespace with ten slots. All ten admitted requests must complete the migration. Each remaining request must receive a denial from the expected quota. A failed request, timeout, failed verification or leak stops the run.

```sh
make workloads > workloads.log 2>&1
```

The default is ten rounds and a 1 GiB payload. For a longer run, choose the number of rounds with `GRAFT_WORKLOAD_ROUNDS` from 1 through 5000. Use `GRAFT_SCALE_GIB=10` or `GRAFT_SCALE_GIB=50` for a larger base. Allow for a 112 GiB sparse disk on the larger sizes. Run each size separately on an idle host. The round count controls the amount of work. Use measured elapsed time to substantiate a soak duration.

## What happens in a round

1. The [scale client](../scale/main.go) races the unprivileged creates. Once the controller reports a branch Ready, the harness launches a client Pod with its own Secret and no service account token.
2. The client verifies TLS and authenticates with SCRAM. It queries the last payload row, copies the 100000 synthetic customers into a billing table, widens the ID column to force a table rewrite, updates every tenth row, builds a unique index and commits.
3. A new connection checks the row count, ID range, update count and branch identity. All branches use the same table name and write their own UID. A shared destination or a stale table fails the round.
4. The harness checks that every request has a distinct claim and each ZFS dataset shares the same source snapshot. It removes the clients and branches, waits for all quota slots to return and checks for leaked credentials, workloads and datasets. The next round reuses the same request names with fresh UIDs. The runner removes the source after the last round.

## Reading the results

Retain the entire log. Require a successful command exit and the final `Workload and storage cleanup passed` marker. Each round records the submission time in Unix milliseconds and emits a JSON object with samples keyed by branch UID. A final JSON object named `workload` summarizes that run. Each metric includes its sample count and maximum. Groups of at least 100 samples also include the median and nearest rank p95. Ten rounds produce 100 branch samples and only ten cleanup and allocation samples.

| Metric | Measurement |
| --- | --- |
| submitted_query_ms | Release of the 100 concurrent requests through validation of the first authenticated result |
| ready_ms | Branch creation through the Ready transition |
| claim_ms | Branch creation through PVC creation |
| binding_ms | PVC creation through the matching persistent volume entering Bound |
| bound_to_ready_ms | Bound through branch Ready, including database startup and readiness checks |
| ready_to_launch_ms | Ready through submission of the client batch, including polling and any remaining admission checks |
| client_startup_ms | Client batch submission through the first connection attempt, including Pod creation, scheduling and Secret mounts |
| retries | Failed attempts before the first successful query |
| retry_ms | Time spent on failed attempts and retry sleeps |
| connect_ms | Start of the successful psql invocation through PostgreSQL receiving the statement, including routing, TLS and SCRAM |
| query_return_ms | Server receipt of the statement through client verification of the returned row |
| query_ms | Creation through the first authenticated query, including client scheduling, routing and retries |
| commit_ms | Creation through the migration commit acknowledgment |
| migration_ms | Elapsed client time between the authenticated query and migration completion |
| sampled_peak_bytes | Largest observed sum of private ZFS bytes across the ten clones in the round |
| cleanup_ms | Batch deletion request through branch removal, quota release and storage reclamation, excluding client and source teardown |

The [first read](../connectivity/README.md#first-client-read) retries transient connection errors. The lab also records [writer startup stages](../connectivity/README.md) once per batch before deleting the branches. An unavailable measurement appears as `null`. Summaries count only available values and report `null` if every measurement is missing.

Use `submitted_query_ms` for end-to-end latency. The load generator, server and client share the guest clock. The start time comes from the release of the batch in Go and includes admission. The server reports `statement_timestamp()` in the same query as the payload read. The client measures the check of that result. All three use milliseconds.

For historical comparisons, `query_ms` and `commit_ms` start at the Kubernetes creation timestamp. Creation, binding and Ready timestamps use whole seconds. A truncated start can add up to one second to intervals ending at millisecond precision. For each UID, `claim_ms`, `binding_ms` and `bound_to_ready_ms` sum to `ready_ms`. Add launch, startup, retry, connection and return times to recover `query_ms`. Inspect those stages on the slowest UIDs. Summing stage percentiles gives a misleading result because different UIDs can set each percentile.

Allocation samples are taken on each polling pass and after syncing the pool when the migrations finish. Brief peaks between samples can be missed. The payload size varies the base. The write set remains fixed.

The seed loads the database image before the first admission. These are warm image samples. Use separate runs for cold image measurements. The ten second target applies to warm branch readiness. A slower result should prompt profiling. Never discard failed trials or pool different fixture sizes to reach the percentile threshold.

Run the offline tests from the repository root with `python3 -B -m unittest discover -s tools/workloads` using Python 3.11 or newer.
