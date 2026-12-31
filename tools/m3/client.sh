#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-m3-* && $PWD == /tmp/graft-lab ]] || exit 1
: "${PG_IMAGE:?}"

team=$1
uid=$2
peer=$3
mode=$4
preview_ns=graft-$team-preview
client() { kubectl -n "$preview_ns" "$@"; }

check_isolation() {
    local other_uid address
    other_uid=$(kubectl -n "graft-$peer-preview" get databasebranch pr-412 -o jsonpath='{.metadata.uid}')
    address=$(kubectl -n "graft-$peer-db" get service "graft-$other_uid" -o jsonpath='{.spec.clusterIP}')
    [[ -n $address && $address != None ]] || fail 'missing peer Service'
    # shellcheck disable=SC2016 # The remote shell reads the peer address.
    client run foreign --image="$PG_IMAGE" --image-pull-policy=IfNotPresent --restart=Never \
        --labels="graft.dev/client=$other_uid" --command -- sh -ec \
        'for delay in 0 1 2; do
            sleep "$delay"
            rc=0
            pg_isready -h "$1" -t 4 || rc=$?
            test "$rc" = 2
        done' sh "$address"
    client wait --for=jsonpath='{.status.phase}'=Succeeded pod/foreign --timeout=30s
    client delete pod foreign --timeout=30s
    echo "$team cross-team denial passed"
}

case "$mode" in
    deny) check_isolation; exit 0 ;;
    migrate|independent|verify) ;;
    *) fail "unexpected client mode" ;;
esac

client create -f - <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: migration
  labels:
    graft.dev/client: $uid
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  automountServiceAccountToken: false
  containers:
    - name: client
      image: $PG_IMAGE
      imagePullPolicy: IfNotPresent
      command: ["sleep", "600"]
      volumeMounts:
        - {name: credentials, mountPath: /db, readOnly: true}
  volumes:
    - name: credentials
      secret: {secretName: graft-$uid}
YAML
client wait --for=condition=Ready pod/migration --timeout=60s

credentials() {
    cat <<'SQL'
PGHOST=$(cat /db/host)
PGUSER=$(cat /db/username)
PGDATABASE=$(cat /db/database)
PGPASSWORD=$(cat /db/password)
export PGHOST PGUSER PGDATABASE PGPASSWORD PGCONNECT_TIMEOUT=3
export PGSSLMODE=verify-full PGSSLROOTCERT=/db/ca.crt PGREQUIREAUTH=scram-sha-256
SQL
}

query() {
    {
        credentials
        cat <<'SQL'
exec psql -XqAtw -v ON_ERROR_STOP=1 -v team="$1" <<EOS
$2
EOS
SQL
    } | client exec -i migration -- sh -se -- "$team" "$1"
}

{
    credentials
    cat tools/connectivity/read.sh
    cat <<'SQL'
read_when_ready 'SELECT 1'
test "$result" = 1
echo "authenticated_ms=$authenticated"
echo "connection_attempts=$attempt"
SQL
} | client exec -i migration -- sh -se
if [[ $mode != verify ]]; then
    query "CREATE TABLE migration AS SELECT id, :'team'::text AS owner FROM customers;
           CREATE UNIQUE INDEX migration_id ON migration (id);"
fi
[[ $(query "SELECT count(*) FROM migration WHERE owner = :'team'") == 100000 ]] || fail "unexpected migration result"

client delete pod migration --timeout=30s
echo "$team verified its own migration and data"
if [[ $mode == migrate ]]; then
    check_isolation
fi
