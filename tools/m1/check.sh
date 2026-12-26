#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh

: "${PG_IMAGE:?set PG_IMAGE to the preloaded PostgreSQL image}"
declare -A uid volume

create_branch() {
    local name=$1 ttl=$2 start elapsed published keys
    start=$(date +%s%3N)
    uid[$name]=$(preview create -f - -o jsonpath='{.metadata.uid}' <<EOF
apiVersion: graft.dev/v1alpha1
kind: DatabaseBranch
metadata:
  name: $name
spec:
  templateRef: main-pg
  ttl: $ttl
EOF
)
    preview wait --for=condition=Ready "databasebranch/$name" --timeout=60s
    elapsed=$(( $(date +%s%3N) - start ))
    echo "$name reached Ready in ${elapsed}ms"
    (( elapsed > 0 && elapsed < 10000 )) || fail "$name missed the 10 second warm start target"

    local resource="graft-${uid[$name]}"
    published=$(preview get databasebranch "$name" -o jsonpath='{.status.secretName} {.status.endpoint}')
    [[ "$published" == "$resource $resource.graft-db.svc" ]] || fail "unexpected connection details for $name"
    # shellcheck disable=SC2016 # Go template variables are evaluated by kubectl.
    keys=$(preview get secret "$resource" -o go-template='{{range $key, $value := .data}}{{$key}} {{end}}')
    [[ $keys == 'ca.crt database host password port username ' ]] || fail "unexpected client Secret keys: $keys"
    volume[$name]=$(runtime get pvc "$resource" -o jsonpath='{.spec.volumeName}')
    [[ ${volume[$name]} == pvc-* ]] || fail "$name has no bound volume"
    zfs list -H "graft/${volume[$name]}"
}

create_client() {
    local name=$1 peer=$2
    preview create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: client-$name
  labels:
    graft.dev/client: ${uid[$name]}
spec:
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 1
  containers:
    - name: client
      image: $PG_IMAGE
      imagePullPolicy: IfNotPresent
      command: ["sleep", "300"]
      volumeMounts:
        - {name: own, mountPath: /own, readOnly: true}
        - {name: peer, mountPath: /peer, readOnly: true}
  volumes:
    - name: own
      secret: {secretName: graft-${uid[$name]}}
    - name: peer
      secret: {secretName: graft-${uid[$peer]}}
EOF
}

# Vary the transport, password or destination independently.
query() {
    local client=$1 sql=$2 target=${3:-own} password=${4:-own} ssl=${5:-verify-full} user=${6:-}
    preview exec -i "client-$client" -- sh -se -- "$target" "$password" "$sql" "$ssl" "$user" <<'EOF'
PGHOST=$(cat "/$1/host")
PGPORT=$(cat "/$1/port")
PGUSER=${5:-$(cat "/$1/username")}
PGDATABASE=$(cat "/$1/database")
PGPASSWORD=$(cat "/$2/password")
export PGHOST PGPORT PGUSER PGDATABASE PGPASSWORD PGCONNECT_TIMEOUT=3
export PGSSLMODE="$4" PGSSLROOTCERT="/$1/ca.crt" PGREQUIREAUTH=scram-sha-256
exec psql -XqAtw -v ON_ERROR_STOP=1 -c "$3"
EOF
}

wait_for_client() {
    local response deadline=$((SECONDS + 15))
    until response=$(query "$1" 'SELECT 1' 2>&1); do
        (( SECONDS < deadline )) || fail "$1 service did not respond: $response"
        sleep 1
    done
    [[ $response == 1 ]] || fail "unexpected probe result for $1"
}

verify_fixture() {
    local result
    result=$(query "$1" "SELECT current_user = 'graft'
        AND (SELECT count(*) FROM preferences) = 1000
        AND count(*) = 100000
        AND bool_and(name = 'customer-' || id)
        FROM customers")
    [[ $result == t ]] || fail "fixture mismatch on $1"
}

verify_denials() {
    local error
    if error=$(query demo-a 'SELECT 1' own own disable 2>&1); then
        fail 'accepted plaintext PostgreSQL'
    fi
    [[ $error == *'no encryption'* ]] || fail "unexpected plaintext rejection: $error"
    if error=$(query demo-a 'SELECT 1' own own verify-full postgres 2>&1); then
        fail 'accepted the inherited administrator role'
    fi
    [[ $error == *'no pg_hba.conf entry'* ]] || fail "unexpected administrator rejection: $error"
    if error=$(query demo-a 'SELECT 1' own peer 2>&1); then
        fail 'accepted a sibling password'
    fi
    [[ $error == *'password authentication failed'* ]] || fail "unexpected password rejection: $error"
    if error=$(query demo-a 'SELECT 1' peer peer 2>&1); then
        fail 'a client reached its sibling despite NetworkPolicy'
    fi
    grep -Eiq 'timeout expired|connection timed out|no route to host|connection refused|operation not permitted' <<<"$error" ||
        fail "expected a transport rejection, got: $error"
    verify_fixture demo-b
}

verify_cleanup() {
    local name=$1 pv=${volume[$1]} remaining datasets
    preview wait --for=delete "databasebranch/$name" --timeout=90s
    assert_branch_gone "${uid[$name]}"

    local deadline=$((SECONDS + 60))
    while true; do
        remaining=$(kubectl -n openebs get "pv/$pv" "zfsvolume/$pv" --ignore-not-found -o name)
        datasets=$(zfs list -H -o name -r graft)
        if [[ -z $remaining ]] && ! grep -Fxq "graft/$pv" <<<"$datasets"; then break; fi
        (( SECONDS < deadline )) || fail "$pv was not reclaimed"
        sleep 1
    done
    echo "Verified cleanup of $name and $pv"
}

create_branch demo-a 5m
sibling_ttl=75
earliest_expiry=$((SECONDS + sibling_ttl - 1))
create_branch demo-b "${sibling_ttl}s"
[[ ${volume[demo-a]} != "${volume[demo-b]}" ]] || fail 'branches share a writable volume'
create_client demo-a demo-b
create_client demo-b demo-a
preview wait --for=condition=Ready pod/client-demo-a pod/client-demo-b --timeout=30s
wait_for_client demo-a
wait_for_client demo-b
verify_fixture demo-a
verify_fixture demo-b
verify_denials

changed=$(query demo-a "DROP TABLE preferences;
    UPDATE customers SET name = 'm1-changed' WHERE id = 1;
    SELECT to_regclass('public.preferences') IS NULL AND name = 'm1-changed' FROM customers WHERE id = 1")
[[ $changed == t ]] || fail 'the destructive migration was not applied'
verify_fixture demo-b

echo "Restarting PostgreSQL after the destructive migration"
writer="pod/graft-${uid[demo-a]}"
# Replay the boundary between the bootstrap SQL commit and the ready marker rename.
# shellcheck disable=SC2016 # PGDATA belongs to the database container.
runtime exec "$writer" -- sh -ec 'cd "$PGDATA" && mv .graft-ready .graft-pending && kill -INT 1'
runtime wait --for=jsonpath='{.status.containerStatuses[0].restartCount}'=1 "$writer" --timeout=30s
runtime wait --for=condition=Ready "$writer" --timeout=30s
wait_for_client demo-a
persisted=$(query demo-a "SELECT to_regclass('public.preferences') IS NULL AND name = 'm1-changed' FROM customers WHERE id = 1")
[[ $persisted == t ]] || fail 'migration lost after restart'
preview delete pod client-demo-a client-demo-b --timeout=15s

preview delete databasebranch demo-a --wait=false
verify_cleanup demo-a
echo 'Waiting for the controller to expire demo-b'
verify_cleanup demo-b
(( SECONDS >= earliest_expiry )) || fail 'demo-b was deleted before TTL expiry'
