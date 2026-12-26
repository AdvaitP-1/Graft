#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh
restart_manager() {
    system scale deployment/graft-manager --replicas=0
    system wait --for=delete pod -l app=graft-manager --timeout=45s
    system scale deployment/graft-manager --replicas=1
    system rollout status deployment/graft-manager --timeout=45s
}

identity=system:serviceaccount:graft-system:graft-manager
for ns in graft-preview graft-db kube-system; do
    [[ $(kubectl auth can-i list secrets --as="$identity" -n "$ns") == no ]]
done
[[ $(kubectl auth can-i get secrets --as="$identity" -n kube-system) == no ]]

echo "Restarting the manager after PVC creation"
uid=$(kubectl create -f examples/branch.yaml -o jsonpath='{.metadata.uid}')
name="graft-$uid"
runtime wait --for=create "pvc/$name" --timeout=30s
claim=$(runtime get "pvc/$name" -o jsonpath='{.metadata.uid}')
[[ -n $claim ]]
restart_manager
preview wait --for=condition=Ready databasebranch/pr-412 --timeout=45s
[[ $(runtime get "pvc/$name" -o jsonpath='{.metadata.uid}') == "$claim" ]]
[[ $(preview get databasebranch/pr-412 -o jsonpath='{.spec.ttl}') == 2h ]]

echo "Restarting the manager during finalization"
hold=demo.graft.dev/hold
runtime patch "pod/$name" --type=strategic -p "{\"metadata\":{\"finalizers\":[\"$hold\"]}}"
preview delete databasebranch/pr-412 --wait=false
runtime wait --for=jsonpath='{.metadata.deletionTimestamp}' "pod/$name" --timeout=30s
restart_manager
[[ $(runtime get "pvc/$name" -o jsonpath='{.metadata.uid}') == "$claim" ]]
runtime patch "pod/$name" --type=strategic -p "{\"metadata\":{\"\$deleteFromPrimitiveList/finalizers\":[\"$hold\"]}}"
preview wait --for=delete databasebranch/pr-412 --timeout=60s
assert_branch_gone "$uid"
