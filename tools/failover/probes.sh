#!/usr/bin/env bash
# Runs in the server guest with the verified identities loaded by check.sh.
monitor() {
    [[ ! -e partition.acks && ! -e partition.stop ]]
    local address id=1
    address=$(runtime get pod "${writer:?}" -o jsonpath='{.status.podIP}')
    [[ -n $address ]]
    query <<'SQL'
CREATE TABLE probes (id integer PRIMARY KEY);
CREATE TABLE witnesses (fault text, round integer, seen integer NOT NULL REFERENCES probes, PRIMARY KEY (fault, round));
SQL
    {
        echo 'SET synchronous_commit = on;'
        while [[ ! -e partition.stop ]]; do
            # Read only after the autocommit response. Persist acknowledgements outside the worker.
            echo "INSERT INTO probes VALUES ($id); SELECT id FROM probes WHERE id = $id;"
            ((id += 1))
            sleep 1
        done
    } | query "$address" >partition.acks
}

wait_for_commit() {
    local last=0 current deadline=$((SECONDS + 30))
    if [[ -s partition.acks ]]; then last=$(tail -1 partition.acks); fi
    while ((SECONDS < deadline)); do
        if [[ -s partition.acks ]]; then
            current=$(tail -1 partition.acks)
            if [[ $current =~ ^[0-9]+$ && $current -gt $last ]]; then return; fi
        fi
        sleep 1
    done
    fail "persistent client stopped acknowledging writes"
}

assert_writer() {
    : "${uid:?}" "${original:?}" "${agent:?}" "${volume:?}"
    local placement attachment
    placement=$(runtime get pods -l "graft.dev/branch-uid=$uid" \
        -o jsonpath='{range .items[*]}{.metadata.uid} {.spec.nodeName} {.status.containerStatuses[0].restartCount}{.metadata.deletionTimestamp}{"\n"}{end}')
    [[ $placement == "$original $agent 0" ]] || fail "expected the original writer only, found $placement"
    attachment=$(kubectl get volumeattachments.storage.k8s.io \
        -o jsonpath="{range .items[?(@.spec.source.persistentVolumeName==\"$volume\")]}{.spec.nodeName} {.status.attached}{.metadata.deletionTimestamp}{end}")
    [[ $attachment == "$agent true" ]] || fail "unexpected attachment during partition: $attachment"
    storage_identity | diff - failover.identity
}

target() {
    : "${server:?}"
    wait_for_commit
    assert_writer
    case $1 in
        api) kubectl get node "$server" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' ;;
        replication)
            longhorn get replicas.longhorn.io -l "longhornvolume=$volume" \
                -o jsonpath="{range .items[?(@.spec.nodeID==\"$server\")]}{.status.ip}:{.status.port}{end}"
            ;;
        *) exit 2 ;;
    esac
}

observe() {
    case $1 in
        api)
            kubectl wait --for=condition=Ready=Unknown "node/$agent" --timeout=100s
            echo "Worker unreachable. Keeping original writer attached until independent power confirmation."
            system rollout restart deployment/graft-manager
            system rollout status deployment/graft-manager --timeout=45s
            [[ $(kubectl get node "$agent" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}') == Unknown ]]
            ;;
        replication)
            wait_replicas "$agent" degraded
            kubectl wait --for=condition=Ready "node/$agent" --timeout=10s
            ;;
        *) exit 2 ;;
    esac
    wait_for_commit
    assert_writer
}

restored() {
    local mode=$1 round=$2 seen
    [[ $mode =~ ^(api|replication)$ && $round =~ ^[1-3]$ ]]
    kubectl wait --for=condition=Ready "node/$agent" --timeout=90s
    wait_replicas "$agent" healthy
    preview wait --for=condition=Ready databasebranch/pr-412 --timeout=45s
    wait_for_commit
    assert_writer
    seen=$(query <<<"SELECT seen FROM witnesses WHERE fault='$mode' AND round=$round")
    grep -Fxq "$seen" partition.acks || fail "worker did not observe an acknowledged transaction"
}

verify_ledger() {
    local count
    [[ -s partition.acks && -f partition.stop ]]
    query <<<'SELECT id FROM probes ORDER BY id' | diff - partition.acks
    count=$(query <<<'SELECT count(*) FROM witnesses')
    [[ $count == 6 ]] || fail "expected six independent worker writes"
    echo "Verified $(wc -l <partition.acks) acknowledged writes and all worker probes"
}
