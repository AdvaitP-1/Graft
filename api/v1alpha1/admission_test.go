//go:build envtest

package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/scheme"
)

func TestAdmission(t *testing.T) {
	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))
	s, err := scheme.New()
	if err != nil {
		t.Fatal(err)
	}
	env := envtest.Environment{
		UseExistingCluster:    new(false),
		Scheme:                s,
		CRDDirectoryPaths:     []string{"../../config/crd/bases"},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("template", func(t *testing.T) { testTemplate(t, c) })
	t.Run("managed template", func(t *testing.T) { testManagedTemplate(t, c) })
	t.Run("branch", func(t *testing.T) { testBranch(t, c) })
	t.Run("credential publication", func(t *testing.T) { testCredentialPublication(t, c) })
	t.Run("duration", func(t *testing.T) { testDuration(t, c) })
	t.Run("unsafe overrides", func(t *testing.T) { testOverrides(t, c) })
}

func testTemplate(t *testing.T, c client.Client) {
	ctx := t.Context()
	template := &graft.DatabaseTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "main-pg", Namespace: "default"},
		Spec: graft.DatabaseTemplateSpec{
			SnapshotRef:      "golden.1",
			SnapshotUID:      "01932a40-40f1-7433-901e-8921fd2e432c",
			StorageClassName: "graft-zfs",
		},
	}
	for _, tc := range []struct {
		name   string
		change func(*graft.DatabaseTemplateSpec)
	}{
		{"snapshot ref", func(s *graft.DatabaseTemplateSpec) { s.SnapshotRef = "system/raw" }},
		{"missing snapshot", func(s *graft.DatabaseTemplateSpec) { s.SnapshotRef = "" }},
		{"missing UID", func(s *graft.DatabaseTemplateSpec) { s.SnapshotUID = "" }},
		{"malformed UID", func(s *graft.DatabaseTemplateSpec) { s.SnapshotUID = "latest" }},
		{"storage class", func(s *graft.DatabaseTemplateSpec) { s.StorageClassName = "class..other" }},
		{"engine", func(s *graft.DatabaseTemplateSpec) { s.Engine = "mysql" }},
	} {
		obj := template.DeepCopy()
		tc.change(&obj.Spec)
		if err := c.Create(ctx, obj, client.DryRunAll); !apierrors.IsInvalid(err) {
			t.Errorf("%s: expected invalid, got %v", tc.name, err)
		}
	}
	if err := c.Create(ctx, template); err != nil {
		t.Fatal(err)
	}
	if template.Spec.Engine != "postgres" {
		t.Errorf("default engine %q", template.Spec.Engine)
	}
	template.Spec.SnapshotUID = "9af5f487-5d03-4c01-87e7-ec22d777c0b7"
	if err := c.Update(ctx, template); !apierrors.IsInvalid(err) {
		t.Errorf("mutable generation: %v", err)
	}
}

func testBranch(t *testing.T, c client.Client) {
	ctx := t.Context()
	b := &graft.DatabaseBranch{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-412", Namespace: "default"},
		Spec:       graft.DatabaseBranchSpec{TemplateRef: "main-pg"},
		Status:     graft.DatabaseBranchStatus{Phase: "Ready"},
	}
	for _, ref := range []string{"", "system/raw", "-pg", "db..prod", "UPPER", strings.Repeat("a", 254)} {
		obj := b.DeepCopy()
		obj.Spec.TemplateRef = ref
		if err := c.Create(ctx, obj, client.DryRunAll); !apierrors.IsInvalid(err) {
			t.Errorf("templateRef %q: expected invalid, got %v", ref, err)
		}
	}
	if err := c.Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	if b.Spec.TTL.Duration != 2*time.Hour || b.Status.Phase != "" {
		t.Fatalf("unexpected defaults: %+v", b)
	}
	b.Labels = map[string]string{"owner": "dev"}
	if err := c.Update(ctx, b); err != nil {
		t.Fatalf("metadata update: %v", err)
	}
	changed := b.DeepCopy()
	changed.Spec.TTL.Duration = time.Hour
	if err := c.Update(ctx, changed); !apierrors.IsInvalid(err) {
		t.Errorf("mutable ttl: %v", err)
	}
	changed = b.DeepCopy()
	changed.Spec.TemplateRef = "other"
	if err := c.Update(ctx, changed); !apierrors.IsInvalid(err) {
		t.Errorf("mutable template: %v", err)
	}
	b.Status.Phase = "Unknown"
	if err := c.Status().Update(ctx, b); !apierrors.IsInvalid(err) {
		t.Errorf("invalid phase accepted: %v", err)
	}
	b.Status.Phase = "Provisioning"
	if err := c.Status().Update(ctx, b); err != nil {
		t.Fatalf("status update: %v", err)
	}
}

func testDuration(t *testing.T, c client.Client) {
	for _, tc := range []struct {
		ttl   string
		valid bool
	}{
		{"10s", true}, {"2h", true}, {"1h30m", true}, {"24h", true},
		{"", false}, {"9s", false}, {"0s", false}, {"-2h", false}, {"24h1s", false}, {"2d", false}, {"tomorrow", false},
	} {
		u := branchWithSpec(map[string]any{"templateRef": "main-pg", "ttl": tc.ttl})
		err := c.Create(t.Context(), u, client.DryRunAll)
		if tc.valid && err != nil || !tc.valid && !apierrors.IsInvalid(err) {
			t.Errorf("ttl %q valid=%t, got %v", tc.ttl, tc.valid, err)
		}
	}
}

func testOverrides(t *testing.T, c client.Client) {
	for _, field := range []string{"parentBranchRef", "snapshotRef", "storageClassName", "image", "namespace"} {
		u := branchWithSpec(map[string]any{"templateRef": "main-pg", field: "unapproved"})
		err := c.Create(t.Context(), u, client.DryRunAll, client.FieldValidation(metav1.FieldValidationStrict))
		if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), field) {
			t.Errorf("expected strict validation of %s, got %v", field, err)
		}
	}
}

func branchWithSpec(spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": graft.GroupVersion.String(),
		"kind":       "DatabaseBranch",
		"metadata":   map[string]any{"name": "probe", "namespace": "default"},
		"spec":       spec,
	}}
}
