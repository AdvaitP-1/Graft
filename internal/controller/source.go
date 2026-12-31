package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var errRevoked = errors.New("managed generation is no longer approved")

// The first pass persists the exact source before any runtime resources are created.
func (r *Reconciler) resolveTemplate(ctx context.Context, b *graft.DatabaseBranch) (*graft.DatabaseTemplate, progress, error) {
	s := &b.Status
	var t graft.DatabaseTemplate
	key := client.ObjectKey{Namespace: r.RuntimeNamespace, Name: b.Spec.TemplateRef}
	if err := r.Get(ctx, key, &t); err != nil {
		if apierrors.IsNotFound(err) {
			if s.Managed {
				return nil, progress{}, errRevoked
			}
			return nil, progress{"Pending", "TemplateNotFound", "Waiting for the approved template", retryInterval}, nil
		}
		return nil, progress{}, fmt.Errorf("read template: %w", err)
	}

	return r.checkTemplate(&t, s)
}

func (r *Reconciler) checkTemplate(t *graft.DatabaseTemplate, s *graft.DatabaseBranchStatus) (*graft.DatabaseTemplate, progress, error) {
	if s.Managed {
		if !approved(t, s) {
			return nil, progress{}, errRevoked
		}
		return t, progress{}, nil
	}
	if !t.DeletionTimestamp.IsZero() || t.Spec.Engine != "postgres" || t.UID == "" || t.Spec.StorageClassName == "" {
		return nil, failed("InvalidTemplate", "Template is deleting or unsupported"), nil
	}

	if s.TemplateUID != "" || s.SnapshotUID != "" {
		if !matchesStaticPin(t, s) {
			return nil, failed("TemplateChanged", "Template no longer matches the pinned source"), nil
		}
		// Static branches created before managed templates only recorded the UID.
		s.SnapshotRef = t.Spec.SnapshotRef
		return t, progress{}, nil
	}

	return nil, r.pinSource(t, s), nil
}

func matchesStaticPin(t *graft.DatabaseTemplate, s *graft.DatabaseBranchStatus) bool {
	return !t.Spec.Managed && s.TemplateUID == string(t.UID) && s.SnapshotUID == t.Spec.SnapshotUID &&
		(s.SnapshotRef == "" || s.SnapshotRef == t.Spec.SnapshotRef)
}

func (r *Reconciler) pinSource(t *graft.DatabaseTemplate, s *graft.DatabaseBranchStatus) progress {
	name, uid := t.Spec.SnapshotRef, t.Spec.SnapshotUID
	if t.Spec.Managed {
		head := t.Status.Active
		if head == nil || head.Revoked {
			return progress{"Pending", "NotPublished", "Waiting for an approved generation", retryInterval}
		}
		now := r.now()
		if now.Before(head.PublishedAt.Time) || !now.Before(head.ExpiresAt.Time) {
			return failed("GenerationStale", "Waiting for a fresh generation")
		}
		name, uid = head.SnapshotRef, head.SnapshotUID
	}
	if name == "" || uid == "" {
		return failed("InvalidTemplate", "Missing snapshot identity")
	}
	s.TemplateUID, s.SnapshotRef, s.SnapshotUID, s.Managed = string(t.UID), name, uid, t.Spec.Managed
	return progress{"Pending", "SourcePinned", "Checking the approved snapshot", time.Millisecond}
}

// Expiry limits new pins. Revocation also removes existing descendants.
func approved(t *graft.DatabaseTemplate, pin *graft.DatabaseBranchStatus) bool {
	if !t.Spec.Managed || string(t.UID) != pin.TemplateUID || !t.DeletionTimestamp.IsZero() {
		return false
	}
	status := &t.Status
	for _, g := range status.Previous {
		if g.SnapshotUID == pin.SnapshotUID {
			return !g.Revoked && g.SnapshotRef == pin.SnapshotRef
		}
	}
	g := status.Active
	return g != nil && !g.Revoked && g.SnapshotUID == pin.SnapshotUID && g.SnapshotRef == pin.SnapshotRef
}

func (r *Reconciler) resolveSource(ctx context.Context, b *graft.DatabaseBranch) (*graft.DatabaseTemplate, *snapshotv1.VolumeSnapshot, progress, error) {
	template, next, err := r.resolveTemplate(ctx, b)
	if template == nil {
		return nil, nil, next, err
	}
	var snapshot snapshotv1.VolumeSnapshot
	key := client.ObjectKey{Namespace: r.RuntimeNamespace, Name: b.Status.SnapshotRef}
	if err := r.Get(ctx, key, &snapshot); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, progress{"Pending", "SnapshotNotFound", "Waiting for the approved snapshot", retryInterval}, nil
		}
		return nil, nil, progress{}, fmt.Errorf("read snapshot: %w", err)
	}
	if !snapshot.DeletionTimestamp.IsZero() || string(snapshot.UID) != b.Status.SnapshotUID {
		return nil, nil, failed("SnapshotChanged", "Snapshot is deleting or its identity changed"), nil
	}
	if next := snapshotReadiness(snapshot.Status); next.phase != "" {
		return nil, nil, next, nil
	}
	return template, &snapshot, progress{}, nil
}

func snapshotReadiness(s *snapshotv1.VolumeSnapshotStatus) progress {
	if s != nil && s.Error != nil {
		return failed("SnapshotError", "The snapshot controller reported an error")
	}
	if s == nil || s.ReadyToUse == nil || !*s.ReadyToUse {
		return progress{"Pending", "SnapshotNotReady", "Waiting for snapshot readiness", retryInterval}
	}
	if s.BoundVolumeSnapshotContentName == nil || *s.BoundVolumeSnapshotContentName == "" ||
		s.RestoreSize == nil || s.RestoreSize.Sign() <= 0 {
		return failed("InvalidSnapshot", "Snapshot requires bound content and a positive restore size")
	}
	return progress{}
}
