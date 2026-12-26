package controller

import (
	"context"
	"errors"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func preconditions(obj client.Object) client.Preconditions {
	uid, version := obj.GetUID(), obj.GetResourceVersion()
	return client.Preconditions{UID: &uid, ResourceVersion: &version}
}

func (r *Reconciler) retire(ctx context.Context, b *graft.DatabaseBranch) (ctrl.Result, error) {
	_, shutdownErr := r.isolate(ctx, b)
	deleteErr := client.IgnoreNotFound(r.Delete(ctx, b, preconditions(b)))
	return ctrl.Result{}, errors.Join(shutdownErr, deleteErr)
}

func (r *Reconciler) isolate(ctx context.Context, b *graft.DatabaseBranch) (bool, error) {
	draining, stopErr := r.remove(ctx, b, r.RuntimeNamespace, &corev1.Pod{}, &corev1.Service{}, &networkingv1.NetworkPolicy{})
	revoking, revokeErr := r.remove(ctx, b, b.Namespace, &corev1.Secret{})
	return draining || revoking, errors.Join(stopErr, revokeErr)
}

func (r *Reconciler) finalize(ctx context.Context, branch *graft.DatabaseBranch) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(branch, branchFinalizer) {
		return ctrl.Result{}, nil
	}
	wait := ctrl.Result{RequeueAfter: retryInterval}
	draining, stopErr := r.isolate(ctx, branch)
	state := progress{"Deleting", "CleaningUp", "Removing branch resources", retryInterval}
	statusErr := r.record(ctx, branch, branch.Status.DeepCopy(), state)
	if err := errors.Join(stopErr, statusErr); err != nil {
		return ctrl.Result{}, err
	}
	if draining {
		return wait, nil
	}
	waiting, err := r.remove(ctx, branch, r.RuntimeNamespace,
		&corev1.Secret{}, &corev1.PersistentVolumeClaim{})
	if err != nil {
		return ctrl.Result{}, err
	}
	if waiting {
		return wait, nil
	}
	patch := client.MergeFromWithOptions(branch.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controllerutil.RemoveFinalizer(branch, branchFinalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, branch, patch))
}

func (r *Reconciler) remove(ctx context.Context, branch *graft.DatabaseBranch, ns string, objects ...client.Object) (bool, error) {
	key := client.ObjectKey{Namespace: ns, Name: resourceName(branch)}
	pending := false
	var failures []error
	for _, obj := range objects {
		if err := r.Get(ctx, key, obj); err != nil {
			if !apierrors.IsNotFound(err) {
				failures = append(failures, err)
			}
			continue
		}
		if obj.GetLabels()[ownerLabel] != string(branch.UID) || (ns == branch.Namespace && !metav1.IsControlledBy(obj, branch)) {
			continue
		}
		pending = true
		if obj.GetDeletionTimestamp().IsZero() {
			if err := r.Delete(ctx, obj, preconditions(obj)); client.IgnoreNotFound(err) != nil {
				failures = append(failures, err)
			}
		}
	}
	return pending, errors.Join(failures...)
}
