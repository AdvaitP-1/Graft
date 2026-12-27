#!/usr/bin/env bash
set -euo pipefail
source tools/m2/jobs.sh

: "${PG_IMAGE:?set PG_IMAGE to the preloaded PostgreSQL image}"
declare -A branches

request() {
    branches[$1]=$(preview create -f - -o jsonpath='{.metadata.uid}' <<EOF
apiVersion: graft.dev/v1alpha1
kind: DatabaseBranch
metadata:
  name: $1
spec:
  templateRef: masked-pg
  ttl: 15m
EOF
)
    [[ -n ${branches[$1]} ]] || fail "missing branch UID for $1"
}

check_pin() {
    local pin
    pin=$(preview get databasebranch "$1" -o jsonpath='{.status.managed} {.status.snapshotUID} {.status.phase}')
    [[ $pin == "true $2 Ready" ]] || fail "$1 lost its generation"
}

connect() {
    local name=$1 uid=${branches[$1]}
    preview wait --for=condition=Ready "databasebranch/$name" --timeout=90s
    check_pin "$name" "$2"
    preview create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: client-$name
  labels:
    graft.dev/client: $uid
spec:
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 1
  containers:
    - name: client
      image: $PG_IMAGE
      imagePullPolicy: IfNotPresent
      command: ["sleep", "900"]
      volumeMounts:
        - {name: db, mountPath: /db, readOnly: true}
  volumes:
    - name: db
      secret: {secretName: graft-$uid}
EOF
    preview wait --for=condition=Ready "pod/client-$name" --timeout=45s
}

# Return one pseudonym only when the entire data set passes validation.
fingerprint() {
    preview exec -i "client-$1" -- sh -se <<'CLIENT'
PGHOST=$(cat /db/host)
PGUSER=$(cat /db/username)
PGDATABASE=$(cat /db/database)
PGPASSWORD=$(cat /db/password)
export PGHOST PGUSER PGDATABASE PGPASSWORD PGCONNECT_TIMEOUT=3
export PGSSLMODE=verify-full PGSSLROOTCERT=/db/ca.crt PGREQUIREAUTH=scram-sha-256
# Service routing can lag the local readiness probe.
for attempt in 1 2 3 4 5; do
    if pg_isready -q -t 2; then break; fi
    sleep 1
done
exec psql -XqAtw -v ON_ERROR_STOP=1 <<'SQL'
SELECT max(name) FILTER (WHERE id = 1)
FROM customers
HAVING current_user = 'graft'
   AND (SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid())
   AND count(*) = 10000 AND count(DISTINCT name) = 10000
   AND bool_and(name ~ '^[0-9a-f]{64}$' AND note IS NULL AND region = 'redacted')
   AND EXISTS (
       SELECT FROM accounts a JOIN payments p ON (a.id, a.external_id) = (p.account_id, p.ref)
       WHERE a.id = 1 AND p.id = 1 AND a.active AND a.balance = 0 AND a.opened IS NULL
         AND a.external_id <> 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee'
         AND a.updated = '2000-01-01 00:00:00+00' AND a.details = '{}' AND a.tags = ARRAY['redacted'])
   AND (SELECT count(*) FROM preferences p
        JOIN customers c ON p.customer_id = c.id AND p.owner_name = c.name) = 1000;
SQL
CLIENT
}

revoke() {
    local name=$1
    if [[ $name == masked-a ]]; then
        system scale deployment/graft-manager --replicas=0
        system wait --for=delete pod -l app=graft-manager --timeout=60s
    fi
    job "revoke-$name" --action=revoke --uid="$2"
    assert_empty runtime get pod,service -l "graft.dev/branch-uid=${branches[$name]}"
    if [[ $name == masked-a ]]; then
        job retry-revoke --action=revoke --uid="$2"
        system scale deployment/graft-manager --replicas=2
        system rollout status deployment/graft-manager --timeout=90s
    fi
    preview wait --for=delete "databasebranch/$name" --timeout=90s
    assert_branch_gone "${branches[$name]}"
    preview delete "pod/client-$name" --timeout=20s
}

check_canary() {
    local output
    output=$("$@")
    [[ $output != *GRAFT_RAW_CANARY* ]] || fail "raw canary in $*"
}

echo "Checking first publication and masked PostgreSQL data"
request masked-a
preview wait --for=jsonpath='{.status.conditions[0].reason}'=NotPublished databasebranch/masked-a --timeout=30s
assert_branch_gone "${branches[masked-a]}"
job publish-first
first=$(head_uid)
[[ -n $first ]] || fail 'missing first generation'
connect masked-a "$first"
before=$(fingerprint masked-a)
[[ $before =~ ^[0-9a-f]{64}$ ]] || fail 'invalid masked data or broken foreign keys'

echo "Rejecting an unclassified source column"
source_sql 'ALTER TABLE public.customers ADD COLUMN unreviewed text'
fail_job reject-drift
source_sql 'ALTER TABLE public.customers DROP COLUMN unreviewed'
[[ $(head_uid) == "$first" ]] || fail 'failed import replaced the approved generation'
check_pin masked-a "$first"

echo "Rejecting a canary deliberately present in the restored files"
fail_job reject-canary --checks=graft-negative
[[ $(system logs job/reject-canary) == *'verify: worker failed'* ]] || fail 'canary test never reached verification'
[[ $(head_uid) == "$first" ]] || fail 'rejected volume became active'

interrupt_refresh() {
    local stage=$1 worker candidate deadline=$((SECONDS + 75))
    echo "Interrupting the $stage worker before publication"
    launch "interrupt-$stage" --checks=release-checks
    while true; do
        worker=$(runtime get pod -l "graft.dev/refresh-stage=$stage" -o name)
        if [[ -n $worker ]]; then break; fi
        (( SECONDS < deadline )) || fail "no $stage worker"
        sleep 0.25
    done
    runtime delete "$worker" --timeout=45s
    await_job "interrupt-$stage" Failed
    [[ $(head_uid) == "$first" ]] || fail "interrupted $stage replaced the approved generation"
    check_pin masked-a "$first"
    candidate=${worker#pod/}
    candidate=${candidate%-check}
    assert_empty runtime get pods -l graft.dev/template-uid
    assert_empty runtime get "pvc/$candidate" "pvc/$candidate-check" "volumesnapshot/$candidate" --ignore-not-found
    echo "Interrupted $stage kept the approved generation and released candidate storage"
}

interrupt_refresh build
interrupt_refresh verify

echo "Racing two verified candidates for one publication"
# Hold both restores before verification so both jobs use the same template version.
launch candidate-a --checks=release-checks
launch candidate-b --checks=release-checks
deadline=$((SECONDS + 75))
while true; do
    candidates=$(runtime get pods -l graft.dev/refresh-stage=verify -o name)
    if [[ $(grep -c '^pod/' <<<"$candidates") == 2 ]]; then break; fi
    (( SECONDS < deadline )) || fail 'expected two verification workers'
    sleep 1
done
runtime create configmap release-checks --from-literal=canary=GRAFT_RAW_CANARY
winner=
loser=
deadline=$((SECONDS + 120))
until [[ -n $winner && -n $loser ]]; do
    for candidate in candidate-a candidate-b; do
        state=$(system get "job/$candidate" -o jsonpath='{.status.conditions[?(@.status=="True")].type}')
        if [[ $state == *Complete* ]]; then winner=$candidate; fi
        if [[ $state == *Failed* ]]; then loser=$candidate; fi
    done
    (( SECONDS < deadline )) || fail 'expected one successful publication and one conflict'
    sleep 1
done
result=$(system logs "job/$loser")
[[ $result == *'graft-refresh: template publication conflict:'* ]] || fail "$loser failed without a publication conflict"
echo "$winner published and $loser backed off after a publication conflict"

echo "Checking new keys and retention of pinned generations"
second=$(head_uid)
[[ -n $second && $second != "$first" ]] || fail 'generation did not change'
request masked-b
connect masked-b "$second"
after=$(fingerprint masked-b)
[[ $after =~ ^[0-9a-f]{64}$ && $after != "$before" ]] || fail 'invalid refresh or reused masking key'
job retain-pinned --action=collect
check_pin masked-a "$first"
[[ $(fingerprint masked-a) == "$before" ]] || fail 'first branch data changed'
check_canary preview get databasebranches -o json
check_canary runtime get databasetemplate masked-pg -o json
check_canary system logs -l app=graft-manager --tail=-1
runs=$(system get jobs -o name)
while IFS= read -r run; do
    check_canary system logs "$run"
done <<<"$runs"
for ns in graft-db graft-preview graft-system; do
    check_canary kubectl -n "$ns" get events -o json
done

echo "Revoking both generations and reclaiming their storage"
revoke masked-a "$first"
check_pin masked-b "$second"
[[ $(fingerprint masked-b) == "$after" ]] || fail 'revocation disrupted a sibling'
revoke masked-b "$second"
head=$(head_uid)
[[ -z $head ]] || fail 'revoked generation still active'
job collect-all --action=collect
history=$(runtime get databasetemplate masked-pg -o jsonpath='{.status.previous[*].snapshotUID}')
[[ -z $history ]] || fail 'retired generation still referenced'
assert_empty runtime get pods,pvc,volumesnapshots -l graft.dev/template-uid
assert_empty preview get databasebranches,pods
