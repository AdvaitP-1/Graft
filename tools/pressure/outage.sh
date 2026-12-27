#!/usr/bin/env bash

test_outage() (
    local deleting=$1 survivor=$2 claim lease ip queued expired
    addresses=()
    claim=$(runtime get "pvc/graft-$survivor" -o jsonpath='{.metadata.uid}')
    [[ -n $claim ]]

    # Limit the outage to the two manager Pods in this single-node guest.
    rule() { iptables -w 5 "$1" INPUT -s "$2" -p tcp --dport 6443 -j REJECT; }
    restore() {
        local address
        for address in "${addresses[@]}"; do rule -D "$address"; done
    }
    for ip in $(system get pod -l app=graft-manager -o jsonpath='{.items[*].status.podIP}'); do
        [[ $ip =~ ^10\.42\.[0-9]+\.[0-9]+$ ]] || fail "unexpected Pod address"
        rule -I "$ip"
        addresses+=("$ip")
        trap restore EXIT
    done
    [[ ${#addresses[@]} == 2 ]] || fail 'expected two manager addresses'

    lease=$(system get lease graft-manager -o jsonpath='{.spec.renewTime}')
    preview delete databasebranch cold --wait=false
    queued=$(request queued)
    expired=$(request expired 10s)
    sleep 15
    [[ -n $lease && $(system get lease graft-manager -o jsonpath='{.spec.renewTime}') == "$lease" ]] ||
        fail 'manager retained API access'
    runtime get "pvc/graft-$deleting" -o name
    assert_branch_gone "$queued"
    assert_branch_gone "$expired"

    restore
    trap - EXIT
    preview wait --for=delete databasebranch/cold databasebranch/expired --timeout=120s
    preview wait --for=condition=Ready databasebranch/queued --timeout=120s
    assert_branch_gone "$deleting"
    assert_branch_gone "$expired"
    [[ $(runtime get "pvc/graft-$survivor" -o jsonpath='{.metadata.uid}') == "$claim" ]]
    [[ $(query "$survivor" <<<"SELECT count(*) FROM budget_test") == 65536 ]]
    [[ $(query "$queued" <<<"SELECT count(*) FROM customers") == 100000 ]]
    [[ $(runtime get pods -l graft.dev/branch-uid -o name | wc -l) == 2 ]]
    [[ $(runtime get pvc -l graft.dev/branch-uid -o name | wc -l) == 2 ]]
    echo 'Queued creation, deletion, expiry and existing data survived the manager API outage.'
)
