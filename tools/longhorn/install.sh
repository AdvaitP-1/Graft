#!/usr/bin/env bash
set -euo pipefail
[[ -f /var/tmp/graft-vdev ]] || exit 1
settings=()
case "$(hostname)" in
    lima-graft-m0-longhorn-*)
        replicas=1
        class=graft-longhorn
        snapshot=groupsnapshot.storage.k8s.io
        kind=VolumeGroupSnapshotClass
        ;;
    lima-graft-m0-ha-*-server)
        replicas=2
        class=graft-ha
        snapshot=snapshot.storage.k8s.io
        kind=VolumeSnapshotClass
        settings+=(--set-string defaultSettings.disableSchedulingOnCordonedNode=false
                   --set-string defaultSettings.replicaSoftAntiAffinity=false
                   --set defaultSettings.replicaReplenishmentWaitInterval=20)
        ;;
    *) exit 1 ;;
esac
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
    --set persistence.defaultClass=false --set defaultSettings.defaultReplicaCount="$replicas" "${settings[@]}" \
    --set csi.volumeGroupSnapshotEnabled=true --set csi.allowControllerSecretAccess=false \
    --set csi.attacherReplicaCount="$replicas" --set csi.provisionerReplicaCount="$replicas" \
    --set csi.resizerReplicaCount="$replicas" --set csi.snapshotterReplicaCount="$replicas"
kubectl -n longhorn-system wait --for=create deployment/csi-snapshotter --timeout=180s
kubectl -n longhorn-system rollout status deployment/csi-snapshotter --timeout=120s
kubectl create -f - <<YAML
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: $class
provisioner: driver.longhorn.io
reclaimPolicy: Delete
volumeBindingMode: Immediate
parameters:
  numberOfReplicas: "$replicas"
  fsType: ext4
---
apiVersion: $snapshot/v1
kind: $kind
metadata:
  name: $class
driver: driver.longhorn.io
deletionPolicy: Delete
parameters:
  type: snap
YAML
