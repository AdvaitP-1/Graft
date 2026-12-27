#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh
: "${PG_IMAGE:?provide the pinned PostgreSQL image}"

class=${GRAFT_SEED_CLASS:-graft-zfs}
case "$class" in
    graft-zfs|graft-ha) ;;
    *) fail "unsupported fixture storage class" ;;
esac
size=${GRAFT_SCALE_GIB:-0}
case "$size" in
    0) capacity=2 ;;
    1|10|50) capacity=$((size + size / 4 + 2)) ;;
    *) fail "expected 1, 10 or 50 GiB" ;;
esac
runtime create -f - <<EOF_DB
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: seed
spec:
  storageClassName: $class
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: ${capacity}Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: seed
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: postgres
      image: $PG_IMAGE
      imagePullPolicy: IfNotPresent
      command: [/bin/bash, -ec]
      args:
        - |
          export POSTGRES_PASSWORD=\$(cat /proc/sys/kernel/random/uuid)
          exec docker-entrypoint.sh postgres -c listen_addresses=127.0.0.1
      readinessProbe:
        exec:
          command: [pg_isready, -h, 127.0.0.1, -U, postgres]
        periodSeconds: 1
      volumeMounts:
        - name: data
          mountPath: /var/lib/postgresql
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: seed
EOF_DB
runtime wait --for=condition=Ready pod/seed --timeout=120s
runtime exec -i seed -- psql -Xq -U postgres -v ON_ERROR_STOP=1 <<'SQL'
CREATE TABLE graft_marker (id integer PRIMARY KEY);
INSERT INTO graft_marker VALUES (1);
CREATE TABLE customers (id integer PRIMARY KEY, name text NOT NULL);
INSERT INTO customers SELECT i, 'customer-' || i FROM generate_series(1, 100000) AS i;
CREATE TABLE preferences (customer_id integer PRIMARY KEY REFERENCES customers);
INSERT INTO preferences SELECT generate_series(1, 1000);
SQL
if (( size > 0 )); then
    runtime exec -i seed -- psql -Xq -U postgres -v ON_ERROR_STOP=1 -v gib="$size" <<'SQL'
CREATE TABLE payload (id integer PRIMARY KEY, body text NOT NULL);
ALTER TABLE payload ALTER COLUMN body SET STORAGE PLAIN;
INSERT INTO payload SELECT i, repeat('x', 1024) FROM generate_series(1, :gib * 1048576) i;
SELECT pg_database_size(current_database()) AS source_bytes;
SQL
fi
runtime exec seed -- sh -ec 'kill -INT 1'
runtime wait --for=jsonpath='{.status.phase}'=Succeeded pod/seed --timeout=60s
runtime delete pod/seed --timeout=60s
runtime create -f - <<EOF_SNAPSHOT
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: golden
spec:
  volumeSnapshotClassName: $class
  source:
    persistentVolumeClaimName: seed
EOF_SNAPSHOT
runtime wait --for=jsonpath='{.status.readyToUse}'=true volumesnapshot/golden --timeout=180s
restore_size=$(runtime get volumesnapshot golden -o jsonpath='{.status.restoreSize}')
[[ -n $restore_size && $restore_size != 0 ]] || fail "$class snapshot has no restore size"
runtime create -f - <<EOF_TEMPLATE
apiVersion: graft.dev/v1alpha1
kind: DatabaseTemplate
metadata:
  name: main-pg
spec:
  snapshotRef: golden
  snapshotUID: $(runtime get volumesnapshot/golden -o jsonpath='{.metadata.uid}')
  storageClassName: $class
  engine: postgres
EOF_TEMPLATE
