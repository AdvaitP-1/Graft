package controller

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestImmediateClaimGatesWriterAndClient(t *testing.T) {
	ctx := t.Context()
	branch := desiredBranch()
	template, snap := approvedSource()
	c := branchClient(t, branch, template, snap)
	now := branch.CreationTimestamp.Time
	r := Reconciler{
		Client:                c,
		RuntimeNamespace:      "runtime",
		ImmediateStorageClass: template.Spec.StorageClassName,
		Now:                   func() time.Time { return now },
	}
	reconcile := func() ctrl.Result {
		t.Helper()
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(branch)})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	writer := client.ObjectKey{Namespace: "runtime", Name: resourceName(branch)}
	credentials := client.ObjectKey{Namespace: branch.Namespace, Name: writer.Name}
	assertIsolated := func() {
		t.Helper()
		if err := c.Get(ctx, writer, &corev1.Pod{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected no writer, got %v", err)
		}
		if err := c.Get(ctx, credentials, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected no client credentials, got %v", err)
		}
	}
	for range 3 {
		reconcile()
	}
	assertIsolated()

	var claim corev1.PersistentVolumeClaim
	if err := c.Get(ctx, writer, &claim); err != nil {
		t.Fatal(err)
	}
	setPhase := func(phase corev1.PersistentVolumeClaimPhase) {
		t.Helper()
		claim.Status.Phase = phase
		if err := c.Status().Update(ctx, &claim); err != nil {
			t.Fatal(err)
		}
	}
	setPhase(corev1.ClaimBound)
	reconcile()
	assertIsolated()
	setPhase(corev1.ClaimPending)
	claim.Spec.VolumeName = "pv-1"
	if err := c.Update(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	now = now.Add(branch.Spec.TTL.Duration - time.Second)
	if delay := reconcile().RequeueAfter; delay != time.Second {
		t.Fatalf("expected retry at expiry, got %v", delay)
	}
	assertIsolated()
	status := currentBranch(t, c, branch).Status
	condition := meta.FindStatusCondition(status.Conditions, "Ready")
	if status.Phase != "Provisioning" || condition == nil || condition.Reason != "WaitingForVolume" {
		t.Fatalf("unexpected status %+v", status)
	}

	setPhase(corev1.ClaimBound)
	reconcile()
	markReady(t, c, writer)
	reconcile()
	if status := currentBranch(t, c, branch).Status; status.Phase != "Ready" || status.SecretName != credentials.Name {
		t.Fatalf("failed to publish %+v", status)
	}

	setPhase(corev1.ClaimLost)
	reconcile()
	assertIsolated()
	if status := currentBranch(t, c, branch).Status; status.Phase != "Failed" || status.Endpoint != "" {
		t.Fatalf("lost claim still served %+v", status)
	}
}

func TestOtherClassCanBindOnFirstConsumer(t *testing.T) {
	branch := desiredBranch()
	template, snap := approvedSource()
	c := branchClient(t, branch, template, snap)
	now := branch.CreationTimestamp.Time
	for range 2 {
		step(t, c, branch, now)
	}
	r := Reconciler{
		Client:                c,
		RuntimeNamespace:      "runtime",
		ImmediateStorageClass: "other",
		Now:                   func() time.Time { return now },
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(branch)}); err != nil {
		t.Fatal(err)
	}
	writer := client.ObjectKey{Namespace: "runtime", Name: resourceName(branch)}
	if err := c.Get(t.Context(), writer, &corev1.Pod{}); err != nil {
		t.Fatalf("missing first consumer: %v", err)
	}
}
