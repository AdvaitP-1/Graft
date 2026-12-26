#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh

preview wait --for=condition=Ready databasebranches --all --timeout=180s
preview get databasebranches -o json | python3 -c '
import datetime, json, sys
branches = json.load(sys.stdin)["items"]
if len(branches) != 10:
    raise SystemExit("unexpected branch count")
parse = datetime.datetime.fromisoformat
times = []
for b in branches:
    ready, = (c for c in b["status"]["conditions"] if c["type"] == "Ready" and c["status"] == "True")
    times.append((parse(ready["lastTransitionTime"]) - parse(b["metadata"]["creationTimestamp"])).total_seconds())
print("Seconds from creation to Ready, sorted (whole seconds):", sorted(times))
'
claims=$(runtime get pvc -l graft.dev/branch-uid -o jsonpath='{range .items[*]}{.spec.volumeName}{"\n"}{end}')
[[ $(sort -u <<<"$claims" | wc -l) == 10 ]] || fail "expected ten distinct claims"
seed=$(runtime get pvc seed -o jsonpath='{.spec.volumeName}')
while read -r pv; do
    origin=$(zfs get -Ho value origin "graft/$pv")
    [[ $origin == "graft/$seed@"* ]] || fail "missing clone origin for $pv"
    zfs list -Hp -o name,used,referenced,origin "graft/$pv"
done <<<"$claims"

probe() {
    preview create -f - <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: probe-$1
  labels:
    graft.dev/client: $1
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: client
      image: $PG_IMAGE
      imagePullPolicy: IfNotPresent
      command: [sh, -ec]
      args:
        - |
          PGHOST=\$(cat /db/host)
          PGUSER=\$(cat /db/username)
          PGDATABASE=\$(cat /db/database)
          PGPASSWORD=\$(cat /db/password)
          export PGHOST PGUSER PGDATABASE PGPASSWORD PGCONNECT_TIMEOUT=3
          export PGSSLMODE=verify-full PGSSLROOTCERT=/db/ca.crt PGREQUIREAUTH=scram-sha-256
          for attempt in 1 2 3 4 5; do
              if result=\$(psql -XqAtw -v ON_ERROR_STOP=1 -c "SELECT length(body) FROM payload WHERE id = $((GRAFT_SCALE_GIB * 1048576))"); then
                  test "\$result" = 1024
                  exit
              fi
              sleep 1
          done
          exit 1
      volumeMounts:
        - {name: db, mountPath: /db, readOnly: true}
  volumes:
    - name: db
      secret: {secretName: graft-$1}
YAML
}

ids=$(preview get databasebranches -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}')
while read -r uid; do probe "$uid"; done <<<"$ids"
preview wait --for=jsonpath='{.status.phase}'=Succeeded pod -l graft.dev/client --timeout=90s
preview delete pod -l graft.dev/client --timeout=30s

uid=${ids%%$'\n'*}
target=$(runtime get service "graft-$uid" -o jsonpath='{.spec.clusterIP}')
# shellcheck disable=SC2016 # The client container evaluates the network probe.
kubectl -n graft-beta-preview run foreign --image="$PG_IMAGE" --image-pull-policy=IfNotPresent \
    --labels="graft.dev/client=$uid" --restart=Never --command -- sh -ec \
    'rc=0; pg_isready -h "$1" -t 4 || rc=$?; test "$rc" = 2' sh "$target"
kubectl -n graft-beta-preview wait --for=jsonpath='{.status.phase}'=Succeeded pod/foreign --timeout=30s
preview wait --for=condition=Ready databasebranches --all --timeout=30s
echo "All ten TLS queries passed. Cross-namespace probe denied."
