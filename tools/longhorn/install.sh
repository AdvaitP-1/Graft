#!/usr/bin/env bash
set -euo pipefail
[[ $(hostname) == lima-graft-m0-longhorn-* && -f /var/tmp/graft-vdev ]] || exit 1
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
export DEBIAN_FRONTEND=noninteractive

bash tools/group-restore/install.sh --controller-only
apt-get install -y -qq open-iscsi nfs-common >/dev/null
modprobe iscsi_tcp
systemctl enable --now iscsid
version=1.13.1
curl -fsSL --retry 3 "https://github.com/longhorn/charts/releases/download/longhorn-$version/longhorn-$version.tgz" -o longhorn.tgz
echo '8f1fce6959cb6fd900213d56a2b9ae39764302bfc26f08df6e81d12c7f834f4d  longhorn.tgz' | sha256sum --check
helm install longhorn ./longhorn.tgz -n longhorn-system --create-namespace --wait --timeout 6m \
    --set persistence.defaultClass=false --set defaultSettings.defaultReplicaCount=1 \
    --set csi.volumeGroupSnapshotEnabled=true --set csi.allowControllerSecretAccess=false \
    --set csi.attacherReplicaCount=1 --set csi.provisionerReplicaCount=1 \
    --set csi.resizerReplicaCount=1 --set csi.snapshotterReplicaCount=1
kubectl -n longhorn-system wait --for=create deployment/csi-snapshotter --timeout=180s
kubectl -n longhorn-system rollout status deployment/csi-snapshotter --timeout=120s
kubectl create -f - <<'YAML'
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: graft-longhorn
provisioner: driver.longhorn.io
reclaimPolicy: Delete
volumeBindingMode: Immediate
parameters:
  numberOfReplicas: "1"
  fsType: ext4
---
apiVersion: groupsnapshot.storage.k8s.io/v1
kind: VolumeGroupSnapshotClass
metadata:
  name: graft-longhorn
driver: driver.longhorn.io
deletionPolicy: Delete
parameters:
  type: snap
YAML
