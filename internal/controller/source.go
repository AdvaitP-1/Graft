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

	if s.Managed {
		if !t.Spec.Managed || string(t.UID) != s.TemplateUID || !t.DeletionTimestamp.IsZero() || !approved(t.Status, s) {
			return nil, progress{}, errRevoked
		}
		return &t, progress{}, nil
	}
	if !t.DeletionTimestamp.IsZero() || t.Spec.Engine != "postgres" || t.UID == "" || t.Spec.StorageClassName == "" {
		return nil, failed("InvalidTemplate", "Template is deleting or unsupported"), nil
	}

	if s.TemplateUID != "" || s.SnapshotUID != "" {
		if t.Spec.Managed || s.TemplateUID != string(t.UID) || s.SnapshotUID != t.Spec.SnapshotUID ||
			(s.SnapshotRef != "" && s.SnapshotRef != t.Spec.SnapshotRef) {
			return nil, failed("TemplateChanged", "Template no longer matches the pinned source"), nil
		}
		// Static branches created before managed templates only recorded the UID.
		s.SnapshotRef = t.Spec.SnapshotRef
		return &t, progress{}, nil
	}

	name, uid := t.Spec.SnapshotRef, t.Spec.SnapshotUID
	if t.Spec.Managed {
		head := t.Status.Active
		if head == nil || head.Revoked {
			return nil, progress{"Pending", "NotPublished", "Waiting for an approved generation", retryInterval}, nil
		}
		now := r.now()
		if now.Before(head.PublishedAt.Time) || !now.Before(head.ExpiresAt.Time) {
			return nil, failed("GenerationStale", "Waiting for a fresh generation"), nil
		}
		name, uid = head.SnapshotRef, head.SnapshotUID
	}
	if name == "" || uid == "" {
		return nil, failed("InvalidTemplate", "Missing snapshot identity"), nil
	}
	s.TemplateUID, s.SnapshotRef, s.SnapshotUID, s.Managed = string(t.UID), name, uid, t.Spec.Managed
	return nil, progress{"Pending", "SourcePinned", "Checking the approved snapshot", time.Millisecond}, nil
}

// Expiry limits new pins. Revocation also removes existing descendants.
func approved(status graft.DatabaseTemplateStatus, pin *graft.DatabaseBranchStatus) bool {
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
	s := snapshot.Status
	if s != nil && s.Error != nil {
		return nil, nil, failed("SnapshotError", "The snapshot controller reported an error"), nil
	}
	if s == nil || s.ReadyToUse == nil || !*s.ReadyToUse {
		return nil, nil, progress{"Pending", "SnapshotNotReady", "Waiting for snapshot readiness", retryInterval}, nil
	}
	if s.BoundVolumeSnapshotContentName == nil || *s.BoundVolumeSnapshotContentName == "" ||
		s.RestoreSize == nil || s.RestoreSize.Sign() <= 0 {
		return nil, nil, failed("InvalidSnapshot", "Snapshot requires bound content and a positive restore size"), nil
	}

	return template, &snapshot, progress{}, nil
}
