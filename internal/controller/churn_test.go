package controller

import (
	"runtime"
	"testing"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func churnReconciler(t testing.TB) *Reconciler {
	t.Helper()
	template, snap := approvedSource()
	return &Reconciler{Client: branchClient(t, template, snap), RuntimeNamespace: template.Namespace}
}

func branchCycle(t testing.TB, r *Reconciler, expire bool) {
	t.Helper()
	ctx := t.Context()
	branch := desiredBranch()
	branch.UID = ""
	if err := r.Create(ctx, branch); err != nil {
		t.Fatal(err)
	}
	now := branch.CreationTimestamp.Time
	r.Now = func() time.Time { return now }
	key := client.ObjectKeyFromObject(branch)
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		reconcile()
	}
	writer := client.ObjectKey{Namespace: r.RuntimeNamespace, Name: resourceName(branch)}
	markReady(t, r.Client, writer)
	reconcile()
	ready := currentBranch(t, r.Client, branch)
	if ready.Status.Phase != "Ready" || ready.Status.SecretName != writer.Name {
		t.Fatalf("branch %s did not publish its credentials", branch.UID)
	}
	credentials := client.ObjectKey{Namespace: key.Namespace, Name: writer.Name}
	if err := r.Get(ctx, credentials, &corev1.Secret{}); err != nil {
		t.Fatal(err)
	}
	if expire {
		now = now.Add(branch.Spec.TTL.Duration)
		reconcile()
	} else if err := r.Delete(ctx, ready, preconditions(ready)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		reconcile()
	}
	absent := func(k client.ObjectKey, obj client.Object) {
		t.Helper()
		if err := r.Get(ctx, k, obj); !apierrors.IsNotFound(err) {
			t.Fatalf("expected %T %s to be gone, got %v", obj, k, err)
		}
	}
	absent(key, &graft.DatabaseBranch{})
	absent(credentials, &corev1.Secret{})
	absent(writer, &corev1.Secret{})
	absent(writer, &corev1.Pod{})
	absent(writer, &corev1.PersistentVolumeClaim{})
	absent(writer, &corev1.Service{})
	absent(writer, &networking.NetworkPolicy{})
}

func TestBranchChurnReleasesResources(t *testing.T) {
	r := churnReconciler(t)
	for i := range 16 {
		branchCycle(t, r, i%2 == 0)
	}
}

func liveHeap() (int64, int64) {
	// Two collections also clear unused sync.Pool entries from the previous cycle.
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc), int64(m.HeapObjects)
}

// Heap deltas cover the entire process and batch. Use -benchtime=1440x for
// one branch per minute over a day of simulated churn.
func BenchmarkBranchChurn(b *testing.B) {
	r := churnReconciler(b)
	for i := range 16 {
		branchCycle(b, r, i%2 == 0)
	}
	startBytes, startObjects := liveHeap()
	expire := false
	for b.Loop() {
		branchCycle(b, r, expire)
		expire = !expire
	}
	endBytes, endObjects := liveHeap()
	runtime.KeepAlive(r)
	b.ReportMetric(float64(endBytes-startBytes), "live-B-delta")
	b.ReportMetric(float64(endObjects-startObjects), "live-objects-delta")
}
