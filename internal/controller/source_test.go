package controller

import (
	"context"
	"testing"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func managedSource(now time.Time) (*graft.DatabaseTemplate, *snapshotv1.VolumeSnapshot) {
	template, snap := approvedSource()
	template.Spec.Managed = true
	template.Spec.SnapshotRef, template.Spec.SnapshotUID = "", ""
	template.Status.Active = &graft.SnapshotGeneration{
		SnapshotRef: snap.Name, SnapshotUID: string(snap.UID),
		PublishedAt: metav1.NewTime(now), ExpiresAt: metav1.NewTime(now.Add(time.Minute)),
	}
	return template, snap
}

func TestNewBranchesRequireFreshGeneration(t *testing.T) {
	for name, change := range map[string]func(*graft.DatabaseTemplateStatus){
		"empty":   func(s *graft.DatabaseTemplateStatus) { s.Active = nil },
		"expired": func(s *graft.DatabaseTemplateStatus) { s.Active.ExpiresAt = s.Active.PublishedAt },
		"future":  func(s *graft.DatabaseTemplateStatus) { s.Active.PublishedAt = s.Active.ExpiresAt },
		"revoked": func(s *graft.DatabaseTemplateStatus) { s.Active.Revoked = true },
	} {
		t.Run(name, func(t *testing.T) {
			b := desiredBranch()
			now := b.CreationTimestamp.Time
			template, snap := managedSource(now)
			change(&template.Status)
			c := branchClient(t, b, template, snap)
			for range 3 {
				step(t, c, b, now)
			}
			if s := currentBranch(t, c, b).Status; s.SnapshotUID != "" || s.TemplateUID != "" || s.SnapshotRef != "" || s.SecretName != "" {
				t.Fatalf("pinned unapproved source: %+v", s)
			}
			var claims corev1.PersistentVolumeClaimList
			if err := c.List(t.Context(), &claims); err != nil || len(claims.Items) > 0 {
				t.Fatalf("unexpected storage: %v %v", claims.Items, err)
			}
		})
	}
}

func TestPinnedGenerationSurvivesRotationButNotRevocation(t *testing.T) {
	b := desiredBranch()
	now := b.CreationTimestamp.Time
	template, snap := managedSource(now)
	c := branchClient(t, b, template, snap)
	for range 2 {
		step(t, c, b, now)
	}
	pin := currentBranch(t, c, b).Status
	if !pin.Managed || pin.SnapshotUID != string(snap.UID) || pin.SnapshotRef != snap.Name {
		t.Fatalf("source not pinned: %+v", pin)
	}

	template.Status.Previous = []graft.SnapshotGeneration{*template.Status.Active}
	template.Status.Active.SnapshotRef = "next"
	template.Status.Active.SnapshotUID = "new-uid"
	template.Status.Active.ExpiresAt = metav1.NewTime(now.Add(time.Hour))
	if err := c.Update(t.Context(), template); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	step(t, c, b, now)
	key := client.ObjectKey{Namespace: "runtime", Name: resourceName(b)}
	var claim corev1.PersistentVolumeClaim
	if err := c.Get(t.Context(), key, &claim); err != nil {
		t.Fatal(err)
	}
	if claim.Spec.DataSource.Name != snap.Name {
		t.Fatalf("unexpected rebase to %q", claim.Spec.DataSource.Name)
	}
	markReady(t, c, key)
	step(t, c, b, now)
	if s := currentBranch(t, c, b).Status; s.Phase != "Ready" || s.SnapshotUID != string(snap.UID) {
		t.Fatalf("lost original pin: %+v", s)
	}

	template.Status.Previous[0].Revoked = true
	if err := c.Update(t.Context(), template); err != nil {
		t.Fatal(err)
	}
	step(t, c, b, now)
	assertAccessRemoved(t, c, b)
	if err := c.Get(t.Context(), key, &claim); err != nil {
		t.Fatalf("released volume before confirming writer removal: %v", err)
	}
	for range 3 {
		step(t, c, b, now)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(b), b); !apierrors.IsNotFound(err) {
		t.Fatalf("revoked branch still present: %v", err)
	}
	if err := c.Get(t.Context(), key, &claim); !apierrors.IsNotFound(err) {
		t.Fatalf("claim still present: %v", err)
	}
}

func assertAccessRemoved(t *testing.T, c client.Client, b *graft.DatabaseBranch) {
	t.Helper()
	key := client.ObjectKey{Namespace: "runtime", Name: resourceName(b)}
	for _, obj := range []client.Object{&corev1.Pod{}, &corev1.Service{}, &networking.NetworkPolicy{}} {
		if err := c.Get(t.Context(), key, obj); !apierrors.IsNotFound(err) {
			t.Errorf("still serving via %T: %v", obj, err)
		}
	}
	key.Namespace = b.Namespace
	if err := c.Get(t.Context(), key, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("access still present: %v", err)
	}
}

func TestRevocationDuringProvisioningBlocksCredentials(t *testing.T) {
	b := desiredBranch()
	now := b.CreationTimestamp.Time
	template, snap := managedSource(now)
	base := branchClient(t, b, template, snap)
	for range 3 {
		step(t, base, b, now)
	}
	markReady(t, base, client.ObjectKey{Namespace: "runtime", Name: resourceName(b)})
	c := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Pod); ok && template.Status.Active != nil {
				template.Status.Active = nil
				if err := c.Update(ctx, template); err != nil {
					t.Fatal(err)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	step(t, c, b, now)
	if currentBranch(t, c, b).DeletionTimestamp.IsZero() {
		t.Fatal("revocation did not begin teardown")
	}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: b.Namespace, Name: resourceName(b)}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("published credentials for a revoked source: %v", err)
	}
}

func TestLegacyStaticPinRestoresWithoutRebasing(t *testing.T) {
	b := desiredBranch()
	template, snap := approvedSource()
	b.Status.TemplateUID = string(template.UID)
	b.Status.SnapshotUID = string(snap.UID)
	c := branchClient(t, b, template, snap)
	for range 2 {
		step(t, c, b, b.CreationTimestamp.Time)
	}
	if s := currentBranch(t, c, b).Status; s.Managed || s.SnapshotRef != snap.Name || s.Phase != "Provisioning" {
		t.Fatalf("legacy pin: %+v", s)
	}
}

func TestStaticSourceDisappearanceStopsAccessAndPreservesData(t *testing.T) {
	for _, name := range []string{"template", "snapshot"} {
		t.Run(name, func(t *testing.T) {
			b := desiredBranch()
			template, snap := approvedSource()
			c := branchClient(t, b, template, snap)
			now := b.CreationTimestamp.Time
			for range 3 {
				step(t, c, b, now)
			}
			key := client.ObjectKey{Namespace: "runtime", Name: resourceName(b)}
			markReady(t, c, key)
			step(t, c, b, now)
			if currentBranch(t, c, b).Status.Phase != "Ready" {
				t.Fatal("writer not ready")
			}
			var source client.Object = template
			if name == "snapshot" {
				source = snap
			}
			if err := c.Delete(t.Context(), source); err != nil {
				t.Fatal(err)
			}
			step(t, c, b, now)
			if s := currentBranch(t, c, b).Status; s.Phase == "Ready" || s.Endpoint != "" || s.SnapshotUID != string(snap.UID) {
				t.Fatalf("unexpected status after source loss: %+v", s)
			}
			if err := c.Get(t.Context(), key, &corev1.PersistentVolumeClaim{}); err != nil {
				t.Fatalf("lost volume: %v", err)
			}
			assertAccessRemoved(t, c, b)
		})
	}
}

func TestSnapshotDisappearsDuringCredentialPublication(t *testing.T) {
	b := desiredBranch()
	template, snap := approvedSource()
	base := branchClient(t, b, template, snap)
	now := b.CreationTimestamp.Time
	for range 3 {
		step(t, base, b, now)
	}
	markReady(t, base, client.ObjectKey{Namespace: "runtime", Name: resourceName(b)})
	removed := false
	c := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Pod); ok && !removed {
				if err := c.Delete(ctx, snap); err != nil {
					t.Fatal(err)
				}
				removed = true
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			secret, ok := obj.(*corev1.Secret)
			if !ok || len(secret.Data) != 0 {
				t.Fatalf("unexpected creation during source loss: %T", obj)
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	step(t, c, b, now)
	if !removed || currentBranch(t, c, b).Status.Phase != "Failed" {
		t.Fatal("missed snapshot removal")
	}
	assertAccessRemoved(t, base, b)
}
