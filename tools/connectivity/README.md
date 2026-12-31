# Writer startup diagnostics

Call `writer_timings(runtime_namespace, preview_namespace, uids)` in the disposable lab after the clients finish and before deleting branches. The helper lists DatabaseBranches, labeled writer Pods and Pod events once per namespace pair. It uses the existing lab access and returns only timings and counts keyed by branch UID. It never requests Secrets or Pod logs.

| Field | Observation |
| --- | --- |
| `pod_create_ms` | Branch creation to writer Pod creation |
| `pod_schedule_ms` | Pod creation to successful scheduling |
| `pod_start_ms` | Scheduling to current PostgreSQL container start, including waits for mounts and sandbox setup |
| `postgres_ready_ms` | Container start to Pod Ready, including bootstrap and readiness probing |
| `publish_ms` | Pod Ready to branch Ready, including controller processing and credential publication |
| `writer_restarts` | Restart count for the current Pod's PostgreSQL container |
| `unhealthy_events` | Recorded Unhealthy occurrences for this Pod UID, including aggregated probes |

Kubernetes truncates these timestamps to whole seconds. Zero means both observations were in the same second. Missing or reversed intervals yield `null`. API read failures propagate to the caller. A restart or readiness change can replace the initial transition times. Events can be rate limited or delayed, so a zero count does not prove every probe succeeded. A successful client query remains the test of connectivity.

## Before PostgreSQL starts

The single-node K3s lab also reads up to five minutes of device events from the k3s journal and the last 4 MiB of the containerd log. Only timings and counts leave the guest. The collector matches Pod UIDs and container IDs. It uses the existing access inside the disposable VM and requires no extra operator permissions.

| Field | Observation |
| --- | --- |
| `schedule_to_sandbox_ms` | Precise Scheduled event to first sandbox request |
| `schedule_to_verify_ms` | Scheduled event to kubelet's first CSI attachment verification |
| `verify_to_mount_ms` | Attachment verification through successful device mount |
| `mount_to_sandbox_ms` | Device mount through first sandbox request, including other volume setup |
| `sandbox_ms` | First sandbox request through return of the sandbox ID |
| `sandbox_to_start_ms` | Sandbox creation through the PostgreSQL start request, including image preparation |
| `container_start_ms` | Container start request through successful return |
| `attach_failures` | FailedAttachVolume occurrences |
| `mount_timeouts` | FailedMount reporting a timeout or exceeded deadline, excluding unbound claims |
| `other_mount_failures` | Remaining FailedMount occurrences. Event messages are discarded |
| `unbound_claim_failures` | Subset of FailedMount events explicitly reporting an unbound PVC |
| `mount_failures` | Recorded FailedMount and FailedAttachVolume events including aggregated occurrences |

The first interval overlaps the next three. A reused device can have no new mount event. Unavailable intervals are `null`. For a long wait, inspect failure counts and individual intervals for that Pod. A large interval after device mount can include a separate Secret or ConfigMap delay. A restart may span more than one sandbox. Use the restart count to flag those samples.

Run the offline tests with Python 3.11 or newer from the repository root.

```sh
python3 -B -m unittest discover -s tools/startup
python3 -B -m unittest discover -s tools/connectivity
```

## First client read

A successful writer probe cannot verify the route from a new Pod. Use a trusted client in the preview namespace, labeled `graft.dev/client` with the branch UID, and mount the published Secret read-only at `/db`. Keep the network policy in place. Use a PostgreSQL client with SCRAM enforcement and a shell with GNU date and fractional sleep.

For example, include [read.sh](read.sh) in your client image at `/opt/graft/read.sh`. Run this from the same Pod that will apply the migration. Keep shell tracing disabled.

```sh
set -eu
. /opt/graft/read.sh
PGHOST=$(cat /db/host)
PGUSER=$(cat /db/username)
PGDATABASE=$(cat /db/database)
PGPASSWORD=$(cat /db/password)
export PGHOST PGUSER PGDATABASE PGPASSWORD PGCONNECT_TIMEOUT=3
export PGSSLMODE=verify-full PGSSLROOTCERT=/db/ca.crt PGREQUIREAUTH=scram-sha-256
read_when_ready 'SELECT 1'
test "$result" = 1
```

The helper retries a refused connection or connection timeout up to four times. It sleeps for 100, 200, 400 and 800 milliseconds. Connection attempts take additional time. The first successful read returns the row in `result` and the attempt count in `attempt`. Certificate, authentication and SQL errors stop the check. The caller checks the returned data. Keep writes outside the retry loop because a lost acknowledgment can leave a committed transaction.
