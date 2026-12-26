package refresh

import (
	"context"
	"errors"
	"testing"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func pinnedBranch(t *testing.T, r Runner, id, snapshot string) *graft.DatabaseBranch {
	t.Helper()
	b := &graft.DatabaseBranch{
		ObjectMeta: metav1.ObjectMeta{Name: id, UID: types.UID(id), Namespace: r.PreviewNamespace},
		Spec:       graft.DatabaseBranchSpec{TemplateRef: r.Template.Name},
		Status:     graft.DatabaseBranchStatus{Managed: true, TemplateUID: "template", SnapshotRef: "gen-" + snapshot, SnapshotUID: snapshot},
	}
	if err := r.Create(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	return b
}

func runtimeObject(b *graft.DatabaseBranch) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: "graft-" + string(b.UID), Namespace: "db", UID: "child-" + b.UID,
		Labels: map[string]string{"graft.dev/branch-uid": string(b.UID)},
	}
}

func publishForRevocation(t *testing.T, r Runner) {
	t.Helper()
	template, err := r.template(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	template.Status.Active = &graft.SnapshotGeneration{SnapshotRef: "gen-target", SnapshotUID: "target"}
	template.Status.Previous = []graft.SnapshotGeneration{{SnapshotRef: "gen-old", SnapshotUID: "old"}}
	if err := r.Status().Update(t.Context(), template); err != nil {
		t.Fatal(err)
	}
}

func TestRevokeWithOfflineManager(t *testing.T) {
	ctx := t.Context()
	interrupted := errors.New("lost response")
	fail := true
	r := pilot(t, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
		if pre == nil || pre.UID == nil || *pre.UID != obj.GetUID() || pre.ResourceVersion == nil || *pre.ResourceVersion != obj.GetResourceVersion() {
			t.Fatal("unsafe deletion")
		}
		if fail {
			fail = false
			return interrupted
		}
		return c.Delete(ctx, obj, opts...)
	}})
	publishForRevocation(t, r)
	target := pinnedBranch(t, r, "one", "target")
	second := pinnedBranch(t, r, "two", "target")
	other := pinnedBranch(t, r, "sibling", "old")
	remove := []client.Object{
		&core.Service{ObjectMeta: runtimeObject(target)}, &core.Pod{ObjectMeta: runtimeObject(target)},
		&core.Pod{ObjectMeta: runtimeObject(second)},
	}
	keep := []client.Object{
		&core.Service{ObjectMeta: runtimeObject(other)}, &core.Pod{ObjectMeta: runtimeObject(other)},
		&core.PersistentVolumeClaim{ObjectMeta: runtimeObject(target)},
	}
	for _, obj := range append(remove, keep...) {
		if err := r.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Revoke(ctx, "target"); !errors.Is(err, interrupted) {
		t.Fatalf("ignored failed deletion: %v", err)
	}
	template, err := r.template(ctx)
	if err != nil || template.Status.Active != nil || len(template.Status.Previous) != 2 || !template.Status.Previous[1].Revoked {
		t.Fatalf("revocation not durable: %v", err)
	}
	if err := r.Revoke(ctx, "target"); err != nil {
		t.Fatal(err)
	}
	for _, obj := range remove {
		if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Fatalf("writer or service still present: %v", err)
		}
	}
	for _, obj := range keep {
		if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRevocationRefusesMismatchedOwnership(t *testing.T) {
	for _, failure := range []string{"owner", "pin", "generation", "preview"} {
		t.Run(failure, func(t *testing.T) {
			r := pilot(t, interceptor.Funcs{})
			ctx := t.Context()
			publishForRevocation(t, r)
			b := pinnedBranch(t, r, "one", "target")
			pod := &core.Pod{ObjectMeta: runtimeObject(b)}
			uid := "target"
			switch failure {
			case "owner":
				pod.Labels["graft.dev/branch-uid"] = "foreign"
			case "pin":
				b.Status.TemplateUID = "foreign"
				if err := r.Update(ctx, b); err != nil {
					t.Fatal(err)
				}
			case "generation":
				uid = "unknown"
			case "preview":
				r.PreviewNamespace = ""
			}
			if err := r.Create(ctx, pod); err != nil {
				t.Fatal(err)
			}
			if err := r.Revoke(ctx, uid); err == nil {
				t.Fatal("accepted invalid revocation")
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
				t.Fatal(err)
			}
		})
	}
}
