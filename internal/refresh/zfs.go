package refresh

import (
	"context"
	"fmt"
	"strings"
	"time"

	snapshot "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const snapshotBarrierKey = "graft.dev/zfs-snapshot"

func (b build) zfsSnapshot(ctx context.Context, key client.ObjectKey) (*unstructured.Unstructured, error) {
	var obj unstructured.Unstructured
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "zfs.openebs.io", Version: "v1", Kind: "ZFSSnapshot"})
	err := b.Get(ctx, key, &obj)
	return &obj, err
}

// The source PVC outlives the VolumeSnapshot. Record the backend identity on it
// so a later sweep can resume even after the Kubernetes snapshot is gone.
func (b *build) snapshotBarrier(ctx context.Context) (client.ObjectKey, error) {
	var none client.ObjectKey
	source := client.ObjectKey{Namespace: b.template.Namespace, Name: b.name}
	var base core.PersistentVolumeClaim
	if err := b.Get(ctx, source, &base); err != nil {
		return none, client.IgnoreNotFound(err)
	}
	if !b.owned(&base, false, b.baseUID) {
		return none, fmt.Errorf("refusing to remove foreign base claim %s", source)
	}
	b.baseUID = string(base.UID)
	if record := base.Annotations[snapshotBarrierKey]; record != "" {
		return b.recoverBarrier(source, record)
	}
	if b.ZFSNamespace == "" {
		return none, nil
	}

	var snap snapshot.VolumeSnapshot
	if err := b.Get(ctx, source, &snap); err != nil {
		return none, client.IgnoreNotFound(err)
	}
	if !b.owned(&snap, false, b.snapshotUID) || snap.Spec.Source.PersistentVolumeClaimName == nil || *snap.Spec.Source.PersistentVolumeClaimName != b.name {
		return none, fmt.Errorf("unexpected snapshot for source %s", source)
	}
	b.snapshotUID = string(snap.UID)
	return b.recordBarrier(ctx, &base, snap.Status)
}

func (b *build) recoverBarrier(source client.ObjectKey, record string) (client.ObjectKey, error) {
	ns, name, _ := strings.Cut(record, "/")
	uid, ok := strings.CutPrefix(name, "snapshot-")
	if ns == "" || ns != b.ZFSNamespace || !ok || uid == "" || strings.Contains(uid, "/") ||
		(b.snapshotUID != "" && uid != b.snapshotUID) {
		return client.ObjectKey{}, fmt.Errorf("inconsistent ZFS recovery record for %s", source)
	}
	b.snapshotUID = uid
	return client.ObjectKey{Namespace: ns, Name: name}, nil
}

func (b build) recordBarrier(ctx context.Context, base *core.PersistentVolumeClaim, status *snapshot.VolumeSnapshotStatus) (client.ObjectKey, error) {
	var none client.ObjectKey
	key := client.ObjectKey{Namespace: b.ZFSNamespace, Name: "snapshot-" + b.snapshotUID}
	driver, err := b.zfsSnapshot(ctx, key)
	if err != nil {
		ready := status != nil && status.ReadyToUse != nil && *status.ReadyToUse
		if apierrors.IsNotFound(err) && !ready {
			return none, nil
		}
		return none, fmt.Errorf("check ZFS snapshot %s: %w", key, err)
	}
	if base.Spec.VolumeName == "" || driver.GetLabels()["openebs.io/persistent-volume"] != base.Spec.VolumeName {
		return none, fmt.Errorf("ZFS snapshot %s does not match source %s", key, client.ObjectKeyFromObject(base))
	}
	patch := client.MergeFromWithOptions(base.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if base.Annotations == nil {
		base.Annotations = make(map[string]string)
	}
	base.Annotations[snapshotBarrierKey] = key.String()
	if err := b.Patch(ctx, base, patch); err != nil {
		return none, fmt.Errorf("record ZFS snapshot %s: %w", key, err)
	}
	return key, nil
}

func (b build) waitForReclamation(ctx context.Context, key client.ObjectKey) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := b.zfsSnapshot(ctx, key)
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	})
	if err != nil {
		return fmt.Errorf("waiting for ZFS snapshot %s to be reclaimed: %w", key, err)
	}
	return nil
}
