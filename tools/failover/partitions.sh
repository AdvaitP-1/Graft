#!/usr/bin/env bash
# Host orchestration. Rules and their independent rollback timers live only in the worker VM.
partition_check() {
    on_server timeout "$1" bash tools/failover/check.sh "${@:2}"
}

interrupt() (
    set -euo pipefail
    mode=$1
    round=$2
    address=$(partition_check 60 target "$mode")
    container=$(on_server kubectl -n graft-db get pod -l graft.dev/branch-uid \
        -o jsonpath='{.items[0].status.containerStatuses[0].containerID}')
    worker() {
        on_agent timeout 30 bash -se -- "lima-${agent:?}" "$@" <tools/failover/worker.sh
    }

    echo "Round $round: interrupting $mode connectivity"
    start=$SECONDS
    worker cut "$mode" "$address"
    trap 'worker heal "$mode" "$address"' EXIT
    partition_check 45 wait_for_commit
    echo "Round $round: confirmed a read and write within $((SECONDS - start)) seconds of interrupting $mode"
    partition_check 165 observe "$mode"
    worker write "${container#containerd://}" "$mode" "$round"
    worker heal "$mode" "$address"
    trap - EXIT
    start=$SECONDS
    partition_check 450 restored "$mode" "$round"
    echo "Round $round: verified $mode recovery in $((SECONDS - start)) seconds after restoring connectivity"
)

run_partitions() (
    set -euo pipefail
    local monitor_pid round
    partition_check 45m monitor &
    monitor_pid=$!
    trap 'on_server touch partition.stop' EXIT
    for round in 1 2 3; do
        interrupt api "$round"
        interrupt replication "$round"
    done
    on_server touch partition.stop
    trap - EXIT
    wait "$monitor_pid"
    partition_check 60 verify_ledger
)
