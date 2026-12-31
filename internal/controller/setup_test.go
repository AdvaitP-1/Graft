package controller

import (
	"testing"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/scheme"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestWatchesAreScopedToTheInstallation(t *testing.T) {
	opts, err := WatchOptions("requests", "databases")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := opts.DefaultNamespaces["requests"]; !ok || len(opts.DefaultNamespaces) != 1 || !opts.ReaderFailOnMissingInformer {
		t.Fatal("expected a single preview namespace and explicit informer registration")
	}
	if len(opts.ByObject) != 4 {
		t.Fatal("unexpected watch overrides")
	}
	for obj, scope := range opts.ByObject {
		ns := "databases"
		if _, binding := obj.(*rbacv1.RoleBinding); binding {
			ns = "requests"
		}
		if _, ok := scope.Namespaces[ns]; !ok || len(scope.Namespaces) != 1 {
			t.Errorf("%T has unscoped watches", obj)
		}
		switch obj.(type) {
		case *corev1.Pod, *corev1.PersistentVolumeClaim:
			if scope.Label == nil || scope.Label.Matches(labels.Set{}) || !scope.Label.Matches(labels.Set{ownerLabel: "uid"}) {
				t.Errorf("%T watch must require the branch label", obj)
			}
		case *rbacv1.RoleBinding:
			if scope.Field == nil || !scope.Field.Matches(fields.Set{"metadata.name": cleanupBinding}) || scope.Field.Matches(fields.Set{"metadata.name": "other"}) {
				t.Fatal("watch must be restricted to the cleanup binding")
			}
		case *graft.DatabaseTemplate:
		default:
			t.Errorf("unexpected watch for %T", obj)
		}
	}
}

func TestIndexedEventsOnlyEnqueueAffectedBranches(t *testing.T) {
	registry, err := scheme.New()
	if err != nil {
		t.Fatal(err)
	}
	branch := desiredBranch()
	other := branch.DeepCopy()
	other.Name, other.UID, other.Spec.TemplateRef = "other", "unrelated", "unrelated"
	foreign := branch.DeepCopy()
	foreign.Namespace, foreign.UID = "other-preview", "other-uid"
	reader := fake.NewClientBuilder().WithScheme(registry).
		WithIndex(branch, templateIndex, byTemplate).
		WithIndex(branch, uidIndex, byUID).
		WithObjects(branch, other, foreign).Build()
	enqueue := branchRequests(reader, branch.Namespace, "runtime")
	template, _ := approvedSource()
	writer := databasePod(branch, "runtime")
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metadata(branch, "runtime")}
	for _, obj := range []client.Object{template, writer, claim} {
		got := enqueue(t.Context(), obj)
		if len(got) != 1 || got[0].NamespacedName != client.ObjectKeyFromObject(branch) {
			t.Errorf("%T: unexpected requests %v", obj, got)
		}
		obj.SetNamespace("other-runtime")
		if got := enqueue(t.Context(), obj); len(got) != 0 {
			t.Errorf("foreign %T: %v", obj, got)
		}
	}
	for _, obj := range []client.Object{writer, claim} {
		obj.SetNamespace("runtime")
		obj.SetLabels(nil)
		if got := enqueue(t.Context(), obj); len(got) != 0 {
			t.Errorf("unlabeled %T triggered %v", obj, got)
		}
		obj.SetLabels(map[string]string{ownerLabel: string(foreign.UID)})
		if got := enqueue(t.Context(), obj); len(got) != 0 {
			t.Errorf("%T in another preview triggered %v", obj, got)
		}
	}
}
