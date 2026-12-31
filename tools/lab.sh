#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
lab=${1:-m1}
programs=(manager)
files=(config examples tools internal/postgres/image.txt)
disk=32
pool=small
size=0
limit=10m
soak=0
rotate=1
case "$lab" in
    m1|namespace|pressure) ;;
    zfscheck)
        cycles=${GRAFT_ZFS_CYCLES-2880}
        if [[ ! $cycles =~ ^[1-9][0-9]{2,4}$ ]] || (( cycles < 120 || cycles > 10000 )); then
            echo "GRAFT_ZFS_CYCLES must be between 120 and 10000" >&2
            exit 1
        fi
        files=(tools/zfscheck)
        limit=45m
        ;;
    m3|endurance)
        programs+=(graft)
        files+=(charts)
        if [[ $lab == endurance ]]; then
            soak=${GRAFT_SOAK_SECONDS-86400}
            if [[ ! $soak =~ ^[1-9][0-9]{2,4}$ ]] || (( soak < 120 || soak > 86400 )); then
                echo "GRAFT_SOAK_SECONDS must be between 120 and 86400" >&2
                exit 1
            fi
            rotate=${GRAFT_SOAK_ROTATE-1}
            if [[ $rotate != 0 && $rotate != 1 ]]; then
                echo "GRAFT_SOAK_ROTATE must be 0 or 1" >&2
                exit 1
            fi
            lab=m3
        fi
        limit="$((soak + 1800))s"
        ;;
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
    *) echo "Expected m1, namespace, pressure, m2, m3, endurance, zfscheck, group-restore, longhorn, workloads or scale" >&2; exit 1 ;;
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
telemetry=
if [[ -n ${GRAFT_TELEMETRY_DIR:-} ]]; then
    if (( soak == 0 )); then
        echo "GRAFT_TELEMETRY_DIR requires the endurance lab" >&2
        exit 1
    fi
    telemetry=$(mktemp -d "$GRAFT_TELEMETRY_DIR/graft.XXXXXXXX")
    echo "Saving pressure samples in $telemetry" >&2
fi
work=$(mktemp -d)
# Reuse M0's guarded Linux installer. It accepts only newly created graft-m0-* guests.
vm="graft-m0-$lab-$(basename "$work" | tr -dc '[:alnum:]' | tr '[:upper:]' '[:lower:]')"
created=false
host_sampler=
guest_sampler=
cleanup() {
    if [[ -n $host_sampler ]]; then kill "$host_sampler" 2>/dev/null || true; fi
    if [[ -n $guest_sampler ]]; then kill "$guest_sampler" 2>/dev/null || true; fi
    for program in "${programs[@]}"; do
        if [[ -f "$work/$program" ]]; then rm "$work/$program"; fi
    done
    rmdir "$work"
    if "$created"; then limactl delete --force "$vm" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

if [[ $lab != zfscheck ]]; then
    for program in "${programs[@]}"; do
        package="./cmd/$program"
        if [[ $program == scale ]]; then package=./tools/scale; fi
        CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags='-s -w' -o "$work/$program" "$package"
    done
    files+=(-C "$work" "${programs[@]}")
fi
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
COPYFILE_DISABLE=1 tar --no-xattrs -cf - "${files[@]}" |
    "${guest[@]}" sudo tar --exclude='._*' --no-same-owner -xf - -C graft-lab
if [[ -n $telemetry ]]; then
    python3 -B tools/telemetry/sample.py --seconds "$((soak + 1800))" >"$telemetry/host.jsonl" &
    host_sampler=$!
    "${guest[@]}" python3 -B graft-lab/tools/telemetry/sample.py --seconds "$((soak + 1800))" >"$telemetry/guest.jsonl" &
    guest_sampler=$!
fi
if [[ $lab == zfscheck ]]; then
    limactl shell --workdir=/tmp/graft-lab "$vm" sudo timeout "$limit" \
        python3 -B tools/zfscheck/run.py --cycles "$cycles" --interval 240 --rotate-every 120
elif [[ $lab == group-restore ]]; then
    "${guest[@]}" sudo timeout 10m bash -ec 'cd graft-lab; bash tools/group-restore/install.sh; bash tools/group-restore/check.sh'
else
    "${guest[@]}" sudo timeout "$limit" env GRAFT_SCALE_GIB="$size" GRAFT_WORKLOAD_ROUNDS="$rounds" \
        GRAFT_SOAK_SECONDS="$soak" GRAFT_SOAK_ROTATE="$rotate" bash "graft-lab/tools/$lab/run.sh"
fi
if [[ -n $telemetry ]]; then
    if [[ ! -s $telemetry/host.jsonl || ! -s $telemetry/guest.jsonl ]] || ! kill -0 "$host_sampler" "$guest_sampler"; then
        echo "Incomplete endurance telemetry in $telemetry" >&2
        exit 1
    fi
fi
