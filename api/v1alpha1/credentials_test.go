//go:build envtest

package v1alpha1_test

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func testCredentialPublication(t *testing.T, c client.Client) {
	ctx := t.Context()
	key := client.ObjectKey{Namespace: "default", Name: "graft-client"}
	reserve := func() *corev1.Secret {
		t.Helper()
		s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
		if err := c.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		if s.UID == "" || s.ResourceVersion == "" {
			t.Fatal("missing server identity")
		}
		return s
	}
	original := reserve()
	if err := c.Delete(ctx, original); err != nil {
		t.Fatal(err)
	}
	publish := original.DeepCopy()
	publish.Data = map[string][]byte{"password": []byte("previous")}
	publish.Immutable = new(true)
	if err := c.Update(ctx, publish.DeepCopy()); !apierrors.IsNotFound(err) && !apierrors.IsInvalid(err) && !apierrors.IsConflict(err) {
		t.Fatalf("expected stale update on missing Secret to fail: %v", err)
	}
	if err := c.Get(ctx, key, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no Secret: %v", err)
	}

	replacement := reserve()
	if replacement.UID == original.UID {
		t.Fatal("Secret identity reused")
	}
	for _, tc := range []struct {
		name                   string
		staleUID, staleVersion bool
	}{
		{"both stale", true, true},
		{"stale UID", true, false},
		{"stale resource version", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := publish.DeepCopy()
			if !tc.staleUID {
				stale.UID = replacement.UID
			}
			if !tc.staleVersion {
				stale.ResourceVersion = replacement.ResourceVersion
			}
			if err := c.Update(ctx, stale); !apierrors.IsConflict(err) && !apierrors.IsInvalid(err) {
				t.Fatalf("expected stale update rejection: %v", err)
			}
		})
	}
	var actual corev1.Secret
	if err := c.Get(ctx, key, &actual); err != nil {
		t.Fatal(err)
	}
	if actual.UID != replacement.UID || len(actual.Data) != 0 || actual.Immutable != nil {
		t.Fatal("modified replacement Secret")
	}
	actual.Immutable = new(true)
	actual.Data = map[string][]byte{"password": []byte("fresh")}
	if err := c.Update(ctx, &actual); err != nil {
		t.Fatal(err)
	}
}
