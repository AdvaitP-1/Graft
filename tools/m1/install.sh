#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh

# Import a scratch image directly into the guest's containerd without a registry.
tar --owner=0 --group=0 -cf layer.tar manager
digest=$(sha256sum layer.tar | cut -d' ' -f1)
case $(uname -m) in
    aarch64) arch=arm64 ;;
    x86_64) arch=amd64 ;;
    *) exit 1 ;;
esac
cat >config.json <<EOF_IMAGE
{"architecture":"$arch","os":"linux","rootfs":{"type":"layers","diff_ids":["sha256:$digest"]}}
EOF_IMAGE
echo '[{"Config":"config.json","RepoTags":["localhost/graft-manager:m1"],"Layers":["layer.tar"]}]' >manifest.json
tar -cf - manifest.json config.json layer.tar | k3s ctr images import -

kubectl apply -f config/crd/bases
kubectl wait --for=condition=Established crd/databasebranches.graft.dev crd/databasetemplates.graft.dev
kubectl apply -k config/manager
kubectl -n graft-system rollout status deployment/graft-manager --timeout=90s
