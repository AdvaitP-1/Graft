#!/usr/bin/env bash
set -euo pipefail
cd /tmp/graft-lab
source tools/m1/guest.sh
export PG_IMAGE=docker.io/library/postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579

diagnose() {
    kubectl get pods,jobs,pvc,volumesnapshots,databasebranches -A
    runtime get events --sort-by=.metadata.creationTimestamp | tail -15
    zfs list -t all
}
trap 'diagnose >&2' ERR

bash tools/m1/install.sh
bash tools/m1/image.sh graft-refresh graft-refresh m2
bash tools/m1/image.sh graft-import graft-import m2
kubectl apply -f config/refresh
system patch cronjob graft-refresh --type=merge -p '{"spec":{"suspend":true}}'
bash tools/m2/fixture.sh
bash tools/m2/check.sh
runtime delete databasetemplate masked-pg
runtime delete secret graft-source
kubectl delete namespace graft-ingest --timeout=90s
deadline=$((SECONDS + 90))
while true; do
    remaining=$(kubectl get pv,volumesnapshotcontents,zfsvolumes,zfssnapshots -A -o name)
    inventory=$(zfs list -H -t all -o name -r graft)
    if [[ -z $remaining && $inventory == graft ]]; then break; fi
    (( SECONDS < deadline )) || fail "unreleased storage: $inventory $remaining"
    sleep 1
done
echo 'M2 passed. All branch and generation storage reclaimed.'
