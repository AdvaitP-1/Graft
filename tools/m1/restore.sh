#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh

create_restore() {
    local template=$1 class=$2 ttl=$3
    runtime create -f - <<EOF
apiVersion: graft.dev/v1alpha1
kind: DatabaseTemplate
metadata:
  name: $template
spec:
  snapshotRef: golden
  snapshotUID: $(runtime get volumesnapshot golden -o jsonpath='{.metadata.uid}')
  storageClassName: $class
EOF
    uid=$(preview create -f - -o jsonpath='{.metadata.uid}' <<EOF
apiVersion: graft.dev/v1alpha1
kind: DatabaseBranch
metadata:
  name: pr-412
spec:
  templateRef: $template
  ttl: $ttl
EOF
)
    name="graft-$uid"
}

echo "Restoring a volume that requires a scheduled consumer"
kubectl create -f - <<'EOF'
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: graft-consumer
provisioner: zfs.csi.openebs.io
volumeBindingMode: WaitForFirstConsumer
parameters:
  poolname: graft
  fstype: zfs
EOF
create_restore delayed graft-consumer 2m
preview wait --for=condition=Ready databasebranch/pr-412 --timeout=60s
runtime wait --for=jsonpath='{.status.phase}'=Bound "pvc/$name" --timeout=10s
preview delete databasebranch pr-412 --timeout=60s
assert_branch_gone "$uid"
runtime delete databasetemplate delayed
kubectl delete storageclass graft-consumer

echo "Expiring a branch whose storage class cannot provision a volume"
create_restore unavailable missing-class 15s
runtime wait --for=create "pvc/$name" --timeout=10s
runtime wait --for=jsonpath='{.status.phase}'=Pending "pvc/$name" --timeout=10s
preview wait --for=jsonpath='{.status.phase}'=Provisioning databasebranch/pr-412 --timeout=10s
assert_empty preview get "secret/$name" --ignore-not-found
preview wait --for=delete databasebranch/pr-412 --timeout=45s
assert_branch_gone "$uid"
runtime delete databasetemplate unavailable

echo "Reusing the same branch name across three fresh restores"
for attempt in 1 2 3; do
    next=$(kubectl create -f examples/branch.yaml -o jsonpath='{.metadata.uid}')
    [[ -n $next && $next != "$uid" ]]
    uid=$next
    preview wait --for=condition=Ready databasebranch/pr-412 --timeout=45s
    [[ $(preview get databasebranch pr-412 -o jsonpath='{.status.secretName}') == "graft-$uid" ]]
    preview delete databasebranch pr-412 --timeout=60s
    assert_branch_gone "$uid"
    echo "Restore $attempt cleaned up"
done
