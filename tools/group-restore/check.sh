#!/usr/bin/env bash
set -euo pipefail
[[ $(hostname) == lima-graft-m0-* && -x ./graft-group ]] || exit 1
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
class=graft-hostpath
capacity=256Mi
if [[ ${1:-} == --longhorn ]]; then
    class=graft-longhorn
    capacity=1Gi
    shift
fi
[[ $# == 0 || ( $class == graft-longhorn && $# == 1 && ${1:-} == --live ) ]] || exit 2

lab() { kubectl -n graft-group-test "$@"; }

claim() {
    lab create -f - <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $1
  labels: {cluster: $2}
spec:
  storageClassName: $class
  accessModes: [ReadWriteOnce]
  resources:
    requests: {storage: $capacity}
YAML
}

postgres() {
    lab create -f - <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $1
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  terminationGracePeriodSeconds: 3
  securityContext: {runAsUser: 999, runAsGroup: 999, fsGroup: 999}
  containers:
    - name: postgres
      image: docker.io/library/postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579
      command: [/bin/bash, -ec]
      args:
        - |
          export PGDATA=/data/db PGHOST=/tmp
          if [[ $1 == seed ]]; then
              initdb --waldir=/wal/log --auth-local=trust --auth-host=reject
          fi
          chmod 0700 /data/db
          test "\$(readlink /data/db/pg_wal)" = /wal/log
          pg_ctl -w -o "-k /tmp -c listen_addresses=''" start
          if [[ $1 == seed ]]; then
              psql -v ON_ERROR_STOP=1 -c 'CREATE TABLE ledger(id int PRIMARY KEY, balance int); INSERT INTO ledger VALUES (1, 50), (2, 50)'
          fi
          test "\$(psql -XAtc 'SELECT sum(balance) FROM ledger')" = 100
          if [[ $1 == restored ]]; then
              psql -v ON_ERROR_STOP=1 -c 'UPDATE ledger SET balance=0'
              test "\$(psql -XAtc 'SELECT sum(balance) FROM ledger')" = 0
          fi
          pg_ctl -w -m fast stop
          if [[ $1 == seed && $class == graft-longhorn ]]; then
              touch /tmp/stopped
              exec sleep 600
          fi
      volumeMounts:
        - {name: data, mountPath: /data}
        - {name: wal, mountPath: /wal}
  volumes:
    - name: data
      persistentVolumeClaim: {claimName: ${2}data}
    - name: wal
      persistentVolumeClaim: {claimName: ${2}wal}
YAML
    if [[ $1 == seed && $class == graft-longhorn ]]; then
        # Keep both volumes attached across rollback and recapture.
        lab wait --for=condition=Ready pod/seed --timeout=120s
        local deadline=$((SECONDS + 60))
        until lab exec seed -- test -f /tmp/stopped 2>/dev/null; do
            (( SECONDS < deadline )) || { lab logs seed >&2; return 1; }
            sleep 1
        done
        return
    fi
    lab wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$1" --timeout=180s || {
        lab logs "$1" >&2
        return 1
    }
    lab delete "pod/$1" --timeout=30s
}

capture() {
    ./graft-group -timeout=180s <<JSON
{
  "namespace": "graft-group-test",
  "name": "$1",
  "groupClass": "$class",
  "storageClass": "$class",
  "selector": {"cluster": "fixture"},
  "volumes": [
    {"source":"data","uid":"$(lab get pvc data -o jsonpath='{.metadata.uid}')","target":"copy-data"},
    {"source":"wal","uid":"$(lab get pvc wal -o jsonpath='{.metadata.uid}')","target":"copy-wal"}
  ]
}
JSON
}

kubectl create namespace graft-group-test
if [[ $class == graft-hostpath ]]; then
    kubectl create -f - <<'YAML'
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: graft-hostpath
provisioner: hostpath.csi.k8s.io
reclaimPolicy: Delete
volumeBindingMode: Immediate
---
apiVersion: groupsnapshot.storage.k8s.io/v1
kind: VolumeGroupSnapshotClass
metadata:
  name: graft-hostpath
driver: hostpath.csi.k8s.io
deletionPolicy: Delete
YAML
fi

claim data fixture
claim wal fixture
postgres seed ""

claim copy-wal unrelated
foreign=$(lab get pvc copy-wal -o jsonpath='{.metadata.uid}')
if error=$(capture conflict 2>&1); then exit 1; fi
[[ $error == *"restore copy-wal:"*"already exists"* ]] || { echo "$error" >&2; exit 1; }
lab wait --for=delete pvc/copy-data volumegroupsnapshot/conflict --timeout=60s
[[ $(lab get pvc copy-wal -o jsonpath='{.metadata.uid}') == "$foreign" ]]
lab delete pvc copy-wal --timeout=30s

capture complete
if [[ $class == graft-longhorn ]]; then lab delete pod seed --timeout=30s; fi
postgres restored copy-
postgres original ""
lab delete pvc copy-data copy-wal --timeout=30s
lab delete volumegroupsnapshot complete --timeout=60s
lab delete pvc data wal --timeout=30s
kubectl delete namespace graft-group-test --timeout=60s
if [[ ${1:-} == --live ]]; then
    bash tools/group-restore/live.sh --test-cluster "$(kubectl config current-context)" "$class" "$class"
fi
if [[ $class != graft-hostpath ]]; then
    echo "Stopped split WAL restore and rollback passed for $class"
    exit 0
fi
kubectl delete storageclass graft-hostpath
kubectl delete volumegroupsnapshotclass graft-hostpath

deadline=$((SECONDS+60))
while true; do
    objects=$(kubectl get pv,volumesnapshotcontents,volumegroupsnapshotcontents -o name)
    files=$(find /var/lib/csi-hostpath-data -mindepth 1 ! -name state.json -print)
    if [[ -z $objects && -z $files ]]; then break; fi
    (( SECONDS < deadline )) || { echo "Leftovers: $objects $files" >&2; exit 1; }
    sleep 1
done
python3 - <<'PYTHON'
import json
with open('/var/lib/csi-hostpath-data/state.json') as file:
    state = json.load(file)
    if any(state[key] for key in ('Volumes', 'Snapshots', 'GroupSnapshots')):
        raise SystemExit("CSI driver still tracks restored objects")
PYTHON
echo "Split WAL restore, rollback and cleanup passed"
