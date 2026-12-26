package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	branchFinalizer = "graft.dev/branch-cleanup"
	pollInterval    = 500 * time.Millisecond
	retryInterval   = 5 * time.Second
	auditInterval   = 30 * time.Second
)

type Reconciler struct {
	client.Client
	RuntimeNamespace string
	Now              func() time.Time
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
		return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, &branch, preconditions(&branch)))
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
	if !r.now().Before(expiry) {
		return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, &branch, preconditions(&branch)))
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
	var template graft.DatabaseTemplate
	key := client.ObjectKey{Namespace: r.RuntimeNamespace, Name: branch.Spec.TemplateRef}
	if err := r.Get(ctx, key, &template); err != nil {
		if apierrors.IsNotFound(err) {
			return progress{"Pending", "TemplateNotFound", "Waiting for the approved template", retryInterval}, nil
		}
		return progress{}, fmt.Errorf("read template: %w", err)
	}
	if !template.DeletionTimestamp.IsZero() || template.Spec.Engine != "postgres" ||
		template.UID == "" || template.Spec.SnapshotUID == "" || template.Spec.StorageClassName == "" {
		return failed("InvalidTemplate", "Template is deleting or unsupported"), nil
	}

	status := &branch.Status
	if status.TemplateUID == "" && status.SnapshotUID == "" {
		// Persist both identities before any side effect in the runtime namespace.
		status.TemplateUID = string(template.UID)
		status.SnapshotUID = template.Spec.SnapshotUID
		return progress{"Pending", "SourcePinned", "Checking the approved snapshot", time.Millisecond}, nil
	}
	if status.TemplateUID != string(template.UID) || status.SnapshotUID != template.Spec.SnapshotUID {
		return failed("TemplateChanged", "Template no longer matches the pinned source"), nil
	}

	var snapshot snapshotv1.VolumeSnapshot
	key.Name = template.Spec.SnapshotRef
	if err := r.Get(ctx, key, &snapshot); err != nil {
		if apierrors.IsNotFound(err) {
			return progress{"Pending", "SnapshotNotFound", "Waiting for the approved snapshot", retryInterval}, nil
		}
		return progress{}, fmt.Errorf("read snapshot: %w", err)
	}
	if !snapshot.DeletionTimestamp.IsZero() || string(snapshot.UID) != status.SnapshotUID {
		return failed("SnapshotChanged", "Snapshot is deleting or its identity changed"), nil
	}
	s := snapshot.Status
	if s != nil && s.Error != nil {
		return failed("SnapshotError", "The snapshot controller reported an error"), nil
	}
	if s == nil || s.ReadyToUse == nil || !*s.ReadyToUse {
		return progress{"Pending", "SnapshotNotReady", "Waiting for snapshot readiness", retryInterval}, nil
	}
	if s.BoundVolumeSnapshotContentName == nil || *s.BoundVolumeSnapshotContentName == "" ||
		s.RestoreSize == nil || s.RestoreSize.Sign() <= 0 {
		return failed("InvalidSnapshot", "Snapshot requires bound content and a positive restore size"), nil
	}

	ready, err := r.provision(ctx, branch, &template, &snapshot)
	if errors.Is(err, errConflict) {
		return failed("ResourceConflict", "A branch resource is missing or has unexpected ownership or configuration"), nil
	}
	if err != nil {
		return progress{}, err
	}
	if !ready {
		return progress{"Provisioning", "WaitingForDatabase", "Waiting for PostgreSQL readiness", pollInterval}, nil
	}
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
