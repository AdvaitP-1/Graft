#!/usr/bin/env bash
[[ $(hostname) == lima-graft-m0-* ]] || exit 1
PG_IMAGE=$(<internal/postgres/image.txt)
export PG_IMAGE
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml

preview() { kubectl -n graft-preview "$@"; }
runtime() { kubectl -n "${GRAFT_RUNTIME_NAMESPACE:-graft-db}" "$@"; }
system() { kubectl -n graft-system "$@"; }
fail() { echo "M1 check failed: $*" >&2; exit 1; }

assert_empty() {
    local found
    found=$("$@" -o name)
    [[ -z $found ]] || fail "unexpected resources: $found"
}

assert_branch_gone() {
    assert_empty runtime get pod,pvc,service,secret,networkpolicy -l "graft.dev/branch-uid=$1"
    assert_empty preview get "secret/graft-$1" --ignore-not-found
}
