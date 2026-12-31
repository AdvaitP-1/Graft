#!/usr/bin/env bash
set -euo pipefail
cd /tmp/graft-lab
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-m3-* && -f /var/tmp/graft-vdev ]] || exit 1

bash tools/m1/image.sh manager graft-manager m3
bash tools/helm/crds.sh

denied() {
    local verdict
    verdict=$(kubectl auth can-i --as="$1" "${@:2}") && fail "unexpected permission: $*"
    [[ $verdict == no ]] || fail "could not check permission: $*"
}

install_team() {
    local team=$1 other=$2 system="graft-$1-system" preview="graft-$1-preview" runtime="graft-$1-db"
    local manager=system:serviceaccount:$system:graft-manager
    local requester=system:serviceaccount:$preview:graft-requester

    helm install "$team" charts/graft -n "$system" --create-namespace --set "team=$team" --wait
    bash tools/policy/check.sh --before-enable "$team"
    GRAFT_RUNTIME_NAMESPACE=$runtime bash tools/m1/seed.sh
    helm upgrade "$team" charts/graft -n "$system" --reuse-values --set requesterEnabled=true --wait
    kubectl -n "$system" get deployment graft-manager -o jsonpath='{.spec.template.spec.containers[0].args[*]}' |
        grep -Fw -- '--immediate-storage-class=graft-zfs' >/dev/null || fail "missing immediate binding configuration"
    kubectl auth can-i --as="$manager" watch persistentvolumeclaims -n "$runtime" --quiet
    denied "$manager" list persistentvolumeclaims -n "graft-$other-db"
    denied "$manager" watch persistentvolumeclaims -n "$preview"
    bash tools/policy/check.sh "$team"
    bash tools/m3/budgets.sh "$team"

    denied "$requester" create pods -n "$preview"
    denied "$requester" get secrets -n "$preview"
    denied "$requester" patch databasebranches --subresource=status -n "$preview"
    denied "$requester" get databasetemplates -n "$runtime"
    denied "$requester" get databasetemplates -n "graft-$other-db"
    denied "$requester" get secrets -n "graft-$other-preview"
    denied "$requester" create databasebranches -n "graft-$other-preview"
    denied "$manager" list secrets --all-namespaces
    denied "$manager" get secrets -n "graft-$other-db"
    denied "$manager" get secrets -n "graft-$other-preview"
}

install_team alpha beta
install_team beta alpha
echo "Both teams installed and verified after ${SECONDS}s"
if [[ ${GRAFT_SOAK_SECONDS:-0} == 0 ]]; then
    python3 -B tools/m3/lifecycle.py
    python3 -B tools/m3/events.py
    python3 -B tools/reliability/run.py
else
    python3 -B tools/endurance/run.py
fi

for team in alpha beta; do
    ns=graft-$team-db
    assert_empty kubectl -n "$ns" get pods,pvc,service,secret,networkpolicy -l graft.dev/branch-uid
    assert_empty kubectl -n "graft-$team-preview" get databasebranches,secrets,pods
    bash tools/m3/rotate.sh "$team" --remove
    bash tools/helm/uninstall.sh "$team"
    assert_empty kubectl -n "graft-$team-preview" get rolebinding,role,resourcequota
    assert_empty kubectl -n "$ns" get rolebinding,role,networkpolicy,resourcequota,limitrange
    assert_empty kubectl get "clusterrole/graft-$team-preview-manager" --ignore-not-found
    for resource in validatingadmissionpolicy validatingadmissionpolicybinding; do
        assert_empty kubectl get "$resource/graft-$team-branches" "$resource/graft-$team-templates" --ignore-not-found
    done
done

deadline=$((SECONDS + 90))
while true; do
    resources=$(kubectl get pv,volumesnapshotcontents,zfsvolumes,zfssnapshots -A -o name)
    datasets=$(zfs list -H -t all -o name -r graft)
    if [[ -z $resources && $datasets == graft ]]; then break; fi
    (( SECONDS < deadline )) || fail "storage still allocated: $resources $datasets"
    sleep 1
done
echo "Team isolation, migration and cleanup passed"
