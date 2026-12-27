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

query() {
    client exec -i migration -- sh -se -- "$team" "$1" <<'SQL'
PGHOST=$(cat /db/host)
PGUSER=$(cat /db/username)
PGDATABASE=$(cat /db/database)
PGPASSWORD=$(cat /db/password)
export PGHOST PGUSER PGDATABASE PGPASSWORD PGCONNECT_TIMEOUT=3
export PGSSLMODE=verify-full PGSSLROOTCERT=/db/ca.crt PGREQUIREAUTH=scram-sha-256
exec psql -XqAtw -v ON_ERROR_STOP=1 -v team="$1" <<EOS
$2
EOS
SQL
}

deadline=$((SECONDS + 30))
until query 'SELECT 1' >/dev/null 2>&1; do
    (( SECONDS < deadline )) || fail "$team migration client cannot reach its database"
    sleep 1
done
if [[ $mode == migrate ]]; then
    query "CREATE TABLE migration AS SELECT id, :'team'::text AS owner FROM customers;
           CREATE UNIQUE INDEX migration_id ON migration (id);"
fi
[[ $(query "SELECT count(*) FROM migration WHERE owner = :'team'") == 100000 ]] || fail "unexpected migration result"

if [[ $mode == verify ]]; then
    client delete pod migration --timeout=30s
    echo "$team kept its own migration and data"
    exit
fi

# A copied client label must not grant access across the namespace boundary.
other_uid=$(kubectl -n "graft-$peer-preview" get databasebranch pr-412 -o jsonpath='{.metadata.uid}')
address=$(kubectl -n "graft-$peer-db" get service "graft-$other_uid" -o jsonpath='{.spec.clusterIP}')
[[ -n $address && $address != None ]] || fail 'missing peer Service'
# shellcheck disable=SC2016 # The remote shell reads the peer address.
client run foreign --image="$PG_IMAGE" --image-pull-policy=IfNotPresent --restart=Never \
    --labels="graft.dev/client=$other_uid" --command -- sh -ec \
    'rc=0; pg_isready -h "$1" -t 4 || rc=$?; test "$rc" = 2' sh "$address"
client wait --for=jsonpath='{.status.phase}'=Succeeded pod/foreign --timeout=30s
client delete pod foreign migration --timeout=30s
echo "$team migration, authenticated readback and cross-team denial passed"
