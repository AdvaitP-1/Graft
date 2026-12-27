package controller

import (
	"context"
	"testing"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/scheme"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func desiredBranch() *graft.DatabaseBranch {
	return &graft.DatabaseBranch{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pr-42", Namespace: "preview", UID: "3d2ee0ac-523f-4b48-8deb-b55e88f78214",
			CreationTimestamp: metav1.NewTime(time.Unix(1800000000, 0).UTC()), Generation: 1,
		},
		Spec: graft.DatabaseBranchSpec{TemplateRef: "approved", TTL: metav1.Duration{Duration: time.Hour}},
	}
}

func approvedSource() (*graft.DatabaseTemplate, *snapshotv1.VolumeSnapshot) {
	template := &graft.DatabaseTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "approved", Namespace: "runtime", UID: "template-uid"},
		Spec: graft.DatabaseTemplateSpec{
			SnapshotRef: "golden", SnapshotUID: "36d78695-1c99-4d29-a183-daab8d53b169",
			StorageClassName: "graft-zfs", Engine: "postgres",
		},
	}
	ready, content, size := true, "content", resource.MustParse("2Gi")
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "golden", Namespace: "runtime", UID: "36d78695-1c99-4d29-a183-daab8d53b169"},
		Status:     &snapshotv1.VolumeSnapshotStatus{ReadyToUse: &ready, RestoreSize: &size, BoundVolumeSnapshotContentName: &content},
	}
	return template, snap
}

func branchClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	registry, err := scheme.New()
	if err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(registry).WithStatusSubresource(&graft.DatabaseBranch{}).WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID(uuid.NewUUID())
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
}

func step(t *testing.T, c client.Client, branch *graft.DatabaseBranch, now time.Time) ctrl.Result {
	t.Helper()
	r := Reconciler{Client: c, RuntimeNamespace: "runtime", Now: func() time.Time { return now }}
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(branch)})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func currentBranch(t *testing.T, c client.Client, branch *graft.DatabaseBranch) *graft.DatabaseBranch {
	t.Helper()
	var actual graft.DatabaseBranch
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(branch), &actual); err != nil {
		t.Fatal(err)
	}
	return &actual
}

func TestBranchPinsApprovalBeforeProvisioning(t *testing.T) {
	branch := desiredBranch()
	template, snap := approvedSource()
	base := branchClient(t, branch, template, snap)
	c := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			t.Fatalf("unexpected create %T", obj)
			return nil
		},
	})
	created := branch.CreationTimestamp.Time
	step(t, c, branch, created)
	step(t, c, branch, created)
	pinned := currentBranch(t, c, branch)
	if len(pinned.Finalizers) != 1 || pinned.Finalizers[0] != branchFinalizer || pinned.Status.TemplateUID != string(template.UID) || pinned.Status.SnapshotUID != string(snap.UID) {
		t.Fatalf("unprotected or unpinned branch: %+v", pinned)
	}
	if pinned.Status.ObservedGeneration != branch.Generation || !pinned.Status.ExpiresAt.Time.Equal(created.Add(time.Hour)) {
		t.Fatalf("invalid status %+v", pinned.Status)
	}

	if err := c.Delete(t.Context(), template); err != nil {
		t.Fatal(err)
	}
	replacement, _ := approvedSource()
	replacement.UID = "new-template"
	if err := base.Create(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	step(t, c, branch, created)
	failed := currentBranch(t, c, branch)
	if failed.Status.Phase != "Failed" || failed.Status.TemplateUID != string(template.UID) {
		t.Fatalf("adopted replacement template: %+v", failed.Status)
	}
	step(t, c, branch, created.Add(time.Minute))
	if currentBranch(t, c, branch).ResourceVersion != failed.ResourceVersion {
		t.Fatal("stable status caused another write")
	}
}

func TestUnsafeSnapshotPreventsProvisioning(t *testing.T) {
	for reason, mutate := range map[string]func(*snapshotv1.VolumeSnapshot){
		"SnapshotChanged":  func(s *snapshotv1.VolumeSnapshot) { s.UID = "replacement" },
		"SnapshotNotReady": func(s *snapshotv1.VolumeSnapshot) { s.Status = nil },
		"SnapshotError":    func(s *snapshotv1.VolumeSnapshot) { s.Status.Error = &snapshotv1.VolumeSnapshotError{} },
		"InvalidSnapshot":  func(s *snapshotv1.VolumeSnapshot) { s.Status.RestoreSize = nil },
	} {
		t.Run(reason, func(t *testing.T) {
			branch := desiredBranch()
			template, snap := approvedSource()
			mutate(snap)
			c := branchClient(t, branch, template, snap)
			for range 3 {
				step(t, c, branch, branch.CreationTimestamp.Time)
			}
			status := currentBranch(t, c, branch).Status
			condition := meta.FindStatusCondition(status.Conditions, "Ready")
			if condition == nil || condition.Reason != reason || condition.Status != metav1.ConditionFalse {
				t.Fatalf("unexpected condition: %+v", condition)
			}
			var claims corev1.PersistentVolumeClaimList
			if err := c.List(t.Context(), &claims); err != nil || len(claims.Items) > 0 {
				t.Fatalf("unexpected claims %v: %v", claims.Items, err)
			}
		})
	}
}

func TestExpiryReapsEvenWhenTemplateIsMissing(t *testing.T) {
	branch := desiredBranch()
	c := branchClient(t, branch)
	deadline := branch.CreationTimestamp.Add(time.Hour)
	step(t, c, branch, branch.CreationTimestamp.Time)
	if result := step(t, c, branch, deadline.Add(-time.Second)); result.RequeueAfter != time.Second {
		t.Fatalf("expected requeue at expiry, got %s", result.RequeueAfter)
	}
	step(t, c, branch, deadline)
	step(t, c, branch, deadline)
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(branch), &graft.DatabaseBranch{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expired branch remains: %v", err)
	}
	step(t, c, branch, deadline)
}

func TestFinalizationSurvivesRestartAndProtectsForeignResources(t *testing.T) {
	branch := desiredBranch()
	branch.Finalizers = []string{branchFinalizer}
	name := resourceName(branch)
	owned := metav1.ObjectMeta{Name: name, Namespace: "runtime", UID: "object-uid", Labels: map[string]string{ownerLabel: string(branch.UID)}}
	pod := &corev1.Pod{ObjectMeta: owned}
	pod.Finalizers = []string{"example.com/detach"}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: owned}
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "preview", Labels: map[string]string{ownerLabel: string(branch.UID)}}}
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "runtime", Labels: map[string]string{ownerLabel: "another-branch"}}}
	c := branchClient(t, branch, pod, claim, foreign, other)
	if err := c.Delete(t.Context(), branch); err != nil {
		t.Fatal(err)
	}
	checked := interceptor.NewClient(c, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
			if pre == nil || pre.UID == nil || *pre.UID != obj.GetUID() || pre.ResourceVersion == nil || *pre.ResourceVersion != obj.GetResourceVersion() {
				t.Fatalf("missing deletion preconditions for %T", obj)
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	now := branch.CreationTimestamp.Time
	for range 2 {
		step(t, checked, branch, now)
	}
	var terminating corev1.Pod
	key := client.ObjectKeyFromObject(pod)
	if err := c.Get(t.Context(), key, &terminating); err != nil || terminating.DeletionTimestamp == nil {
		t.Fatalf("writer not terminating: %v", err)
	}
	if err := c.Get(t.Context(), key, &corev1.PersistentVolumeClaim{}); err != nil {
		t.Fatalf("released volume before writer stopped: %v", err)
	}
	terminating.Finalizers = nil
	if err := c.Update(t.Context(), &terminating); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		step(t, checked, branch, now)
	}
	for _, obj := range []client.Object{branch, pod, claim} {
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Fatalf("expected %T gone, got %v", obj, err)
		}
	}
	for _, secret := range []*corev1.Secret{foreign, other} {
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(secret), secret); err != nil {
			t.Fatalf("deleted foreign Secret: %v", err)
		}
	}
}

func TestStalledWriterWaitsForEventWithoutMissingExpiry(t *testing.T) {
	b := desiredBranch()
	template, snap := approvedSource()
	c := branchClient(t, b, template, snap)
	now := b.CreationTimestamp.Time
	for range 3 {
		step(t, c, b, now)
	}
	stalled := currentBranch(t, c, b)
	result := step(t, c, b, now.Add(time.Minute))
	if stalled.Status.Phase != "Provisioning" || result.RequeueAfter != auditInterval ||
		stalled.ResourceVersion != currentBranch(t, c, b).ResourceVersion {
		t.Fatalf("unexpected stalled branch status or retry: %+v %v", stalled.Status, result)
	}
	deadline := now.Add(b.Spec.TTL.Duration)
	if result := step(t, c, b, deadline.Add(-time.Second)); result.RequeueAfter != time.Second {
		t.Fatalf("retry past TTL: %v", result)
	}
	step(t, c, b, deadline)
	key := client.ObjectKey{Namespace: "runtime", Name: resourceName(b)}
	if err := c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("stalled writer at expiry: %v", err)
	}
}
