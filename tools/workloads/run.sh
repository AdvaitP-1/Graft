#!/usr/bin/env bash
set -euo pipefail
cd /tmp/graft-lab
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-workloads-* ]] || exit 1
export PG_IMAGE=docker.io/library/postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579

bash tools/m1/install.sh
bash tools/m1/seed.sh
kubectl apply -f config/tenancy/access.yaml
python3 -B tools/workloads/workload.py
bash tools/m1/cleanup.sh
echo "Workload and storage cleanup passed"
