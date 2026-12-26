#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh
source tools/m2/jobs.sh

kubectl create namespace graft-ingest
keys=$(mktemp -d)
trap 'rm -f "$keys/server.key" "$keys/ca.crt"; rmdir "$keys"' EXIT
openssl req -x509 -nodes -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -days 1 \
    -subj /CN=source.graft-ingest.svc -addext subjectAltName=DNS:source.graft-ingest.svc \
    -keyout "$keys/server.key" -out "$keys/ca.crt"
kubectl -n graft-ingest create secret generic source-tls --from-file="$keys/server.key" --from-file="$keys/ca.crt"
kubectl -n graft-ingest create -f - <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: isolate-source
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: graft-db
          podSelector:
            matchLabels:
              graft.dev/refresh-stage: build
      ports:
        - {protocol: TCP, port: 5432}
---
apiVersion: v1
kind: Service
metadata:
  name: source
spec:
  selector: {app: graft-source}
  ports:
    - {port: 5432}
---
apiVersion: v1
kind: Pod
metadata:
  name: source
  labels: {app: graft-source}
spec:
  automountServiceAccountToken: false
  containers:
    - name: postgres
      image: $PG_IMAGE
      imagePullPolicy: IfNotPresent
      command: [/bin/sh, -ec]
      args:
        - |
          export POSTGRES_PASSWORD=\$(cat /proc/sys/kernel/random/uuid)
          install -o postgres -g postgres -m 600 /tls/server.key /tmp/server.key
          exec docker-entrypoint.sh postgres -c ssl=on -c ssl_cert_file=/tls/ca.crt -c ssl_key_file=/tmp/server.key
      readinessProbe:
        exec:
          command: [pg_isready, -h, 127.0.0.1, -U, postgres]
        periodSeconds: 1
      volumeMounts:
        - {name: tls, mountPath: /tls, readOnly: true}
        - {name: source, mountPath: /var/lib/postgresql}
  volumes:
    - name: tls
      secret: {secretName: source-tls}
    - name: source
      emptyDir: {}
EOF
kubectl -n graft-ingest wait --for=condition=Ready pod/source --timeout=120s
password=$(cat /proc/sys/kernel/random/uuid)
schema=$(cat tools/m2/schema.sql)
source_sql "$schema
INSERT INTO customers SELECT i, 'GRAFT_RAW_CANARY-' || i, 'GRAFT_RAW_CANARY-note', 'GRAFT_RAW_CANARY-region'
    FROM generate_series(1, 10000) AS i;
INSERT INTO preferences SELECT id, name FROM customers WHERE id <= 1000;
INSERT INTO accounts (external_id, balance, opened, updated, details, tags, active)
    VALUES ('aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee', 999.95, current_date, now(),
            jsonb_build_object('token', 'GRAFT_RAW_CANARY'), ARRAY['GRAFT_RAW_CANARY'], true);
INSERT INTO payments (account_id, ref) SELECT id, external_id FROM accounts;
CREATE USER reader PASSWORD '$password';
GRANT SELECT ON customers, preferences, accounts, payments TO reader;"
printf 'postgresql://reader:%s@source.graft-ingest.svc:5432/postgres?sslmode=verify-full&sslrootcert=/input/ca.crt' "$password" |
    runtime create secret generic graft-source --from-file="$keys/ca.crt" --from-file=source.dsn=/dev/stdin
unset password
runtime create configmap graft-rules --from-file=tools/m2/schema.sql --from-file=tools/m2/policy.json
runtime create configmap graft-checks --from-literal=canary=GRAFT_RAW_CANARY
runtime create configmap graft-negative --from-literal=canary=graft_marker
