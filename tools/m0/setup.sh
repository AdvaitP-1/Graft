#!/usr/bin/env bash
# Invoked over SSH in a fresh, unmounted Lima guest.
set -euo pipefail

if [[ ${1:-} != graft-m0-* || $(hostname) != "lima-$1" || -e /etc/rancher || -e /var/tmp/graft-vdev ]]; then
    echo "Refusing to provision outside a fresh M0 VM" >&2
    exit 1
fi

fetch() {
    curl --fail --silent --show-error --location --retry 3 --max-time 180 "$1" -o "$2"
    echo "$3  $2" | sha256sum --check
}

case "$(uname -m)" in
    aarch64)
        arch=arm64
        asset=k3s-arm64
        k3s_sha=dff6dde891bb7f08b23b78380e000514688c02253843a3790e3ea917ddb1c233
        helm_sha=9e1064f5de43745bdedbff2722a1674d0397bc4b4d8d8196d52a2b730909fe62
        ;;
    x86_64)
        arch=amd64
        asset=k3s
        k3s_sha=6f549a6b19f92a3626de9490ac63ae5286504e42de05aca58de85a7d95ac0ae8
        helm_sha=759c656fbd9c11e6a47784ecbeac6ad1eb16a9e76d202e51163ab78504848862
        ;;
    *) exit 1 ;;
esac

cd "$(mktemp -d)"
modprobe zfs
apt-get update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends zfsutils-linux >/dev/null
zfs version
case "${2:-small}" in
    small) pool_size=12G ;;
    large) pool_size=84G ;;
    *) exit 1 ;;
esac
truncate -s "$pool_size" /var/tmp/graft-vdev
zpool create -o ashift=12 -O mountpoint=none graft /var/tmp/graft-vdev

fetch "https://github.com/k3s-io/k3s/releases/download/v1.36.8%2Bk3s1/$asset" k3s "$k3s_sha"
install k3s /usr/local/bin/
ln -s k3s /usr/local/bin/kubectl
systemd-run --unit=k3s -p Delegate=yes -p KillMode=process /usr/local/bin/k3s server \
    --disable=traefik,servicelb,local-storage,metrics-server

fetch "https://get.helm.sh/helm-v3.19.4-linux-$arch.tar.gz" helm.tgz "$helm_sha"
tar -xzf helm.tgz "linux-$arch/helm"
install -m 0755 "linux-$arch/helm" /usr/local/bin/helm
fetch https://openebs.github.io/zfs-localpv/zfs-localpv-2.11.2.tgz driver.tgz \
    ac3c618b0a1d9bfc056b5c249ea7b7370dc30f47f5f3301d5449c92c983ac65a

export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
deadline=$((SECONDS + 120))
until kubectl get node "$(hostname)" --request-timeout=5s >/dev/null 2>&1; do
    if (( SECONDS >= deadline )); then
        echo "K3s node registration timed out" >&2
        exit 1
    fi
    sleep 1
done
kubectl wait --for=condition=Ready nodes --all --timeout=120s
helm install zfs ./driver.tgz --namespace openebs --create-namespace --wait --timeout 5m
kubectl get nodes
kubectl -n openebs get pods
