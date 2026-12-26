#!/usr/bin/env bash
set -euo pipefail
cd /tmp/graft-lab
source tools/m1/guest.sh
export PG_IMAGE=docker.io/library/postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579

diagnose() {
    kubectl get databasebranches,pods,pvc -A
    kubectl -n graft-system logs deploy/graft-manager --tail=12
    kubectl -n graft-db get events --sort-by='.metadata.creationTimestamp' | tail -15
    zfs list -t all
}
trap 'diagnose >&2' ERR
bash tools/m1/install.sh
bash tools/m1/seed.sh
bash tools/m1/check.sh
bash tools/m1/recovery.sh
bash tools/m1/restore.sh

assert_empty preview get databasebranches,secrets
assert_empty runtime get pods,pvc,services,secrets,networkpolicies -l graft.dev/branch-uid
kubectl delete namespace graft-preview --timeout=60s

bash tools/m1/cleanup.sh
echo "M1 passed. No branch or template volumes remain."
