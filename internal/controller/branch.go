package controller

import (
	"context"
	"errors"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	branchFinalizer = "graft.dev/branch-cleanup"
	retryInterval   = 5 * time.Second
	auditInterval   = 30 * time.Second
)

type Reconciler struct {
	client.Client
	RuntimeNamespace      string
	ImmediateStorageClass string
	Now                   func() time.Time
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var branch graft.DatabaseBranch
	if err := r.Get(ctx, req.NamespacedName, &branch); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if branch.UID == "" || r.RuntimeNamespace == "" || r.RuntimeNamespace == branch.Namespace {
		return ctrl.Result{}, errors.New("a branch UID and separate runtime namespace are required")
	}
	if !branch.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &branch)
	}

	expiry := branch.CreationTimestamp.Add(branch.Spec.TTL.Duration)
	remaining := expiry.Sub(r.now())
	if remaining <= 0 {
		return r.retire(ctx, &branch)
	}
	if !controllerutil.ContainsFinalizer(&branch, branchFinalizer) {
		patch := client.MergeFromWithOptions(branch.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.AddFinalizer(&branch, branchFinalizer)
		return ctrl.Result{RequeueAfter: time.Millisecond}, r.Patch(ctx, &branch, patch)
	}

	previous := branch.Status.DeepCopy()
	active, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	next, err := r.advance(active, &branch)
	if errors.Is(err, errRevoked) || !r.now().Before(expiry) {
		return r.retire(ctx, &branch)
	}
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Reconciling database branch")
		next = failed("ReconcileError", "Unable to reconcile branch resources")
	}
	if err := r.record(ctx, &branch, previous, next); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: max(time.Millisecond, min(next.delay, expiry.Sub(r.now())))}, nil
}

type progress struct {
	phase, reason, message string
	delay                  time.Duration
}

func failed(reason, message string) progress {
	return progress{"Failed", reason, message, retryInterval}
}

func (r *Reconciler) advance(ctx context.Context, branch *graft.DatabaseBranch) (progress, error) {
	pinned := branch.Status.TemplateUID != ""
	template, snapshot, next, err := r.resolveSource(ctx, branch)
	if template == nil {
		if pinned && err == nil {
			_, err = r.isolate(ctx, branch)
		}
		return next, err
	}

	ready, err := r.provision(ctx, branch, template, snapshot)
	if errors.Is(err, errWaitingForVolume) {
		return progress{"Provisioning", "WaitingForVolume", "Waiting for the storage claim to bind", retryInterval}, nil
	}
	if errors.Is(err, errConflict) {
		_, stopErr := r.isolate(ctx, branch)
		return failed("ResourceConflict", "A branch resource is missing or has unexpected ownership or configuration"), stopErr
	}
	if err != nil {
		return progress{}, err
	}
	if !ready {
		return progress{"Provisioning", "WaitingForDatabase", "Waiting for PostgreSQL readiness", auditInterval}, nil
	}
	status := &branch.Status
	status.SecretName = resourceName(branch)
	status.Endpoint = endpoint(status.SecretName, r.RuntimeNamespace)
	return progress{"Ready", "DatabaseReady", "PostgreSQL is ready", auditInterval}, nil
}

func (r *Reconciler) record(ctx context.Context, branch *graft.DatabaseBranch, previous *graft.DatabaseBranchStatus, next progress) error {
	status := &branch.Status
	status.Phase = next.phase
	status.ObservedGeneration = branch.Generation
	expires := metav1.NewTime(branch.CreationTimestamp.Add(branch.Spec.TTL.Duration).Truncate(time.Second))
	status.ExpiresAt = &expires
	ready := metav1.ConditionFalse
	if next.phase == "Ready" {
		ready = metav1.ConditionTrue
	} else {
		status.Endpoint = ""
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             ready,
		Reason:             next.reason,
		Message:            next.message,
		ObservedGeneration: branch.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
	})
	if equality.Semantic.DeepEqual(previous, status) {
		return nil
	}
	return r.Status().Update(ctx, branch)
}
