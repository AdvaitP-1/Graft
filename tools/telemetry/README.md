# Host and guest load

Run the sampler alongside a lab workload. It needs Python 3.11 or later, no third-party packages and no administrative access. Once the Linux guest is ready, use its Lima name as `vm`. Run these commands from the repository root and save the logs outside the checkout.

```sh
python3 -B tools/telemetry/sample.py --seconds 300 > ../host.jsonl &
host=$!
limactl shell --workdir=/tmp/graft-lab "$vm" python3 -B tools/telemetry/sample.py --seconds 300 > ../guest.jsonl
wait "$host"
```

Each line covers one window from `start_ms` to `end_ms` in Unix milliseconds. The default interval is one second. Use `--interval 2` for two seconds. The duration accepts 1 to 90,000 seconds. A slow collection can lengthen a window. The sampler skips missed boundaries and stops after the final collection. Match windows by timestamps after checking clock alignment. For an endurance branch, compare windows overlapping `request_ms` through `request_ms + ready_ms`, then through `request_ms + query_ms`.

- `cpu_busy_pct` measures aggregate CPU time in use. Linux excludes I/O wait, idle and stolen ticks. macOS uses Mach CPU load ticks.
- `memory_free_bytes` measures free pages at the window end. Low free memory alone says little about pressure. Compare Linux `memory_available_bytes`, `memory_stall_pct` and the change in swapped pages (`swapout_pages`).
- `read_bytes` and `write_bytes` count transfers during the window across whole virtio, SCSI and NVMe disks on Linux and block storage drivers on macOS. Device stacking can count a transfer at multiple layers. Keep host and guest totals separate.
- Linux `cpu_stall_pct`, `memory_stall_pct` and `io_stall_pct` measure the share of elapsed time with at least one stalled task using the pressure stall information (PSI) `some` counters.

Unavailable optional metrics, counter resets and disk inventory changes produce `null` in the affected fields. A required command or file failure stops collection. Check both exit statuses and compare with a baseline at similar concurrency. System-wide measurements include unrelated processes and cannot establish causation alone.

Run the offline tests with `python3 -B -m unittest discover -s tools/telemetry`.
