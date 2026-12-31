#!/usr/bin/env bash
set -euo pipefail
cd /tmp/graft-lab
source tools/m1/guest.sh
[[ $(hostname) == lima-graft-m0-workloads-* ]] || exit 1

bash tools/m1/install.sh --with-quota
bash tools/m1/seed.sh
kubectl apply -f config/tenancy/access.yaml
python3 -B tools/workloads/workload.py
bash tools/m1/cleanup.sh
echo "Workload and storage cleanup passed"
