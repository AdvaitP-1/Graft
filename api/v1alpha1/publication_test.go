//go:build envtest

package v1alpha1_test

import (
	"context"
	"testing"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/publication"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// envtest has no CSI driver. Only the snapshot read is synthetic.
type publicationClient struct {
	client.Client
	snapshot *snapshotv1.VolumeSnapshot
}

func (c publicationClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if snap, ok := obj.(*snapshotv1.VolumeSnapshot); ok && key == client.ObjectKeyFromObject(c.snapshot) {
		c.snapshot.DeepCopyInto(snap)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func testManagedTemplate(t *testing.T, c client.Client) {
	ctx := t.Context()
	template := &graft.DatabaseTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "managed-pg", Namespace: "default"},
		Spec:       graft.DatabaseTemplateSpec{Managed: true, StorageClassName: "graft-zfs"},
	}
	for _, spec := range []graft.DatabaseTemplateSpec{
		{StorageClassName: "graft-zfs"},
		{Managed: true, StorageClassName: "graft-zfs", SnapshotRef: "golden"},
		{Managed: true, StorageClassName: "graft-zfs", SnapshotUID: "01932a40-40f1-7433-901e-8921fd2e432c"},
		{Managed: true, StorageClassName: "graft-zfs", SnapshotRef: "golden", SnapshotUID: "01932a40-40f1-7433-901e-8921fd2e432c"},
	} {
		obj := template.DeepCopy()
		obj.Spec = spec
		if err := c.Create(ctx, obj, client.DryRunAll); !apierrors.IsInvalid(err) {
			t.Fatalf("accepted ambiguous spec %+v: %v", spec, err)
		}
	}
	if err := c.Create(ctx, template); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	invalid := template.DeepCopy()
	invalid.Status.Active = &graft.SnapshotGeneration{
		SnapshotRef: "old", SnapshotUID: "01932a40-40f1-7433-901e-8921fd2e432c", PublishedAt: now, ExpiresAt: now,
	}
	if err := c.Status().Update(ctx, invalid); !apierrors.IsInvalid(err) {
		t.Fatalf("accepted empty publication window: %v", err)
	}

	candidates := []metav1.ObjectMeta{
		{Name: "one", Namespace: "default", UID: "01932a40-40f1-7433-901e-8921fd2e432c"},
		{Name: "two", Namespace: "default", UID: "9af5f487-5d03-4c01-87e7-ec22d777c0b7"},
	}
	results := make(chan error, len(candidates))
	for _, candidate := range candidates {
		snap := &snapshotv1.VolumeSnapshot{ObjectMeta: candidate, Status: &snapshotv1.VolumeSnapshotStatus{
			ReadyToUse: new(true), BoundVolumeSnapshotContentName: new("content-" + candidate.Name), RestoreSize: new(resource.MustParse("1Gi")),
		}}
		go func() {
			results <- publication.Publish(ctx, publicationClient{c, snap}, template, snap, time.Now().Add(time.Hour))
		}()
	}
	wins := 0
	for range candidates {
		if err := <-results; err == nil {
			wins++
		} else if !apierrors.IsConflict(err) {
			t.Errorf("unexpected publication error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("expected one successful publication, got %d", wins)
	}
	key := client.ObjectKeyFromObject(template)
	if err := c.Get(ctx, key, template); err != nil {
		t.Fatal(err)
	}
	head := template.Status.Active
	if head == nil || len(template.Status.Previous) != 0 {
		t.Fatalf("publication race corrupted history: %+v", template.Status)
	}
	for name, change := range map[string]func(*graft.DatabaseTemplateStatus){
		"revoked head":   func(s *graft.DatabaseTemplateStatus) { s.Active.Revoked = true },
		"duplicate head": func(s *graft.DatabaseTemplateStatus) { s.Previous = []graft.SnapshotGeneration{*s.Active} },
	} {
		obj := template.DeepCopy()
		change(&obj.Status)
		if err := c.Status().Update(ctx, obj); !apierrors.IsInvalid(err) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := publication.Revoke(ctx, c, template, head.SnapshotUID); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, template); err != nil {
		t.Fatal(err)
	}
	if template.Status.Active != nil || len(template.Status.Previous) != 1 || !template.Status.Previous[0].Revoked {
		t.Fatal("active generation was not revoked")
	}
}
