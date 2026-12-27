#!/usr/bin/env bash

test_storage() (
    local target=$1 sibling=$2 pv used result blocked
    pv=$(runtime get "pvc/graft-$target" -o jsonpath='{.spec.volumeName}')
    [[ $pv == pvc-* ]] || fail 'expected a provisioned claim'
    dataset=graft/$pv
    original=$(zfs get -Hp -o value quota "$dataset")
    used=$(zfs get -Hp -o value used "$dataset")
    (( original > used + 128*1024*1024 )) || fail 'unexpected clone quota'

    # Exhaust only this clone. Keep the shared pool and the source writable.
    trap 'zfs set quota="$original" "$dataset"' EXIT
    zfs set quota="$((used + 24*1024*1024))" "$dataset"
    local migration="CREATE UNLOGGED TABLE budget_test AS SELECT i, repeat('x', 1024) AS body FROM generate_series(1, 65536) i;"
    if result=$(query "$target" <<<"$migration" 2>&1); then
        fail 'migration unexpectedly fit in the reduced quota'
    fi
    [[ $result == *'Disk quota exceeded'* || $result == *'No space left on device'* ]] ||
        fail "unexpected migration failure: $result"
    [[ $(query "$sibling" <<<"SELECT count(*) FROM customers") == 100000 ]]
    zfs set quota="$original" "$dataset"
    trap - EXIT
    [[ $(query "$target" <<<"$migration SELECT count(*) FROM budget_test;") == 65536 ]]
    [[ $(query "$sibling" <<<"SELECT to_regclass('public.budget_test') IS NULL") == t ]]
    echo 'Full clone rejected the migration. Retry and sibling isolation passed.'

    runtime create quota storage-budget --hard=requests.storage=6Gi
    runtime wait --for=jsonpath='{.status.used.requests\.storage}'=6Gi quota/storage-budget --timeout=60s
    blocked=$(request blocked)
    preview wait --for=jsonpath='{.status.phase}'=Failed databasebranch/blocked --timeout=60s
    assert_empty runtime get "pvc/graft-$blocked" "pod/graft-$blocked" --ignore-not-found
    assert_empty preview get "secret/graft-$blocked" --ignore-not-found
    runtime delete quota storage-budget
    preview wait --for=condition=Ready databasebranch/blocked --timeout=60s
    [[ $(query "$blocked" <<<"SELECT count(*) FROM customers") == 100000 ]]
    preview delete databasebranch blocked --timeout=60s
    assert_branch_gone "$blocked"
    echo 'Storage budget blocked allocation and publication until capacity returned.'
)
