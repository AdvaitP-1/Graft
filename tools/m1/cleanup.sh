#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh

kubectl -n graft-db delete databasetemplate main-pg
kubectl -n graft-db delete volumesnapshot golden --timeout=60s
kubectl -n openebs wait --for=delete zfssnapshots --all --timeout=60s
kubectl -n graft-db delete pvc seed --timeout=60s
deadline=$((SECONDS + 60))
while true; do
    remaining=$(kubectl get pv,volumesnapshotcontents,zfsvolumes,zfssnapshots -A -o name)
    inventory=$(zfs list -H -t all -o name -r graft)
    if [[ -z $remaining && $inventory == graft ]]; then break; fi
    (( SECONDS < deadline )) || { echo "Storage is still allocated: $inventory $remaining" >&2; exit 1; }
    sleep 1
done
