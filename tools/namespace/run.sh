#!/usr/bin/env bash
set -euo pipefail
set +x
cd /tmp/graft-lab
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-namespace-* ]] || exit 1
export PG_IMAGE=docker.io/library/postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579

diagnose() {
    kubectl get namespaces,databasebranches,pods,pvc,rolebindings -A
    system logs -l app=graft-manager --tail=15
}
trap 'diagnose >&2' ERR

create_branch() {
    branch=$(kubectl create -f examples/branch.yaml -o jsonpath='{.metadata.uid}')
    [[ -n $branch ]]
    preview wait --for=condition=Ready databasebranch/pr-412 --timeout=120s
    local published
    published=$(preview get databasebranch pr-412 -o jsonpath='{.status.secretName}')
    [[ $published == "graft-$branch" ]]
    password=$(preview get secret "$published" -o jsonpath='{.data.password}')
    [[ -n $password ]]
}

# Test both passwords inside the runtime Pod. Never put the old password in the new namespace.
query() {
    # shellcheck disable=SC2016 # The database container evaluates the script.
    printf '%s' "$1" | base64 --decode | runtime exec -i "graft-$branch" -- sh -ec '
        PGHOST=$(cat /run/graft/credentials/host)
        PGPASSWORD=$(cat)
        export PGHOST PGPASSWORD PGHOSTADDR=127.0.0.1 PGCONNECT_TIMEOUT=3
        export PGSSLMODE=verify-full PGSSLROOTCERT=/run/graft/credentials/ca.crt PGREQUIREAUTH=scram-sha-256
        exec psql -XqAtw -U graft -d postgres -v ON_ERROR_STOP=1 -c "SELECT id FROM public.graft_marker"
    '
}

bash tools/m1/install.sh
bash tools/m1/seed.sh
old_namespace=$(kubectl get namespace graft-preview -o jsonpath='{.metadata.uid}')
[[ -n $old_namespace ]]
create_branch
old_branch=$branch
old_password=$password
[[ $(query "$old_password") == 1 ]]

echo "Deleting the preview namespace with a live branch and both managers offline"
system scale deployment/graft-manager --replicas=0
system wait --for=delete pod -l app=graft-manager --timeout=60s
kubectl delete namespace graft-preview --wait=false
preview wait --for=delete role/graft-manager rolebinding/graft-manager --timeout=60s
preview wait --for=jsonpath='{.metadata.deletionTimestamp}' rolebinding/graft-manager-cleanup --timeout=60s
preview wait --for=jsonpath='{.metadata.deletionTimestamp}' databasebranch/pr-412 --timeout=60s
identity=system:serviceaccount:graft-system:graft-manager
[[ $(preview auth can-i create secrets --as="$identity") == no ]]
[[ $(preview auth can-i patch rolebindings/unrelated --as="$identity") == no ]]
[[ $(preview auth can-i patch databasebranches --as="$identity") == yes ]]
[[ $(kubectl auth can-i get secrets -n kube-system --as="$identity") == no ]]

system scale deployment/graft-manager --replicas=2
system rollout status deployment/graft-manager --timeout=90s
kubectl wait --for=delete namespace/graft-preview --timeout=120s
assert_empty runtime get pod,pvc,service,secret,networkpolicy -l "graft.dev/branch-uid=$old_branch"

echo "Recreating the preview namespace and branch with their original names"
kubectl create namespace graft-preview
new_namespace=$(kubectl get namespace graft-preview -o jsonpath='{.metadata.uid}')
[[ -n $new_namespace && $new_namespace != "$old_namespace" ]]
assert_empty preview get databasebranches,secrets
kubectl apply -f config/manager/rbac.yaml
create_branch
[[ $branch != "$old_branch" && $password != "$old_password" ]]
assert_branch_gone "$old_branch"
[[ $(query "$password") == 1 ]]
if error=$(query "$old_password" 2>&1); then fail "old password accepted"; fi
[[ $error == *'password authentication failed'* ]] || fail "expected a PostgreSQL authentication rejection"
unset old_password password
preview delete databasebranch/pr-412 --timeout=90s
assert_branch_gone "$branch"
kubectl delete namespace graft-preview --timeout=90s
bash tools/m1/cleanup.sh
echo "Namespace recreation, credential rotation and storage reclamation passed"
