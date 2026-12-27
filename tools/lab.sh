#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
lab=${1:-m1}
programs=(manager)
files=(config examples tools)
disk=32
pool=small
size=0
limit=10m
case "$lab" in
    m1|namespace|pressure) ;;
    m3) programs+=(graft); files+=(charts); limit=20m ;;
    m2) programs+=(graft-import graft-refresh) ;;
    group-restore) programs=(graft-group) ;;
    longhorn) programs=(graft-group); disk=40; limit=20m ;;
    scale|workloads)
        programs+=(scale)
        size=${GRAFT_SCALE_GIB:-1}
        case "$size" in
            1) ;;
            10|50) disk=112; pool=large; limit=60m ;;
            *) echo "GRAFT_SCALE_GIB must be 1, 10 or 50" >&2; exit 1 ;;
        esac
        ;;
    *) echo "Expected m1, namespace, pressure, m2, m3, group-restore, longhorn, workloads or scale" >&2; exit 1 ;;
esac
rounds=${GRAFT_WORKLOAD_ROUNDS:-10}
if [[ $lab == workloads ]]; then
    if [[ ! $rounds =~ ^[1-9][0-9]{0,3}$ ]] || (( rounds > 5000 )); then
        echo "GRAFT_WORKLOAD_ROUNDS must be between 1 and 5000" >&2
        exit 1
    fi
    limit="$((10 + rounds * 5))m"
fi
case "$(uname -m)" in
    arm64|aarch64) arch=arm64 ;;
    x86_64) arch=amd64 ;;
    *) echo "Demo requires arm64 or amd64" >&2; exit 1 ;;
esac
command -v limactl >/dev/null || { echo "Install Lima 2.x to run the demo" >&2; exit 1; }
work=$(mktemp -d)
# Reuse M0's guarded Linux installer. It accepts only newly created graft-m0-* guests.
vm="graft-m0-$lab-$(basename "$work" | tr -dc '[:alnum:]' | tr '[:upper:]' '[:lower:]')"
created=false
cleanup() {
    for program in "${programs[@]}"; do
        if [[ -f "$work/$program" ]]; then rm "$work/$program"; fi
    done
    rmdir "$work"
    if "$created"; then limactl delete --force "$vm" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

for program in "${programs[@]}"; do
    package="./cmd/$program"
    if [[ $program == scale ]]; then package=./tools/scale; fi
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags='-s -w' -o "$work/$program" "$package"
done
limactl create --tty=false --plain --cpus=4 --memory=8 --disk="$disk" \
    --name="$vm" template:ubuntu-24.04 >&2
created=true
limactl start --tty=false "$vm" >&2
guest=(limactl shell --workdir=/tmp "$vm")
"${guest[@]}" sudo bash -se -- "$vm" "$pool" <tools/m0/setup.sh
if [[ $lab != longhorn ]]; then
    "${guest[@]}" sudo kubectl create -f - <tools/m0/classes.yaml
fi
"${guest[@]}" sudo mkdir graft-lab
COPYFILE_DISABLE=1 tar --no-xattrs -cf - "${files[@]}" -C "$work" "${programs[@]}" |
    "${guest[@]}" sudo tar --exclude='._*' --no-same-owner -xf - -C graft-lab
if [[ $lab == group-restore ]]; then
    "${guest[@]}" sudo timeout 10m bash -ec 'cd graft-lab; bash tools/group-restore/install.sh; bash tools/group-restore/check.sh'
else
    "${guest[@]}" sudo timeout "$limit" env GRAFT_SCALE_GIB="$size" GRAFT_WORKLOAD_ROUNDS="$rounds" bash "graft-lab/tools/$lab/run.sh"
fi
