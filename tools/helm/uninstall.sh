#!/usr/bin/env bash
set -euo pipefail

team=${1:-}
[[ $# == 1 && $team =~ ^[a-z][a-z0-9]{0,23}$ ]] || {
    echo 'Usage: bash tools/helm/uninstall.sh TEAM' >&2
    exit 2
}

system=graft-$team-system
preview=graft-$team-preview
runtime=graft-$team-db
context=$(kubectl config current-context)
cluster() { kubectl --context "$context" "$@"; }

require_empty() {
    local resources
    resources=$(cluster "$@" -o name)
    if [[ -n $resources ]]; then
        echo "Drain $team before uninstalling. Remaining resources:" >&2
        echo "$resources" >&2
        exit 1
    fi
}

owner=$(cluster -n "$system" get deployment graft-manager -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}')
[[ $owner == "$team" ]] || { echo "Expected Helm release $team in $system" >&2; exit 1; }
require_empty -n "$preview" get databasebranches
require_empty -n "$preview" get secrets -l graft.dev/branch-uid
require_empty -n "$runtime" get pods,pvc,services,secrets,networkpolicies -l graft.dev/branch-uid

cluster -n "$preview" delete rolebinding graft-requester --ignore-not-found --timeout=30s
require_empty -n "$preview" get databasebranches

# The running manager releases the finalizer only after the last branch is gone.
cluster -n "$preview" delete rolebinding graft-manager-cleanup --ignore-not-found --timeout=120s
helm uninstall "$team" --kube-context "$context" --namespace "$system" --wait --timeout 3m
