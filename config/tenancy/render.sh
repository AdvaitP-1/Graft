#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
team=${1:-}
[[ $# == 1 && $team =~ ^[a-z][a-z0-9]{0,23}$ ]] || {
    echo 'Expected a team name of up to 24 lowercase letters and digits, starting with a letter' >&2
    exit 1
}
{
    kubectl kustomize config/manager
    echo '---'
    cat config/tenancy/access.yaml
} | sed -E "s/graft-(preview|system|db)/graft-$team-\1/g"
