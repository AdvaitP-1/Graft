#!/usr/bin/env bash
set -euo pipefail

context=$(kubectl config current-context)
cluster() { kubectl --context "$context" "$@"; }

cluster apply -f config/crd/bases
cluster wait --for=condition=Established --timeout=60s \
    crd/databasebranches.graft.dev crd/databasetemplates.graft.dev

# Give quota discovery one 30s cycle plus a margin before creating the first quota.
established=$(cluster get crd/databasebranches.graft.dev \
    -o jsonpath='{.status.conditions[?(@.type=="Established")].lastTransitionTime}')
if [[ -z $established ]]; then
    echo "Missing DatabaseBranch establishment time" >&2
    exit 1
fi
started=$(date -u -d "$established" +%s 2>/dev/null || date -u -j -f '%Y-%m-%dT%H:%M:%SZ' "$established" +%s)
now=$(date -u +%s)
age=$((now - started))
if (( age < 35 )); then
    delay=$((35 - (age > 0 ? age : 0)))
    echo "Allowing ${delay}s for DatabaseBranch quota discovery in $context"
    sleep "$delay"
fi
