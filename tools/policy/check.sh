#!/usr/bin/env bash
set -euo pipefail

before=false
if [[ ${1:-} == --before-enable ]]; then
    before=true
    shift
fi
team=${1:-}
template=${2:-main-pg}
ttl=${3:-2h}
if [[ $# -gt 3 || ! $team =~ ^[a-z][a-z0-9]{0,23}$ || ! $template =~ ^[a-z0-9.-]+$ || ! $ttl =~ ^[1-9][0-9]{0,4}[smh]$ ]]; then
    echo "Usage: bash tools/policy/check.sh [--before-enable] TEAM [TEMPLATE [MAX_TTL]]" >&2
    exit 2
fi

seconds=${ttl%?}
case $ttl in
    *h) seconds=$((seconds * 3600)) ;;
    *m) seconds=$((seconds * 60)) ;;
esac
(( seconds >= 10 && seconds <= 86400 )) || { echo "Expected a maximum TTL between 10s and 24h" >&2; exit 2; }

context=$(kubectl config current-context)
cluster() { kubectl --context "$context" "$@"; }

namespace=graft-$team-preview
requester=system:serviceaccount:$namespace:graft-requester
as_user=

probe() {
    cluster --request-timeout=10s --as="$as_user" -n "$namespace" create --dry-run=server -f - -o name <<EOF_REQUEST
apiVersion: graft.dev/v1alpha1
kind: DatabaseBranch
metadata:
  generateName: policy-check-
  annotations:
    graft.dev/request-id: policy-check
  ${3:-}
spec:
  templateRef: "$1"
  ttl: "$2"
EOF_REQUEST
}

expect_denial() {
    local expected=$1 response
    shift
    if response=$(probe "$@" 2>&1); then
        echo "Unexpected admission. Expected '$expected'" >&2
        exit 1
    fi
    if [[ $response != *"$expected"* ]]; then
        echo "Expected '$expected', received '$response'" >&2
        exit 1
    fi
}

wait_for_usage() {
    local ns=$1 quota=$2 timeout=$3 resource=$4 started=$SECONDS
    if ! cluster -n "$ns" wait --timeout="$timeout" "quota/$quota" --for="jsonpath={.status.used.$resource}"; then
        echo "Quota $ns/$quota is unavailable after $((SECONDS - started))s. Keep requester access disabled." >&2
        cluster -n "$ns" describe "quota/$quota" >&2
        exit 1
    fi
    echo "Quota $ns/$quota reported usage after $((SECONDS - started))s"
}

wait_for_usage "$namespace" branch-limit 6m 'count/databasebranches\.graft\.dev'
wait_for_usage "graft-$team-db" runtime-budget 90s 'requests\.storage'

# Admission plugins observe a new policy asynchronously.
deadline=$((SECONDS + 20))
while probe "$template" "$ttl" >/dev/null 2>&1; do
    (( SECONDS < deadline )) || { echo "Team policy did not become active" >&2; exit 1; }
    sleep 1
done
expect_denial 'Only the team requester may create branches' "$template" "$ttl"
if "$before"; then
    if result=$(cluster auth can-i --as="$requester" -n "$namespace" create databasebranches.graft.dev) || [[ $result != no ]]; then
        echo "Could not confirm requester access is disabled" >&2
        exit 1
    fi
    echo "Team $team admission is active and requester access is disabled"
    exit 0
fi

as_user=$requester
probe "$template" "$ttl"
expect_denial 'Template is not approved for this team' "unapproved-$RANDOM-$RANDOM" "$ttl"
if (( seconds < 86400 )); then
    expect_denial 'Branch TTL exceeds the team maximum' "$template" "$((seconds + 1))s"
fi
blocked='Branch requests cannot set finalizers or owner references'
expect_denial "$blocked" "$template" "$ttl" 'finalizers: ["example.org/hold"]'
expect_denial "$blocked" "$template" "$ttl" 'ownerReferences: [{apiVersion: v1, kind: Pod, name: probe, uid: probe}]'
echo "Team $team admission checks passed"
