# Two-team endurance lab

Use the [demo prerequisites](../../README.md#run-the-demo) on an awake machine. Run a short check first, then save an uninterrupted day's output. Both commands create and remove their own Lima guest with synthetic PostgreSQL data.

```sh
GRAFT_SOAK_SECONDS=120 make endurance
make endurance > endurance.log 2>&1
```

The duration covers the workload. Allow additional time for setup, the last cycle and teardown. Values from 120 through 86400 seconds are accepted. Only 86400, the default, exercises the full day. Keep the entire log, including failures and the exit status.

## Collect host and guest measurements

Set `GRAFT_TELEMETRY_DIR` to an existing directory outside the repository. The launcher creates a private subdirectory and records [one-second host and guest measurements](../telemetry/README.md) in separate JSON lines files for the duration of the guest command. Missing or prematurely stopped samplers fail the run. The default run does not collect host data.

```sh
GRAFT_TELEMETRY_DIR="$(mktemp -d)" GRAFT_SOAK_SECONDS=120 make endurance
```

Use each branch's `request_ms` and `query_ms` to locate the overlapping samples. Compare CPU and I/O stalls in the guest against resource use on the host. Repeat under controlled load before attributing a slowdown to contention.

## Workload

Roughly once per minute, two concurrent requesters use fresh credentials to open identically named branches against separate golden snapshots. Each team launches its own client immediately after verifying its branch is ready. The client performs an authenticated TLS query, then writes and verifies an indexed table of 100,000 rows. Once both migrations succeed, each team checks that the other team's database is unreachable. The teams alternate between a UID-checked delete and automatic expiry at 45 seconds. The next cycle waits for both quotas to return to zero, client and runtime resources to disappear, and storage to match the expected inventory.

After the first cycle and hourly thereafter, the lab replaces alpha's static golden snapshot from the same synthetic seed and restarts both alpha managers. It checks the new template pin, allows only the three corresponding OpenEBS snapshot inventory entries to change and exercises the new snapshot in the next cycle. Beta stays running throughout to expose longer-term memory growth. This tests static snapshot rotation between batches. Managed publication and masking are covered in the [refresh lab](../m2/README.md).

For a control run, use `GRAFT_SOAK_ROTATE=0 GRAFT_SOAK_SECONDS=7200 make endurance`. Compare it with a run of equal duration using `GRAFT_SOAK_ROTATE=1` (the default). The control skips both snapshot rotation and planned manager restarts. It keeps all branch, inventory and manager identity checks. Its completion record always reports `full_day: false`, even after 86400 seconds.

## Reading the log

Each JSON line with an `endurance` field records a start, cycle, rotation or completion. Compare the following over time.

- `ready_ms`, `query_ms` and `gone_ms` measure elapsed milliseconds since each CLI request. Query time includes client Pod startup and the first successful authenticated query. `drain_ms` includes the remaining TTL and storage reclamation.
- `launch_delay_ms` covers the interval between readiness and starting the client, excluding quota and isolation checks. A slow peer can still delay cleanup. `client_ms` covers Pod startup and the authenticated read. The two intervals plus `ready_ms` sum to `query_ms`. Check `retries` and the [writer timings](../connectivity/README.md) to investigate a slow query.
- `private_bytes` is the ZFS clone's used space sampled after the migration. `pool_active_bytes` and `pool_idle_bytes` are whole-pool allocations with both clones present and after reclamation.
- Idle samples follow a pool sync. `dataset_used_bytes` sums the two immediate child datasets, including their snapshots. `pool_residual_bytes` subtracts that sum from pool allocation. This difference can include pool metadata and accounting delays. Review it alongside `pool_freeing_bytes` (space awaiting reclamation) and the exact inventory checks before attributing growth to leftover data.
- `blocks` records the allocated bytes in [ZFS block categories](../zfscheck/README.md) at the start, on the first drained cycle after each hour and at completion. Compare changes in `total_bytes`, `metadata_bytes` and `plain_file_bytes`. The categories overlap. A missing or malformed block report fails the run.
- `manager_working_set_bytes` comes from the guest kubelet, keyed by team, Pod UID and container start time. Compare each beta process with itself over the run. Compare alpha replicas of similar age across restarts. An unexpected restart fails the run.
- `manager_metrics` uses the same process keys. The lab reads the existing loopback endpoint from each manager's network namespace in the disposable Linux VM. Compare `live_heap_bytes` after `collections` advances, along with `goroutines` and process `rss_bytes`. The Go collector reports live heap at the last GC. RSS includes non-heap pages and may include shared pages. Kubelet working set uses separate cgroup accounting. Missing metrics or a mismatched Pod invalidate the sample.

Require a zero exit status including final uninstall and storage checks. A full-day run also needs a `complete` record with `full_day` true. Review memory, disk and timing trends separately before accepting a result. This experiment measures two teams with one live branch each on one physical host.

Run the offline checks with `python3 -B -m unittest discover -s tools/endurance`.
