#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/../.."
case "$(uname -m)" in
    arm64|aarch64) arch=arm64 ;;
    x86_64) arch=amd64 ;;
    *) echo "M0 requires arm64 or amd64" >&2; exit 1 ;;
esac

command -v limactl >/dev/null || { echo "Install Lima 2.x to run M0" >&2; exit 1; }
work=$(mktemp -d)
vm="graft-m0-$(basename "$work" | tr -dc '[:alnum:]' | tr '[:upper:]' '[:lower:]')"
created=false
cleanup() {
    rm -f "$work/probe"
    rmdir "$work"
    if "$created"; then
        limactl delete --force "$vm" >&2
    fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -o "$work/probe" ./tools/m0
limactl create --tty=false --plain --cpus=4 --memory=8 --disk=32 \
    --name="$vm" template:ubuntu-24.04 >&2
created=true
limactl start --tty=false "$vm" >&2
guest=(limactl shell --workdir=/tmp "$vm")
"${guest[@]}" sudo bash -se -- "$vm" <tools/m0/setup.sh >&2
"${guest[@]}" sudo kubectl create -f - <tools/m0/classes.yaml >&2
"${guest[@]}" sudo install -m 0755 /dev/stdin /usr/local/bin/graft-probe <"$work/probe"
echo "Lab setup took ${SECONDS}s" >&2
"${guest[@]}" sudo /usr/local/bin/graft-probe
