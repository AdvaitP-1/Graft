#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh

echo "Expiring a branch whose storage class cannot provision a volume"
runtime create -f - <<EOF
apiVersion: graft.dev/v1alpha1
kind: DatabaseTemplate
metadata:
  name: unavailable
spec:
  snapshotRef: golden
  snapshotUID: $(runtime get volumesnapshot golden -o jsonpath='{.metadata.uid}')
  storageClassName: missing-class
EOF
uid=$(preview create -f - -o jsonpath='{.metadata.uid}' <<'EOF'
apiVersion: graft.dev/v1alpha1
kind: DatabaseBranch
metadata:
  name: pr-412
spec:
  templateRef: unavailable
  ttl: 15s
EOF
)
name="graft-$uid"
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
