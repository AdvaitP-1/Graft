#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh
class=$1
[[ $class == graft-zfs || $class == graft-ha ]] || exit 1

runtime create -f - <<EOF_SNAPSHOT
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: golden
spec:
  volumeSnapshotClassName: $class
  source:
    persistentVolumeClaimName: seed
EOF_SNAPSHOT
runtime wait --for=jsonpath='{.status.readyToUse}'=true volumesnapshot/golden --timeout=180s
restore_size=$(runtime get volumesnapshot golden -o jsonpath='{.status.restoreSize}')
[[ -n $restore_size && $restore_size != 0 ]] || fail "$class snapshot has no restore size"
runtime create -f - <<EOF_TEMPLATE
apiVersion: graft.dev/v1alpha1
kind: DatabaseTemplate
metadata:
  name: main-pg
spec:
  snapshotRef: golden
  snapshotUID: $(runtime get volumesnapshot/golden -o jsonpath='{.metadata.uid}')
  storageClassName: $class
  engine: postgres
EOF_TEMPLATE
