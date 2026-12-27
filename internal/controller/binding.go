package controller

import (
	"context"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	cleanupBinding   = "graft-manager-cleanup"
	cleanupFinalizer = "graft.dev/preview-cleanup"
)

// Namespace deletion can remove ordinary Roles before branch cleanup finishes.
// Keep a namespaced binding to the cleanup permissions until the last request is gone.
type bindingReconciler struct {
	client.Client
	preview string
}

func (r *bindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.preview || req.Name != cleanupBinding {
		return ctrl.Result{}, nil
	}
	var binding rbacv1.RoleBinding
	if err := r.Get(ctx, req.NamespacedName, &binding); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if binding.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(&binding, cleanupFinalizer) {
		return ctrl.Result{}, nil
	}
	var branches graft.DatabaseBranchList
	if err := r.List(ctx, &branches, client.InNamespace(r.preview), client.Limit(1)); err != nil {
		return ctrl.Result{}, err
	}
	if len(branches.Items) != 0 {
		return ctrl.Result{RequeueAfter: retryInterval}, nil
	}
	patch := client.MergeFromWithOptions(binding.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controllerutil.RemoveFinalizer(&binding, cleanupFinalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, &binding, patch))
}
