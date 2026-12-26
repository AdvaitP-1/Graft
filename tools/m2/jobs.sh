#!/usr/bin/env bash
source tools/m1/guest.sh

source_sql() {
    kubectl -n graft-ingest exec -i source -- psql -XqAtw -v ON_ERROR_STOP=1 -U postgres <<<"$1"
}

head_uid() {
    runtime get databasetemplate masked-pg -o jsonpath='{.status.active.snapshotUID}'
}

launch() {
    local name=$1
    shift
    system create job "$name" --from=cronjob/graft-refresh --dry-run=client -o json |
        python3 -c '
import json, sys
job = json.load(sys.stdin)
# Preserve manual job logs independently of the CronJob history limit.
job["metadata"].pop("ownerReferences", None)
container = job["spec"]["template"]["spec"]["containers"][0]
container["args"].extend(["--checks=graft-checks", *sys.argv[1:]])
json.dump(job, sys.stdout)
' "$@" | system create -f -
}

await_job() {
    local name=$1 expected=$2 state deadline=$((SECONDS + 150))
    while (( SECONDS < deadline )); do
        state=$(system get "job/$name" -o jsonpath='{.status.conditions[?(@.status=="True")].type}')
        if [[ " $state " == *" $expected "* ]]; then return; fi
        if [[ $state == *Failed* || $state == *Complete* ]]; then
            system logs "job/$name" >&2
            fail "$name ended in $state, expected $expected"
        fi
        sleep 1
    done
    fail "$name timed out"
}

job() { launch "$@"; await_job "$1" Complete; }
fail_job() { launch "$@"; await_job "$1" Failed; }
