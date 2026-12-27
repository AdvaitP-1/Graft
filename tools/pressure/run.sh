#!/usr/bin/env bash
set -euo pipefail
cd /tmp/graft-lab
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-pressure-* && -f /var/tmp/graft-vdev ]] || exit 1
export PG_IMAGE=docker.io/library/postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579

request() {
    preview create -o jsonpath='{.metadata.uid}' -f - <<YAML
apiVersion: graft.dev/v1alpha1
kind: DatabaseBranch
metadata:
  name: $1
spec:
  templateRef: main-pg
  ttl: ${2:-10m}
YAML
}

query() {
    # shellcheck disable=SC2016 # The mounted identity stays in the database Pod.
    runtime exec -i "graft-$1" -- sh -ec '
        PGHOST=$(cat /run/graft/credentials/host)
        PGPASSWORD=$(cat /run/graft/credentials/password)
        export PGHOST PGHOSTADDR=127.0.0.1 PGPASSWORD PGCONNECT_TIMEOUT=3
        export PGSSLMODE=verify-full PGSSLROOTCERT=/run/graft/credentials/ca.crt PGREQUIREAUTH=scram-sha-256
        exec psql -XqAtw -v ON_ERROR_STOP=1 -U graft -d postgres
    '
}

measure() {
    local start ready uid
    start=$(date +%s%3N)
    uid=$(request "$1")
    preview wait --for=condition=Ready "databasebranch/$1" --timeout=180s >&2
    ready=$(date +%s%3N)
    [[ $(query "$uid" <<<"SELECT count(*) FROM customers") == 100000 ]] || fail 'incomplete fixture'
    echo "$1 Ready in $((ready-start))ms, verified query in $(( $(date +%s%3N)-start ))ms" >&2
    echo "$uid"
}

bash tools/m1/install.sh
bash tools/m1/seed.sh

# The only PostgreSQL user of this image was the now deleted seed Pod.
k3s crictl rmi "$PG_IMAGE"
if k3s crictl inspecti "$PG_IMAGE" >/dev/null 2>&1; then fail 'image still cached'; fi
cold=$(measure cold)
runtime get events --field-selector "involvedObject.name=graft-$cold,reason=Pulled" -o jsonpath='{.items[*].message}' |
    grep 'Successfully pulled image'
echo
warm=$(measure warm)
runtime get events --field-selector "involvedObject.name=graft-$warm,reason=Pulled" -o jsonpath='{.items[*].message}' |
    grep 'already present'
echo

source tools/pressure/storage.sh
test_storage "$warm" "$cold"
source tools/pressure/outage.sh
test_outage "$cold" "$warm"

preview delete databasebranch warm queued --timeout=90s
assert_empty preview get databasebranches,secrets
assert_empty runtime get pods,pvc,services,secrets,networkpolicies -l graft.dev/branch-uid
bash tools/m1/cleanup.sh
echo "Capacity recovery, API interruption and storage cleanup passed"
