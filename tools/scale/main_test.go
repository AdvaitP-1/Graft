package main

import (
	"context"
	"errors"
	"sync"
	"testing"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type admissions struct {
	client.Client
	mu     sync.Mutex
	seen   map[string]bool
	slots  int
	reason string
}

func (a *admissions) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	b := obj.(*graft.DatabaseBranch)
	if a.seen[b.Name] || b.Namespace != namespace || b.Spec.TemplateRef != "main-pg" {
		return errors.New("unexpected branch request")
	}
	a.seen[b.Name] = true
	if len(a.seen) <= a.slots {
		return nil
	}
	group := graft.GroupVersion.WithResource("databasebranches").GroupResource()
	return apierrors.NewForbidden(group, b.Name, errors.New(a.reason))
}

func TestAdmissionRace(t *testing.T) {
	const quota = "exceeded quota: branch-limit, requested: 1"
	for _, tc := range []struct {
		name   string
		slots  int
		reason string
		pass   bool
	}{
		{"exact capacity", 10, quota, true},
		{"over admission", 11, quota, false},
		{"under admission", 9, quota, false},
		{"permission failure", 10, "cannot create databasebranches", false},
		{"quota initializing", 10, "status unknown for quota: branch-limit", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &admissions{seen: make(map[string]bool), slots: tc.slots, reason: tc.reason}
			err := race(t.Context(), c)
			if (err == nil) != tc.pass || len(c.seen) != 100 {
				t.Fatalf("got %d distinct requests, err = %v", len(c.seen), err)
			}
		})
	}
}
