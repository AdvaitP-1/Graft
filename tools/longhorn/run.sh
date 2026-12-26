#!/usr/bin/env bash
set -euo pipefail
cd /tmp/graft-lab
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-longhorn-* ]] || exit 1

bash tools/longhorn/install.sh
bash tools/group-restore/check.sh --longhorn --live

deadline=$((SECONDS + 120))
while true; do
    remaining=$(kubectl get pv,volumesnapshotcontents,volumegroupsnapshotcontents -o name)
    backend=$(kubectl -n longhorn-system get volumes.longhorn.io,snapshots.longhorn.io,snapshotgroups.longhorn.io -o name)
    if [[ -z $remaining && -z $backend ]]; then break; fi
    (( SECONDS < deadline )) || fail "Longhorn resources remain: $remaining $backend"
    sleep 2
done
echo "Longhorn group restore and cleanup passed"
