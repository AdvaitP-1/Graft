#!/usr/bin/env bash
set -euo pipefail

work=$(mktemp -d)
trap 'rm -r "$work"' EXIT
mkdir -p "$work/tools/m1" "$work/internal/postgres"
cp internal/postgres/image.txt "$work/internal/postgres/"
cp tools/m1/{image,guest}.sh "$work/tools/m1/"
cd "$work"

hostname() { echo lima-graft-m0-image-test; }
k3s() {
    [[ $* == "ctr images import -" ]] || return 1
    tar -xOf - layer.tar > imported.tar
}

umask 077
echo fixture > manager
chmod 0700 manager
source tools/m1/image.sh manager graft-manager test
[[ $PG_IMAGE == docker.io/library/postgres@sha256:* ]]
mkdir extracted
tar -xpf imported.tar -C extracted
cmp manager extracted/manager
[[ $(stat -c %a manager) == 700 ]]
[[ $(stat -c %a extracted/manager) == 555 ]]
