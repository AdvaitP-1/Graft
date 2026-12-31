package publication

import (
	"context"
	"errors"
	"testing"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/scheme"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func candidate(name string) *snapshotv1.VolumeSnapshot {
	size := resource.MustParse("1Gi")
	return &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "runtime", UID: types.UID(name + "-uid")},
		Status: &snapshotv1.VolumeSnapshotStatus{
			ReadyToUse: new(true), RestoreSize: &size, BoundVolumeSnapshotContentName: new("content-" + name),
		},
	}
}

func setup(t *testing.T, objects ...client.Object) (client.Client, *graft.DatabaseTemplate) {
	t.Helper()
	template := &graft.DatabaseTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "postgres", Namespace: "runtime", UID: "template-uid"},
		Spec:       graft.DatabaseTemplateSpec{Managed: true, StorageClassName: "graft-zfs", Engine: "postgres"},
	}
	registry, err := scheme.New()
	if err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(registry).WithStatusSubresource(template).WithObjects(append(objects, template)...).Build()
	read(t, c, template)
	return c, template
}

func read(t *testing.T, c client.Client, template *graft.DatabaseTemplate) {
	t.Helper()
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(template), template); err != nil {
		t.Fatal(err)
	}
}

func TestPublishRejectsUnrestorableSnapshots(t *testing.T) {
	for name, change := range map[string]func(s *snapshotv1.VolumeSnapshot){
		"wrong namespace": func(s *snapshotv1.VolumeSnapshot) { s.Namespace = "elsewhere" },
		"changed uid":     func(s *snapshotv1.VolumeSnapshot) { s.UID = "replacement" },
		"unreported":      func(s *snapshotv1.VolumeSnapshot) { s.Status = nil },
		"rebound":         func(s *snapshotv1.VolumeSnapshot) { s.Status.BoundVolumeSnapshotContentName = new("other-content") },
		"unbound":         func(s *snapshotv1.VolumeSnapshot) { s.Status.BoundVolumeSnapshotContentName = nil },
		"pending":         func(s *snapshotv1.VolumeSnapshot) { s.Status.ReadyToUse = new(false) },
		"failed":          func(s *snapshotv1.VolumeSnapshot) { s.Status.Error = &snapshotv1.VolumeSnapshotError{} },
		"empty":           func(s *snapshotv1.VolumeSnapshot) { s.Status.RestoreSize = nil },
		"deleting": func(s *snapshotv1.VolumeSnapshot) {
			s.DeletionTimestamp = new(metav1.Now())
			s.Finalizers = []string{"example.dev/hold"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := candidate("next")
			actual := s.DeepCopy()
			change(actual)
			c, template := setup(t, actual)
			if err := Publish(t.Context(), c, template, s, time.Now().Add(time.Hour)); err == nil || errors.Is(err, ErrUncertain) {
				t.Fatalf("expected definitive rejection, got %v", err)
			}
			read(t, c, template)
			if template.Status.Active != nil {
				t.Fatal("head changed")
			}
		})
	}
}

func TestPublishRequiresPreviouslyObservedBinding(t *testing.T) {
	s := candidate("next")
	c, template := setup(t, s.DeepCopy())
	s.Status.BoundVolumeSnapshotContentName = nil
	err := Publish(t.Context(), c, template, s, time.Now().Add(time.Hour))
	if err == nil || errors.Is(err, ErrUncertain) {
		t.Fatalf("expected rejection before status update, got %v", err)
	}
	read(t, c, template)
	if template.Status.Active != nil {
		t.Fatal("published a binding absent from the verified candidate")
	}
}

func TestPublicationPreservesPreviousGenerationUntilReleased(t *testing.T) {
	ctx := t.Context()
	one, two := candidate("one"), candidate("two")
	uid := string(one.UID)
	branch := &graft.DatabaseBranch{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-42", Namespace: "preview", Finalizers: []string{"graft.dev/branch-cleanup"}},
		Status:     graft.DatabaseBranchStatus{SnapshotUID: uid},
	}
	c, template := setup(t, one, two, branch)
	expires := time.Now().Add(time.Hour)
	if err := Publish(ctx, c, template, one, expires); err != nil {
		t.Fatal(err)
	}
	if err := Publish(ctx, c, template, two, expires); !apierrors.IsConflict(err) || errors.Is(err, ErrUncertain) {
		t.Fatalf("stale build: %v", err)
	}
	read(t, c, template)
	if err := Publish(ctx, c, template, two, time.Now()); err == nil {
		t.Fatal("published stale generation")
	}
	if err := Retire(ctx, c, template, uid, "preview"); !errors.Is(err, ErrInUse) {
		t.Fatalf("retired active snapshot: %v", err)
	}
	if err := Publish(ctx, c, template, two, expires); err != nil {
		t.Fatal(err)
	}
	read(t, c, template)
	if err := Revoke(ctx, c, template, uid); err != nil {
		t.Fatal(err)
	}
	read(t, c, template)
	if template.Status.Active.SnapshotRef != two.Name || len(template.Status.Previous) != 1 || !template.Status.Previous[0].Revoked {
		t.Fatalf("revocation changed wrong generation: %+v", template.Status)
	}
	if err := Publish(ctx, c, template, one, expires); err == nil {
		t.Fatal("republished revoked generation")
	}
	if err := c.Delete(ctx, branch); err != nil {
		t.Fatal(err)
	}
	if pins, err := Pinned(ctx, c, template, "preview"); !pins[uid] || err != nil {
		t.Fatalf("lost terminating pin: %v, %v", pins, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(branch), branch); err != nil {
		t.Fatal(err)
	}
	branch.Finalizers = nil
	if err := c.Update(ctx, branch); err != nil {
		t.Fatal(err)
	}
	if err := Retire(ctx, c, template, uid, "preview"); !errors.Is(err, ErrInUse) {
		t.Fatalf("retired before snapshot disappeared: %v", err)
	}
	if err := c.Delete(ctx, one); err != nil {
		t.Fatal(err)
	}
	if err := Retire(ctx, c, template, uid, "preview"); err != nil {
		t.Fatal(err)
	}
	read(t, c, template)
	if template.Status.Active.SnapshotUID != string(two.UID) || len(template.Status.Previous) != 0 {
		t.Fatalf("retirement: %+v", template.Status)
	}
}

func TestRevocationAlwaysHasRoom(t *testing.T) {
	s := candidate("next")
	c, template := setup(t, s)
	template.Status.Active = &graft.SnapshotGeneration{SnapshotRef: "active", SnapshotUID: "current"}
	template.Status.Previous = make([]graft.SnapshotGeneration, maxHistory-1)
	if err := c.Status().Update(t.Context(), template); err != nil {
		t.Fatal(err)
	}
	if err := Publish(t.Context(), c, template, s, time.Now().Add(time.Hour)); err == nil {
		t.Fatal("truncated full history")
	}
	if err := Revoke(t.Context(), c, template, "current"); err != nil {
		t.Fatal(err)
	}
	read(t, c, template)
	if template.Status.Active != nil || len(template.Status.Previous) != maxHistory || !template.Status.Previous[maxHistory-1].Revoked {
		t.Fatal("could not revoke with full history")
	}
}

type branchInventory struct {
	client.Reader
	nextError error
}

func (p branchInventory) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	options := (&client.ListOptions{}).ApplyOptions(opts)
	if options.Namespace != "preview" || options.Limit <= 0 {
		return errors.New("unbounded inventory")
	}
	branches := list.(*graft.DatabaseBranchList)
	switch options.Continue {
	case "":
		branches.Continue = "next"
		branches.Items = []graft.DatabaseBranch{{Status: graft.DatabaseBranchStatus{SnapshotUID: "first"}}}
	case "next":
		if p.nextError != nil {
			return p.nextError
		}
		branches.Items = []graft.DatabaseBranch{{Status: graft.DatabaseBranchStatus{SnapshotUID: "last"}}}
	default:
		return errors.New("unexpected continuation")
	}
	return nil
}

func TestPinnedUsesCompleteInventory(t *testing.T) {
	_, template := setup(t)
	template.Status.Previous = []graft.SnapshotGeneration{{SnapshotUID: "last"}}
	pins, err := Pinned(t.Context(), branchInventory{}, template, "preview")
	if err != nil || !pins["first"] || !pins["last"] {
		t.Fatalf("missing pin: %v %v", pins, err)
	}
	unavailable := errors.New("second page failed")
	pins, err = Pinned(t.Context(), branchInventory{nextError: unavailable}, template, "preview")
	if !errors.Is(err, unavailable) || pins != nil {
		t.Fatalf("partial inventory: %v %v", pins, err)
	}
}
