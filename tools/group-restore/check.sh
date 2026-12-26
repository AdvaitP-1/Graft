#!/usr/bin/env bash
set -euo pipefail
[[ $(hostname) == lima-graft-m0-* && -x ./graft-group ]] || exit 1
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
lab() { kubectl -n graft-group-test "$@"; }

claim() {
    lab create -f - <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $1
  labels: {cluster: $2}
spec:
  storageClassName: graft-hostpath
  accessModes: [ReadWriteOnce]
  resources:
    requests: {storage: 256Mi}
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
      volumeMounts:
        - {name: data, mountPath: /data}
        - {name: wal, mountPath: /wal}
  volumes:
    - name: data
      persistentVolumeClaim: {claimName: ${2}data}
    - name: wal
      persistentVolumeClaim: {claimName: ${2}wal}
YAML
    lab wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$1" --timeout=60s || {
        lab logs "$1" >&2
        return 1
    }
    lab delete "pod/$1" --timeout=30s
}

capture() {
    ./graft-group -timeout=60s <<JSON
{
  "namespace": "graft-group-test",
  "name": "$1",
  "groupClass": "graft-hostpath",
  "storageClass": "graft-hostpath",
  "selector": {"cluster": "fixture"},
  "volumes": [
    {"source":"data","uid":"$(lab get pvc data -o jsonpath='{.metadata.uid}')","target":"copy-data"},
    {"source":"wal","uid":"$(lab get pvc wal -o jsonpath='{.metadata.uid}')","target":"copy-wal"}
  ]
}
JSON
}

kubectl create namespace graft-group-test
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
postgres restored copy-
postgres original ""
lab delete pvc copy-data copy-wal --timeout=30s
lab delete volumegroupsnapshot complete --timeout=60s
lab delete pvc data wal --timeout=30s
kubectl delete namespace graft-group-test --timeout=60s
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
