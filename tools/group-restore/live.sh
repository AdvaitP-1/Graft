#!/usr/bin/env bash
set -euo pipefail

fail() { echo "$*" >&2; exit 1; }
[[ $# == 4 && $1 == --test-cluster && -n $2 ]] ||
    fail "Usage: bash tools/group-restore/live.sh --test-cluster EXPECTED_CONTEXT GROUP_CLASS STORAGE_CLASS"
[[ -x ./graft-group && -f ${KUBECONFIG:-} && $KUBECONFIG != *:* ]] ||
    fail "Provide one explicit KUBECONFIG file and a local ./graft-group binary"
context=$2
group=$3
storage=$4
[[ $(kubectl config current-context) == "$context" ]] || fail "Unexpected Kubernetes context"
[[ $group =~ ^[a-z0-9][a-z0-9.-]*$ && $storage =~ ^[a-z0-9][a-z0-9.-]*$ ]] || fail "Invalid class name"

cluster() { kubectl --context="$context" "$@"; }
lab() { cluster -n "$namespace" "$@"; }

driver=$(cluster get volumegroupsnapshotclass "$group" -o jsonpath='{.driver} {.deletionPolicy}')
provisioner=$(cluster get storageclass "$storage" -o jsonpath='{.provisioner} {.reclaimPolicy} {.volumeBindingMode}')
[[ $driver == *" Delete" && $provisioner == "$driver Immediate" ]] ||
    fail "Expected matching drivers, Delete policies and immediate binding"

cleanup() {
    trap - EXIT
    [[ $(cluster get namespace "$namespace" -o jsonpath='{.metadata.uid}') == "$uid" ]] ||
        fail "Namespace identity changed. Check $namespace manually"
    cluster delete namespace "$namespace" --timeout=120s
    local deadline=$((SECONDS+90)) owners
    while true; do
        owners=$(cluster get pv,volumesnapshotcontents,volumegroupsnapshotcontents -o jsonpath='{range .items[*]}{.spec.claimRef.namespace}{.spec.volumeSnapshotRef.namespace}{.spec.volumeGroupSnapshotRef.namespace}{"\n"}{end}')
        if ! grep -Fxq "$namespace" <<< "$owners"; then break; fi
        (( SECONDS < deadline )) || fail "Storage objects remain for $namespace"
        sleep 2
    done
}

identity=$(cluster create -f - -o jsonpath='{.metadata.name} {.metadata.uid}' <<'YAML'
apiVersion: v1
kind: Namespace
metadata:
  generateName: graft-live-
  labels: {pod-security.kubernetes.io/enforce: restricted}
YAML
)
read -r namespace uid <<< "$identity"
[[ $namespace == graft-live-* && -n $uid ]] || fail "Could not identify the test namespace"
trap cleanup EXIT
trap 'exit 130' INT TERM
echo "Running live recovery in $namespace"
lab create -f - <<'YAML'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: isolate}
spec: {podSelector: {}, policyTypes: [Ingress, Egress]}
YAML
lab create configmap fixture --from-file=tools/group-restore/ledger.sh
for name in data wal; do
    lab create -f - <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $name
  labels: {cluster: fixture}
spec:
  storageClassName: $storage
  accessModes: [ReadWriteOnce]
  resources:
    requests: {storage: 1Gi}
YAML
done

postgres() {
    lab create -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1}
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  activeDeadlineSeconds: 600
  terminationGracePeriodSeconds: 5
  securityContext:
    runAsNonRoot: true
    runAsUser: 999
    runAsGroup: 999
    fsGroup: 999
    seccompProfile: {type: RuntimeDefault}
  containers:
    - name: postgres
      image: docker.io/library/postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579
      command: [/bin/bash, /fixture/ledger.sh, $1]
      securityContext:
        allowPrivilegeEscalation: false
        capabilities: {drop: [ALL]}
      readinessProbe:
        exec: {command: [test, -f, /tmp/ready]}
        periodSeconds: 1
      volumeMounts:
        - {name: data, mountPath: /data}
        - {name: wal, mountPath: /wal}
        - {name: fixture, mountPath: /fixture, readOnly: true}
  volumes:
    - name: data
      persistentVolumeClaim: {claimName: ${2}data}
    - name: wal
      persistentVolumeClaim: {claimName: ${2}wal}
    - name: fixture
      configMap: {name: fixture}
YAML
}

progress() {
    local count
    count=$(lab exec source -- psql -h /tmp -XAtc "SELECT count(*) FROM ledger WHERE to_regclass('clone_only') IS NULL")
    [[ $count =~ ^[0-9]+$ ]] || fail "Missing source transfer count"
    printf '%s' "$count"
}

postgres source ""
lab wait --for=condition=Ready pod/source --timeout=120s || { lab logs source; exit 1; }
before=$(progress)
./graft-group --kubeconfig="$KUBECONFIG" --timeout=120s <<JSON
{
  "namespace": "$namespace",
  "name": "live",
  "groupClass": "$group",
  "storageClass": "$storage",
  "selector": {"cluster": "fixture"},
  "volumes": [
    {"source":"data","uid":"$(lab get pvc data -o jsonpath='{.metadata.uid}')","target":"copy-data"},
    {"source":"wal","uid":"$(lab get pvc wal -o jsonpath='{.metadata.uid}')","target":"copy-wal"}
  ]
}
JSON
after=$(progress)
echo "Source ledger counts before and after capture and binding were $before and $after"
(( before > 0 && after > before )) || fail "Source writer did not advance"

postgres restored copy-
lab wait --for=jsonpath='{.status.phase}'=Succeeded pod/restored --timeout=120s ||
    { lab logs restored; exit 1; }
lab logs restored
recovered=$(lab get pod restored -o jsonpath='{.status.containerStatuses[0].state.terminated.message}')
[[ $recovered =~ ^[0-9]+$ ]] || fail "Missing recovered transfer count"
(( before <= recovered && recovered <= after )) || fail "Recovered ledger outside the committed range"
final=$(progress)
(( final > after )) || fail "Source writer stopped or observed the clone mutation"

lab delete pod source restored --timeout=60s
lab delete pvc copy-data copy-wal --timeout=90s
lab delete volumegroupsnapshot live --timeout=90s
lab delete pvc data wal --timeout=90s
cleanup
echo "Live recovery and Kubernetes cleanup passed for $storage"
