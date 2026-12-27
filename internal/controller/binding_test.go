package controller

import (
	"context"
	"errors"
	"testing"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCleanupBindingOutlivesTerminatingBranches(t *testing.T) {
	ctx := t.Context()
	b := desiredBranch()
	b.Finalizers = []string{branchFinalizer}
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: cleanupBinding, Namespace: b.Namespace, UID: "binding",
		Finalizers: []string{cleanupFinalizer, "example.com/other"},
	}}
	c := branchClient(t, binding, b)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(binding)}
	r := bindingReconciler{Client: c, preview: b.Namespace}
	for _, obj := range []client.Object{b, binding} {
		if err := c.Delete(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	result, err := r.Reconcile(ctx, req)
	if err != nil || result.RequeueAfter <= 0 {
		t.Fatalf("expected retry while branch drains: %v %v", result, err)
	}
	step(t, c, b, b.CreationTimestamp.Time)

	unavailable := errors.New("unavailable")
	r.Client = interceptor.NewClient(c, interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return unavailable
		},
	})
	if _, err = r.Reconcile(ctx, req); !errors.Is(err, unavailable) {
		t.Fatalf("ignored list failure: %v", err)
	}
	if err := c.Get(ctx, req.NamespacedName, binding); err != nil || len(binding.Finalizers) != 2 {
		t.Fatalf("lost cleanup access: %v", err)
	}

	outside := &graft.DatabaseBranch{ObjectMeta: metav1.ObjectMeta{Name: b.Name, Namespace: "sibling"}}
	if err := c.Create(ctx, outside); err != nil {
		t.Fatal(err)
	}
	r.Client = c
	if _, err = r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, req.NamespacedName, binding); err != nil {
		t.Fatal(err)
	}
	if len(binding.Finalizers) != 1 || binding.Finalizers[0] != "example.com/other" {
		t.Fatalf("unexpected finalizers %v", binding.Finalizers)
	}
}
