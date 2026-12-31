#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-m3-* && $PWD == /tmp/graft-lab && -f /var/tmp/graft-vdev ]] || exit 1
[[ ${1:-} == alpha || ${1:-} == beta ]] || exit 1
[[ $# == 1 || ( $# == 2 && $2 == --remove ) ]] || exit 1

export GRAFT_RUNTIME_NAMESPACE=graft-$1-db
assert_empty kubectl -n "graft-$1-preview" get databasebranches
assert_empty runtime get pods,pvc -l graft.dev/branch-uid

snapshot=$(runtime get volumesnapshot/golden -o jsonpath='{.metadata.uid}')
volume=$(runtime get pvc/seed -o jsonpath='{.spec.volumeName}')
[[ -n $volume && -n $snapshot ]] || fail "missing fixture identity"
runtime delete databasetemplate main-pg --timeout=90s
runtime delete volumesnapshot golden --timeout=90s
kubectl -n openebs wait --for=delete "zfssnapshot/snapshot-$snapshot" --timeout=90s
if [[ $# == 1 ]]; then
    bash tools/m1/snapshot.sh graft-zfs
else
    runtime delete pvc seed --timeout=90s
    kubectl -n openebs wait --for=delete "zfsvolume/$volume" --timeout=90s
fi
