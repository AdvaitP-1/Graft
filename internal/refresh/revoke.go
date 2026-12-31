package refresh

import (
	"context"
	"errors"
	"fmt"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/publication"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Revoke cuts off access even when the manager is offline. The branch
// finalizer retains responsibility for credentials, network policy and storage.
func (r Runner) Revoke(ctx context.Context, uid string) error {
	if uid == "" || r.PreviewNamespace == "" || r.PreviewNamespace == r.Template.Namespace {
		return errors.New("revocation requires a snapshot UID and distinct preview namespace")
	}
	t, err := r.template(ctx)
	if err != nil {
		return err
	}
	if err := publication.Revoke(ctx, r.Client, t, uid); err != nil {
		return err
	}
	var ref string
	if g := t.Status.Active; g != nil && g.SnapshotUID == uid {
		ref = g.SnapshotRef
	}
	for _, g := range t.Status.Previous {
		if g.SnapshotUID == uid {
			ref = g.SnapshotRef
		}
	}
	if ref == "" {
		return errors.New("revoked generation missing snapshot reference")
	}
	return wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		return r.disconnectPins(ctx, t, uid, ref)
	})
}

func (r Runner) disconnectPins(ctx context.Context, t *graft.DatabaseTemplate, uid, ref string) (bool, error) {
	pending := false
	var failures []error
	err := publication.WalkPins(ctx, r.Client, r.PreviewNamespace, func(b *graft.DatabaseBranch) {
		if b.Status.SnapshotUID != uid {
			return
		}
		if !b.Status.Managed || b.Spec.TemplateRef != t.Name || b.Status.TemplateUID != string(t.UID) ||
			b.Status.SnapshotRef != ref || b.UID == "" {
			failures = append(failures, fmt.Errorf("inconsistent pin for branch %s", b.Name))
			return
		}
		for _, obj := range []client.Object{&core.Service{}, &core.Pod{}} {
			waiting, err := r.disconnect(ctx, b.UID, obj)
			pending = pending || waiting
			if err != nil {
				failures = append(failures, err)
			}
		}
	})
	return !pending, errors.Join(append(failures, err)...)
}

func (r Runner) disconnect(ctx context.Context, owner types.UID, obj client.Object) (bool, error) {
	key := client.ObjectKey{Namespace: r.Template.Namespace, Name: "graft-" + string(owner)}
	if err := r.Get(ctx, key, obj); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	uid, version := obj.GetUID(), obj.GetResourceVersion()
	if uid == "" || version == "" || obj.GetLabels()["graft.dev/branch-uid"] != string(owner) {
		return false, fmt.Errorf("refusing to remove foreign %T %s", obj, key)
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return true, nil
	}
	err := r.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &version})
	if apierrors.IsConflict(err) {
		return true, nil
	}
	return true, client.IgnoreNotFound(err)
}
