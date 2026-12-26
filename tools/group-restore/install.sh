#!/usr/bin/env bash
set -euo pipefail
[[ $(hostname) == lima-graft-m0-* && -f /var/tmp/graft-vdev ]] || exit 1
[[ $# == 0 || ( $# == 1 && ${1:-} == --controller-only ) ]] || exit 2
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
inventory=$(kubectl get pv,pvc,volumesnapshots,volumesnapshotcontents -A -o name)
[[ -z $inventory ]] || { echo "Expected a disposable M0 guest without volumes" >&2; exit 1; }

base=https://raw.githubusercontent.com/kubernetes-csi
snapshot=$base/external-snapshotter/v8.7.0
hostpath=$base/csi-driver-host-path/v1.19.0/deploy/kubernetes-1.35/hostpath

# OpenEBS bundles a controller that would race the v1 group controller.
kubectl -n openebs scale deployment zfs-zfs-localpv-controller --replicas=0
kubectl -n openebs rollout status deployment zfs-zfs-localpv-controller --timeout=60s
for kind in snapshot groupsnapshot; do
    for suffix in classes contents s; do
        kubectl apply --server-side --force-conflicts -f \
            "$snapshot/client/config/crd/$kind.storage.k8s.io_volume$kind$suffix.yaml"
    done
done
kubectl apply -f "$snapshot/deploy/kubernetes/snapshot-controller/rbac-snapshot-controller.yaml"
curl -fsSL "$snapshot/deploy/kubernetes/snapshot-controller/setup-snapshot-controller.yaml" |
    sed 's/snapshot-controller:v8.6.0/snapshot-controller:v8.7.0/;s/replicas: 2/replicas: 1/' |
    kubectl apply -f -

kubectl -n kube-system rollout status deployment/snapshot-controller --timeout=120s
if [[ ${1:-} == --controller-only ]]; then exit 0; fi

for sidecar in attacher/v4.13.0 provisioner/v6.4.0 resizer/v2.3.0; do
    kubectl apply -f "$base/external-$sidecar/deploy/kubernetes/rbac.yaml"
done
kubectl apply -f "$snapshot/deploy/kubernetes/csi-snapshotter/rbac-csi-snapshotter.yaml"
kubectl apply -f "$hostpath/csi-hostpath-driverinfo.yaml"
curl -fsSL "$hostpath/csi-hostpath-plugin.yaml" |
    sed 's/hostpathplugin:v1.18.0/hostpathplugin:v1.19.0/' |
    kubectl apply -f -
kubectl rollout status statefulset/csi-hostpathplugin --timeout=120s
