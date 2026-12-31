package controller

import (
	"context"
	"errors"
	"testing"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCredentialPublicationRequiresOriginalBranch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*graft.DatabaseBranch)
	}{
		{"replacement", func(b *graft.DatabaseBranch) { b.UID = "replacement" }},
		{"deleting", func(b *graft.DatabaseBranch) { now := metav1.Now(); b.DeletionTimestamp = &now }},
		{"unprotected", func(b *graft.DatabaseBranch) { b.Finalizers = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			b := desiredBranch()
			template, snapshot := approvedSource()
			c := branchClient(t, b, template, snapshot)
			for range 3 {
				step(t, c, b, b.CreationTimestamp.Time)
			}
			pinned := currentBranch(t, c, b)
			var server corev1.Secret
			if err := c.Get(ctx, client.ObjectKey{Namespace: "runtime", Name: resourceName(b)}, &server); err != nil {
				t.Fatal(err)
			}
			r := Reconciler{RuntimeNamespace: "runtime", Client: interceptor.NewClient(c, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					s := obj.(*corev1.Secret)
					if len(s.Data) != 0 || len(s.StringData) != 0 || !metav1.IsControlledBy(s, b) {
						t.Fatal("an unguarded create must only reserve an empty owned Secret")
					}
					return c.Create(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if live, ok := obj.(*graft.DatabaseBranch); ok {
						tc.change(live)
					}
					return nil
				},
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					t.Fatal("published credentials for a stale request")
					return nil
				},
			})}
			if err := r.publish(ctx, pinned, &server); !errors.Is(err, errConflict) {
				t.Fatalf("expected conflict: %v", err)
			}
		})
	}
}

func TestCredentialPublicationRecoversLostUpdate(t *testing.T) {
	b := desiredBranch()
	template, snapshot := approvedSource()
	c := branchClient(t, b, template, snapshot)
	now := b.CreationTimestamp.Time
	for range 3 {
		step(t, c, b, now)
	}
	markReady(t, c, client.ObjectKey{Namespace: "runtime", Name: resourceName(b)})
	updates := 0
	unreliable := interceptor.NewClient(c, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			s := obj.(*corev1.Secret)
			var reserved corev1.Secret
			if err := c.Get(ctx, client.ObjectKeyFromObject(s), &reserved); err != nil {
				t.Fatal(err)
			}
			if s.UID == "" || s.UID != reserved.UID || s.ResourceVersion == "" || s.ResourceVersion != reserved.ResourceVersion ||
				len(reserved.Data) != 0 || s.Immutable == nil || !*s.Immutable || len(s.Data["password"]) == 0 {
				t.Fatal("unsafe credential update")
			}
			updates++
			if err := c.Update(ctx, obj, opts...); err != nil {
				t.Fatal(err)
			}
			return errors.New("lost update response")
		},
	})
	step(t, unreliable, b, now)
	if currentBranch(t, c, b).Status.Phase != "Failed" {
		t.Fatal("missed interrupted publication")
	}
	step(t, unreliable, b, now)
	if updates != 1 || currentBranch(t, c, b).Status.Phase != "Ready" {
		t.Fatal("retry did not reuse committed credentials")
	}
}

func TestPublicationRejectsAlteredClientSecret(t *testing.T) {
	ctx := t.Context()
	b := desiredBranch()
	template, snapshot := approvedSource()
	base := branchClient(t, b, template, snapshot)
	for range 3 {
		step(t, base, b, b.CreationTimestamp.Time)
	}
	pinned := currentBranch(t, base, b)
	r := Reconciler{RuntimeNamespace: "runtime", Client: base}
	server, err := r.serverSecret(ctx, pinned)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.publish(ctx, pinned, server); err != nil {
		t.Fatal(err)
	}

	var published corev1.Secret
	key := client.ObjectKey{Namespace: b.Namespace, Name: resourceName(b)}
	if err := base.Get(ctx, key, &published); err != nil {
		t.Fatal(err)
	}

	for name, alter := range map[string]func(*corev1.Secret){
		"no controller": func(s *corev1.Secret) { s.OwnerReferences = nil },
		"foreign label": func(s *corev1.Secret) { s.Labels[ownerLabel] = "other" },
		"mutable":       func(s *corev1.Secret) { s.Immutable = new(false) },
		"partial":       func(s *corev1.Secret) { delete(s.Data, "ca.crt") },
		"server key":    func(s *corev1.Secret) { s.Data["tls.key"] = server.Data["tls.key"] },
	} {
		t.Run(name, func(t *testing.T) {
			secret := published.DeepCopy()
			alter(secret)
			r := Reconciler{RuntimeNamespace: "runtime", Client: branchClient(t, pinned, template, snapshot, secret)}
			if err := r.publish(t.Context(), pinned, server); !errors.Is(err, errConflict) {
				t.Fatalf("expected credential conflict, got %v", err)
			}
			var current corev1.Secret
			if err := r.Get(t.Context(), key, &current); err != nil {
				t.Fatal(err)
			}
			if current.ResourceVersion != secret.ResourceVersion {
				t.Fatal("altered credentials were overwritten")
			}
		})
	}
}
