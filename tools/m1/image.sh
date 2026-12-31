#!/usr/bin/env bash
set -euo pipefail
source tools/m1/guest.sh
binary=$1
image=$2
tag=$3

# Import a scratch image directly into the guest's containerd without a registry.
tar --owner=0 --group=0 --mode=0555 -cf layer.tar "$binary"
digest=$(sha256sum layer.tar | cut -d' ' -f1)
case $(uname -m) in
    aarch64) arch=arm64 ;;
    x86_64) arch=amd64 ;;
    *) exit 1 ;;
esac
cat >config.json <<EOF_IMAGE
{"architecture":"$arch","os":"linux","rootfs":{"type":"layers","diff_ids":["sha256:$digest"]}}
EOF_IMAGE
printf '[{"Config":"config.json","RepoTags":["localhost/%s:%s"],"Layers":["layer.tar"]}]' "$image" "$tag" >manifest.json
tar -cf - manifest.json config.json layer.tar | k3s ctr images import -
