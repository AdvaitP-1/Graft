#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
if [[ $# != 0 && ! ( $# == 1 && $1 == partitions ) ]]; then
    echo "Usage: bash tools/failover/lab.sh [partitions]" >&2
    exit 2
fi
case "$(uname -m)" in
    arm64|aarch64) arch=arm64 ;;
    x86_64) arch=amd64 ;;
    *) echo "Requires arm64 or amd64" >&2; exit 1 ;;
esac
command -v limactl >/dev/null || { echo "Install Lima 2.x" >&2; exit 1; }

work=$(mktemp -d)
name="graft-m0-ha-$(basename "$work" | tr -dc '[:alnum:]' | tr '[:upper:]' '[:lower:]')"
server=$name-server
agent=$name-agent
created=()
cleanup() {
    local status=$? i
    for ((i=${#created[@]}-1; i>=0; i--)); do
        limactl delete --force "${created[i]}" >&2 || status=1
    done
    if [[ -e $work/manager ]]; then rm "$work/manager" || status=1; fi
    rmdir "$work" || status=1
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

on_server() { limactl shell --workdir=/tmp/graft-lab "$server" sudo "$@"; }
on_agent() { limactl shell --workdir=/tmp/graft-lab "$agent" sudo "$@"; }

CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags='-s -w' -o "$work/manager" ./cmd/manager
for vm in "$server" "$agent"; do
    limactl create --tty=false --plain --network=lima:user-v2 --cpus=3 --memory=6 --disk=36 \
        --name="$vm" template:ubuntu-24.04
    created+=("$vm")
    limactl start --tty=false "$vm"
    limactl shell --workdir=/tmp "$vm" sudo mkdir graft-lab
done

on_server bash -se -- "$server" <tools/m0/setup.sh
COPYFILE_DISABLE=1 tar --no-xattrs -cf - config examples tools internal/postgres/image.txt -C "$work" manager |
    on_server tar --exclude='._*' --no-same-owner -xf -
pin_controller() {
    on_server kubectl -n kube-system patch deployment "$1" --type=merge \
        -p "{\"spec\":{\"template\":{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"lima-$server\"}}}}}"
    on_server kubectl -n kube-system rollout status "deployment/$1" --timeout=120s
}
pin_controller coredns
on_agent apt-get update -qq
on_agent env DEBIAN_FRONTEND=noninteractive apt-get install -qq -y open-iscsi nfs-common iptables >/dev/null
on_agent modprobe iscsi_tcp
on_agent systemctl enable --now iscsid

ip=$(on_server kubectl get node "lima-$server" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')
on_server cat /usr/local/bin/k3s | on_agent install -m 0755 /dev/stdin /usr/local/bin/k3s
on_agent install -m 0700 /dev/stdin join.sh <tools/failover/join.sh
on_server cat /var/lib/rancher/k3s/server/node-token | on_agent bash join.sh "$ip"
on_server kubectl wait --for=create "node/lima-$agent" --timeout=120s
on_server kubectl wait --for=condition=Ready "node/lima-$agent" --timeout=120s
on_server bash tools/longhorn/install.sh
pin_controller snapshot-controller
on_server kubectl -n longhorn-system rollout status daemonset/longhorn-csi-plugin --timeout=180s
on_server timeout 15m bash tools/failover/check.sh prepare

if [[ ${1:-} == partitions ]]; then
    source tools/failover/partitions.sh
    run_partitions
fi

# Node unreachability alone cannot establish that the old writer has stopped.
limactl stop --force "$agent"
[[ $(limactl list --format '{{.Status}}' "$agent") == Stopped ]] || {
    echo "Could not confirm agent power loss. Refusing recovery." >&2
    exit 1
}
echo "Confirmed $agent is powered off"
start=$SECONDS
on_server timeout 20m env GRAFT_LAB_MODE="${1:-failover}" bash tools/failover/check.sh recover --fenced "lima-$agent"
echo "Verified authenticated transfer $((SECONDS - start)) seconds after confirmed power loss"
limactl start --tty=false "$agent"
on_server timeout 15m env GRAFT_LAB_MODE="${1:-failover}" bash tools/failover/check.sh verify
