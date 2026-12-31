#!/usr/bin/env bash
set -Eeuo pipefail

server=$(hostname)
[[ $server == lima-graft-m0-ha-*-server && $PWD == /tmp/graft-lab ]] || exit 1
agent=${server%-server}-agent
source tools/m1/guest.sh

longhorn() { kubectl -n longhorn-system "$@"; }

diagnose() {
    kubectl get nodes
    runtime get pods,pvc,volumesnapshots
    preview get databasebranches,pods
    longhorn get volumes.longhorn.io,replicas.longhorn.io
    runtime get events --sort-by=.lastTimestamp | tail -12
}
trap 'diagnose >&2' ERR

empty_storage() {
    local contents backend deadline=$((SECONDS + 180))
    while true; do
        contents=$(kubectl get pv,volumesnapshotcontents,volumeattachments.storage.k8s.io -o name)
        backend=$(longhorn get volumes.longhorn.io,replicas.longhorn.io,snapshots.longhorn.io -o name)
        if [[ -z $contents && -z $backend ]]; then return; fi
        (( SECONDS < deadline )) || fail "storage remains: $contents $backend"
        sleep 2
    done
}

wait_replicas() {
    local node=$1 health=$2 state replicas deadline=$((SECONDS + 300))
    while true; do
        state=$(longhorn get "volumes.longhorn.io/$volume" \
            -o jsonpath='{.status.currentNodeID} {.status.robustness} {.spec.numberOfReplicas}')
        replicas=$(longhorn get replicas.longhorn.io -l "longhornvolume=$volume" \
            -o jsonpath='{range .items[?(@.status.currentState=="running")]}{.spec.nodeID}{"\n"}{end}' | sort)
        if [[ $state == "$node $health 2" ]]; then
            if [[ $health == degraded || $replicas == "$agent"$'\n'"$server" ]]; then
                echo "Volume $volume is $health on $node"
                return
            fi
        fi
        (( SECONDS < deadline )) || fail "unexpected Longhorn state: $state, replicas: $replicas"
        sleep 2
    done
}

client() {
    preview create -f - <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: client
  labels: {graft.dev/client: $uid}
spec:
  nodeSelector: {kubernetes.io/hostname: $server}
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 1
  containers:
    - name: postgres
      image: $PG_IMAGE
      command: ["sleep", "3600"]
      volumeMounts:
        - {name: credentials, mountPath: /db, readOnly: true}
  volumes:
    - name: credentials
      secret: {secretName: $writer}
YAML
    preview wait --for=condition=Ready pod/client --timeout=120s
}

query() {
    # shellcheck disable=SC2016 # Credentials are read only in the client container.
    preview exec -i client -- sh -ec '
        if [ -n "$1" ]; then export PGHOSTADDR=$1; fi
        PGHOST=$(cat /db/host)
        PGPASSWORD=$(cat /db/password)
        export PGHOST PGPASSWORD PGUSER=graft PGDATABASE=postgres PGCONNECT_TIMEOUT=3
        export PGSSLMODE=verify-full PGSSLROOTCERT=/db/ca.crt PGREQUIREAUTH=scram-sha-256
        for attempt in 1 2 3 4 5; do
            if pg_isready -q -t 2; then break; fi
            sleep 1
        done
        exec stdbuf -oL psql -XqAtw -v ON_ERROR_STOP=1
    ' sh "${1:-}"
}

verify_transfers() {
    local rows
    rows=$(query <<'SQL'
SELECT string_agg(id || ':' || delta, ',' ORDER BY id) FROM transfers;
SQL
)
    [[ $rows == "$1" ]] || fail "unexpected transfer history: $rows"
}

storage_identity() {
    runtime get "pvc/$writer" -o jsonpath='{.metadata.uid} {.spec.volumeName}{"\n"}'
    kubectl get "pv/$volume" -o jsonpath='{.metadata.uid} {.spec.csi.driver} {.spec.csi.volumeHandle}{"\n"}'
    runtime get "secret/$writer" -o jsonpath='{.metadata.uid}{"\n"}'
}

prepare() {
    [[ ! -e failover.state ]]
    empty_storage
    kubectl cordon "$agent"
    bash tools/m1/install.sh
    kubectl uncordon "$agent"
    GRAFT_SEED_CLASS=graft-ha bash tools/m1/seed.sh

    kubectl cordon "$server"
    uid=$(kubectl create -f examples/branch.yaml -o jsonpath='{.metadata.uid}')
    writer=graft-$uid
    runtime wait --for=create "pod/$writer" --timeout=90s
    runtime wait --for=jsonpath='{.spec.nodeName}'="$agent" "pod/$writer" --timeout=120s
    kubectl uncordon "$server"
    preview wait --for=condition=Ready databasebranch/pr-412 --timeout=300s
    volume=$(runtime get "pvc/$writer" -o jsonpath='{.spec.volumeName}')
    original=$(runtime get "pod/$writer" -o jsonpath='{.metadata.uid}')
    wait_replicas "$agent" healthy
    runtime get events --field-selector "involvedObject.name=$writer" --sort-by=.metadata.creationTimestamp \
        -o 'custom-columns=FIRST:.firstTimestamp,LAST:.lastTimestamp,COUNT:.count,KIND:.involvedObject.kind,REASON:.reason,MESSAGE:.message'
    client
    storage_identity > failover.identity
    echo "$uid $volume $original $agent_uid" > failover.state

    query <<'SQL'
CREATE TABLE transfers (id integer PRIMARY KEY, delta integer NOT NULL);
BEGIN;
SET LOCAL synchronous_commit = on;
INSERT INTO transfers VALUES (1, -100), (2, 100);
COMMIT;
SQL
    verify_transfers '1:-100,2:100'
    echo "Committed transfer on $agent before power loss"
}

recover() {
    [[ $# == 2 && $1 == --fenced && $2 == "$agent" ]] || fail "expected a fenced agent"
    kubectl wait --for=condition=Ready=Unknown "node/$agent" --timeout=150s
    [[ $(kubectl get node "$agent" -o jsonpath='{.metadata.uid}') == "$agent_uid" ]] || fail "agent identity changed"
    kubectl taint node "$agent" node.kubernetes.io/out-of-service=graft:NoExecute

    local placement deadline=$((SECONDS + 300))
    while true; do
        placement=$(runtime get "pod/$writer" --ignore-not-found -o jsonpath='{.spec.nodeName} {.metadata.uid}')
        if [[ $placement == "$server "?* && ${placement#* } != "$original" ]]; then break; fi
        (( SECONDS < deadline )) || fail "no replacement writer on $server"
        sleep 2
    done
    runtime wait --for=condition=Ready "pod/$writer" --timeout=300s
    preview wait --for=condition=Ready databasebranch/pr-412 --timeout=90s
    wait_replicas "$server" degraded
    storage_identity | diff - failover.identity
    verify_transfers '1:-100,2:100'
    query <<'SQL'
BEGIN;
SET LOCAL synchronous_commit = on;
INSERT INTO transfers VALUES (3, 75), (4, -75);
COMMIT;
SQL
    if [[ ${GRAFT_LAB_MODE:-} == partitions ]]; then verify_ledger; fi
    echo "Confirmed pre-failure transaction and committed a new transfer on $server"
}

verify() {
    kubectl wait --for=condition=Ready "node/$agent" --timeout=180s
    kubectl taint node "$agent" node.kubernetes.io/out-of-service:NoExecute-
    wait_replicas "$server" healthy
    storage_identity | diff - failover.identity
    verify_transfers '1:-100,2:100,3:75,4:-75'
    if [[ ${GRAFT_LAB_MODE:-} == partitions ]]; then verify_ledger; fi
    echo "Both transfers survived failover and replica recovery"
    preview delete pod client --timeout=30s
    preview delete databasebranch pr-412 --timeout=120s
    assert_branch_gone "$uid"
    runtime delete databasetemplate main-pg
    runtime delete volumesnapshot golden --timeout=120s
    runtime delete pvc seed --timeout=120s
    empty_storage
    echo "Longhorn failover and cleanup passed"
}

source tools/failover/probes.sh

nodes=$(kubectl get nodes -o name | sort)
[[ $nodes == "node/$agent"$'\n'"node/$server" ]] || fail "expected exactly two lab nodes"
agent_uid=$(kubectl get node "$agent" -o jsonpath='{.metadata.uid}')
[[ -n $agent_uid ]] || fail "missing agent identity"
case ${1:-} in
    prepare) prepare ;;
    recover|verify|monitor|target|wait_for_commit|observe|restored|verify_ledger)
        read -r uid volume original expected_agent_uid < failover.state
        [[ $agent_uid == "$expected_agent_uid" ]] || fail "agent identity changed"
        writer=graft-$uid
        [[ $(preview get databasebranch pr-412 -o jsonpath='{.metadata.uid}') == "$uid" ]]
        action=$1
        shift
        "$action" "$@"
        ;;
    *) exit 2 ;;
esac
