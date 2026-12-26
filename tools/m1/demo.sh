#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/../.."
case "$(uname -m)" in
    arm64|aarch64) arch=arm64 ;;
    x86_64) arch=amd64 ;;
    *) echo "M1 requires arm64 or amd64" >&2; exit 1 ;;
esac
command -v limactl >/dev/null || { echo "Install Lima 2.x to run the demo" >&2; exit 1; }
work=$(mktemp -d)
# Reuse M0's guarded Linux installer. It accepts only newly created graft-m0-* guests.
vm="graft-m0-m1-$(basename "$work" | tr -dc '[:alnum:]' | tr '[:upper:]' '[:lower:]')"
created=false
cleanup() {
    if [[ -f "$work/manager" ]]; then rm "$work/manager"; fi
    rmdir "$work"
    if "$created"; then limactl delete --force "$vm" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags='-s -w' -o "$work/manager" ./cmd/manager
limactl create --tty=false --plain --cpus=4 --memory=8 --disk=32 \
    --name="$vm" template:ubuntu-24.04 >&2
created=true
limactl start --tty=false "$vm" >&2
guest=(limactl shell --workdir=/tmp "$vm")
"${guest[@]}" sudo bash -se -- "$vm" <tools/m0/setup.sh
"${guest[@]}" sudo kubectl create -f - <tools/m0/classes.yaml
"${guest[@]}" sudo mkdir graft-lab
COPYFILE_DISABLE=1 tar -cf - config examples tools/m1 -C "$work" manager |
    "${guest[@]}" sudo tar --exclude='._*' --no-same-owner -xf - -C graft-lab
"${guest[@]}" sudo timeout 10m bash graft-lab/tools/m1/run.sh
