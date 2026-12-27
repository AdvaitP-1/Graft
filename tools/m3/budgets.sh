#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-m3-* ]] || exit 1

runtime_ns=graft-$1-db
reject() {
    local result
    if result=$(kubectl -n "$runtime_ns" create --dry-run=server -f - 2>&1); then
        fail "unexpected admission in $runtime_ns, expected $1"
    fi
    [[ $result == *"$1"* ]] || fail "unexpected rejection in $runtime_ns: $result"
}

reject 'This installation requires storage class graft-zfs' <<'YAML'
apiVersion: graft.dev/v1alpha1
kind: DatabaseTemplate
metadata:
  name: wrong-class
spec:
  managed: true
  storageClassName: local-path
YAML

reject 'exceeded quota: runtime-budget' <<'YAML'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: oversized
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: graft-zfs
  resources:
    requests:
      storage: 33Gi
YAML

for request in 'cpu: "5"' 'memory: 9Gi'; do
    reject 'exceeded quota: runtime-budget' <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: oversized
spec:
  containers:
    - name: client
      image: $PG_IMAGE
      resources:
        requests:
          $request
YAML
done
echo "Storage class and runtime budget checks passed in $runtime_ns"
