// Package publication updates a managed template with a single, resource-versioned status write.
package publication

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/inventory"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	ErrUncertain = errors.New("publication outcome unknown")
	ErrInUse     = errors.New("snapshot generation is still in use")
	errUnknown   = errors.New("unknown snapshot generation")
)

const maxHistory = 128

func validate(t *graft.DatabaseTemplate) error {
	if !t.Spec.Managed || t.Spec.SnapshotRef != "" || t.Spec.SnapshotUID != "" ||
		t.UID == "" || t.ResourceVersion == "" || !t.DeletionTimestamp.IsZero() {
		return errors.New("expected an existing managed template")
	}
	return nil
}

func previous(t *graft.DatabaseTemplate, uid string) int {
	return slices.IndexFunc(t.Status.Previous, func(g graft.SnapshotGeneration) bool {
		return g.SnapshotUID == uid
	})
}

// Publish uses the template read before the build. A conflicting publication must
// invalidate that build, not be retried with a newer template version.
func Publish(ctx context.Context, c client.Client, t *graft.DatabaseTemplate, snap *snapshotv1.VolumeSnapshot, expiresAt time.Time) error {
	if err := validate(t); err != nil {
		return err
	}
	if err := verifySnapshot(ctx, c, t.Namespace, snap); err != nil {
		return err
	}

	now := time.Now().UTC().Truncate(time.Second)
	expiresAt = expiresAt.UTC().Truncate(time.Second)
	if !expiresAt.After(now) {
		return errors.New("snapshot generation already expired")
	}
	next := t.DeepCopy()
	if next.Status.Active != nil {
		next.Status.Previous = append(next.Status.Previous, *next.Status.Active)
	}
	// Reserve one slot so revocation can always move the head into history.
	if len(next.Status.Previous) >= maxHistory {
		return errors.New("template history full, retire unused snapshots before publishing")
	}
	for _, g := range next.Status.Previous {
		if g.SnapshotUID == string(snap.UID) || g.SnapshotRef == snap.Name {
			return errors.New("snapshot generation names and UIDs must be unique")
		}
	}
	next.Status.Active = &graft.SnapshotGeneration{
		SnapshotRef: snap.Name, SnapshotUID: string(snap.UID),
		PublishedAt: metav1.NewTime(now), ExpiresAt: metav1.NewTime(expiresAt),
	}
	err := c.Status().Update(ctx, next)
	if err != nil && !apierrors.IsConflict(err) {
		return fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	return err
}

func verifySnapshot(ctx context.Context, c client.Reader, namespace string, snap *snapshotv1.VolumeSnapshot) error {
	if snap.Namespace != namespace || snap.Name == "" || snap.UID == "" ||
		snap.Status == nil || snap.Status.BoundVolumeSnapshotContentName == nil || *snap.Status.BoundVolumeSnapshotContentName == "" {
		return errors.New("expected a bound snapshot in the template namespace")
	}
	var current snapshotv1.VolumeSnapshot
	if err := c.Get(ctx, client.ObjectKeyFromObject(snap), &current); err != nil {
		return err
	}
	if current.UID != snap.UID || !current.DeletionTimestamp.IsZero() || !restorable(current.Status, *snap.Status.BoundVolumeSnapshotContentName) {
		return errors.New("snapshot changed or cannot be restored")
	}
	return nil
}

func restorable(s *snapshotv1.VolumeSnapshotStatus, content string) bool {
	return s != nil && s.Error == nil && s.ReadyToUse != nil && *s.ReadyToUse &&
		s.BoundVolumeSnapshotContentName != nil && *s.BoundVolumeSnapshotContentName == content &&
		s.RestoreSize != nil && s.RestoreSize.Sign() > 0
}

func Revoke(ctx context.Context, c client.Client, t *graft.DatabaseTemplate, uid string) error {
	if err := validate(t); err != nil {
		return err
	}
	next := t.DeepCopy()
	if g := next.Status.Active; g != nil && g.SnapshotUID == uid {
		next.Status.Previous = append(next.Status.Previous, *g)
		next.Status.Active = nil
	}
	i := previous(next, uid)
	if i < 0 {
		return errUnknown
	}
	if next.Status.Previous[i].Revoked {
		return nil
	}
	next.Status.Previous[i].Revoked = true
	return c.Status().Update(ctx, next)
}

// Pinned returns one consistent inventory, including requests still being finalized.
func Pinned(ctx context.Context, c client.Reader, t *graft.DatabaseTemplate, previewNamespace string) (map[string]bool, error) {
	if err := validate(t); err != nil {
		return nil, err
	}
	if previewNamespace == "" || previewNamespace == t.Namespace {
		return nil, errors.New("expected a distinct preview namespace")
	}
	pins := make(map[string]bool)
	if g := t.Status.Active; g != nil {
		pins[g.SnapshotUID] = true
	}
	if len(t.Status.Previous) == 0 {
		return pins, nil
	}
	err := WalkPins(ctx, c, previewNamespace, func(b *graft.DatabaseBranch) {
		pins[b.Status.SnapshotUID] = true
	})
	if err != nil {
		return nil, err
	}
	return pins, nil
}

// WalkPins includes terminating branches and reads a single paginated inventory.
func WalkPins(ctx context.Context, c client.Reader, previewNamespace string, visit func(*graft.DatabaseBranch)) error {
	if previewNamespace == "" {
		return errors.New("expected a preview namespace")
	}
	return inventory.Walk(ctx, c, func(branches *graft.DatabaseBranchList) error {
		for i := range branches.Items {
			if branch := &branches.Items[i]; branch.Status.SnapshotUID != "" {
				visit(branch)
			}
		}
		return nil
	}, client.InNamespace(previewNamespace))
}

// Retire forgets a previous generation only after both its branches and snapshot are gone.
func Retire(ctx context.Context, c client.Client, t *graft.DatabaseTemplate, uid, previewNamespace string) error {
	pins, err := Pinned(ctx, c, t, previewNamespace)
	if err != nil {
		return err
	}
	if pins[uid] {
		return ErrInUse
	}
	i := previous(t, uid)
	if i < 0 {
		return errUnknown
	}
	key := client.ObjectKey{Namespace: t.Namespace, Name: t.Status.Previous[i].SnapshotRef}
	var snapshot snapshotv1.VolumeSnapshot
	if err := c.Get(ctx, key, &snapshot); err == nil {
		if string(snapshot.UID) == uid {
			return ErrInUse
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	next := t.DeepCopy()
	next.Status.Previous = slices.Delete(next.Status.Previous, i, i+1)
	return c.Status().Update(ctx, next)
}
