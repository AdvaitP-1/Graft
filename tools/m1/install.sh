#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh

bash tools/m1/image.sh manager graft-manager m1

case "${1:-}" in
    --with-quota) bash tools/helm/crds.sh ;;
    "")
        kubectl apply -f config/crd/bases
        kubectl wait --for=condition=Established crd/databasebranches.graft.dev crd/databasetemplates.graft.dev
        ;;
    *) fail "unknown installation option: $1" ;;
esac
kubectl apply -k config/manager
kubectl -n graft-system rollout status deployment/graft-manager --timeout=90s
