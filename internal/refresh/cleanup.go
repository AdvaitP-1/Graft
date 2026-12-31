package refresh

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/inventory"
	"github.com/AdvaitP-1/Graft/internal/publication"
	snapshot "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (b build) owned(obj client.Object, check bool, expectedUID string) bool {
	expected := b.metadata(check)
	labels := obj.GetLabels()
	return obj.GetUID() != "" && obj.GetResourceVersion() != "" &&
		labels[templateLabel] == expected.Labels[templateLabel] && labels[stageLabel] == expected.Labels[stageLabel] &&
		(expectedUID == "" || string(obj.GetUID()) == expectedUID)
}

func (b build) remove(ctx context.Context, obj client.Object, check bool, expectedUID string) error {
	meta := b.metadata(check)
	key := client.ObjectKey{Namespace: meta.Namespace, Name: meta.Name}
	return wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		if err := b.Get(ctx, key, obj); err != nil {
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		}
		uid, version := obj.GetUID(), obj.GetResourceVersion()
		if !b.owned(obj, check, expectedUID) {
			return false, fmt.Errorf("refusing to remove foreign %T %s", obj, key)
		}
		expectedUID = string(uid)
		if obj.GetDeletionTimestamp() != nil {
			return false, nil
		}
		err := b.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &version})
		if apierrors.IsConflict(err) {
			// Recheck ownership at the new version without changing the pinned UID.
			return false, nil
		}
		return false, client.IgnoreNotFound(err)
	})
}

func (b build) destroy(ctx context.Context) error {
	for _, item := range []struct {
		object client.Object
		check  bool
		uid    string
	}{
		{&core.Pod{}, true, b.verifyUID}, {&core.Pod{}, false, b.importUID},
		{&core.PersistentVolumeClaim{}, true, b.restoreUID},
	} {
		if err := b.remove(ctx, item.object, item.check, item.uid); err != nil {
			return err
		}
	}
	barrier, err := b.snapshotBarrier(ctx)
	if err != nil {
		return err
	}
	if err := b.remove(ctx, &snapshot.VolumeSnapshot{}, false, b.snapshotUID); err != nil {
		return err
	}
	if barrier.Name != "" {
		if err := b.waitForReclamation(ctx, barrier); err != nil {
			return err
		}
	}
	return b.remove(ctx, &core.PersistentVolumeClaim{}, false, b.baseUID)
}

// Collect retains the source PVC with its snapshot until the last pinned branch is gone.
func (r Runner) Collect(ctx context.Context) error {
	t, err := r.template(ctx)
	if err != nil {
		return err
	}
	pins, err := publication.Pinned(ctx, r.Client, t, r.PreviewNamespace)
	if err != nil {
		return err
	}
	for _, g := range t.Status.Previous {
		if pins[g.SnapshotUID] {
			continue
		}
		b := build{Runner: r, template: t, name: g.SnapshotRef, snapshotUID: g.SnapshotUID}
		if err := b.destroy(ctx); err != nil {
			return err
		}
		if err := publication.Retire(ctx, r.Client, t, g.SnapshotUID, r.PreviewNamespace); err != nil {
			return err
		}
		old := t.UID
		t, err = r.template(ctx)
		if err != nil {
			return err
		}
		if old != t.UID {
			return errors.New("template replaced during collection")
		}
	}
	return r.sweep(ctx, t)
}

// The first PVC is the recovery record for builds interrupted before publication.
func (r Runner) sweep(ctx context.Context, t *graft.DatabaseTemplate) error {
	known := map[string]bool{}
	if head := t.Status.Active; head != nil {
		known[head.SnapshotRef] = true
	}
	for _, g := range t.Status.Previous {
		known[g.SnapshotRef] = true
	}
	return inventory.Walk(ctx, r.Client, func(claims *core.PersistentVolumeClaimList) error {
		for _, pvc := range claims.Items {
			if !strings.HasPrefix(pvc.Name, "graft-gen-") || known[pvc.Name] || pvc.CreationTimestamp.IsZero() || time.Since(pvc.CreationTimestamp.Time) < 2*buildLimit {
				continue
			}
			current, err := r.template(ctx)
			if err != nil {
				return err
			}
			if current.UID != t.UID || current.ResourceVersion != t.ResourceVersion {
				return errors.New("template changed during orphan sweep")
			}
			b := build{Runner: r, template: t, name: pvc.Name, baseUID: string(pvc.UID)}
			if err := b.destroy(ctx); err != nil {
				return err
			}
		}
		return nil
	}, client.InNamespace(t.Namespace), client.MatchingLabels{templateLabel: string(t.UID), stageLabel: "build"})
}
