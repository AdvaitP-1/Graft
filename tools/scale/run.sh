#!/usr/bin/env bash
set -euo pipefail
cd /tmp/graft-lab
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-scale-* ]] || exit 1
export PG_IMAGE=docker.io/library/postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579

requester=system:serviceaccount:graft-preview:graft-requester
denied() {
    local verdict
    verdict=$(kubectl auth can-i --as="$1" -n "$2" "${@:3}") && fail "unexpected access: $*"
    [[ $verdict == no ]] || fail "could not check access: $*"
}

wait_quota() {
    local deadline=$((SECONDS + 120)) used
    while true; do
        used=$(preview get quota branch-limit -o jsonpath='{.status.used.count/databasebranches\.graft\.dev}')
        [[ $used == "$1" ]] && return
        (( SECONDS < deadline )) || fail "expected $1 used slots, saw $used"
        sleep 1
    done
}

bash tools/m1/install.sh
bash tools/m1/seed.sh
kubectl apply -f config/tenancy/access.yaml
bash config/tenancy/render.sh beta | kubectl apply -f -
kubectl -n graft-beta-system rollout status deployment/graft-manager --timeout=90s
denied "$requester" graft-preview get secrets
denied "$requester" graft-preview create pods
denied "$requester" graft-preview patch databasebranches --subresource=status
denied "$requester" graft-db create databasetemplates
denied "$requester" graft-beta-preview create databasebranches
denied system:serviceaccount:graft-system:graft-manager graft-beta-db get secrets
denied system:serviceaccount:graft-beta-system:graft-manager graft-preview get secrets
denied system:serviceaccount:graft-beta-system:graft-manager graft-db create pods

wait_quota 0
./scale
wait_quota 10
bash tools/scale/verify.sh
first=$(preview get databasebranches -o jsonpath='{.items[0].metadata.name}')
preview delete databasebranch "$first" --timeout=90s
wait_quota 9
kubectl create --as="$requester" -f examples/branch.yaml
preview wait --for=condition=Ready databasebranch/pr-412 --timeout=90s
wait_quota 10
preview delete databasebranches --all --timeout=180s
wait_quota 0
assert_empty preview get secrets
assert_empty runtime get pods,pvc,services,secrets,networkpolicies -l graft.dev/branch-uid
bash tools/m1/cleanup.sh
echo "Scale, quota reuse, namespace isolation and cleanup passed"
