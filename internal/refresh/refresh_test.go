package refresh

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	"github.com/AdvaitP-1/Graft/internal/scheme"
	snapshot "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func pilot(t *testing.T, hooks interceptor.Funcs) Runner {
	t.Helper()
	scheme, err := scheme.New()
	if err != nil {
		t.Fatal(err)
	}
	template := &graft.DatabaseTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "db", UID: "template"},
		Spec:       graft.DatabaseTemplateSpec{Managed: true, StorageClassName: "storage", Engine: "postgres"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(template).WithStatusSubresource(template).WithInterceptorFuncs(hooks).Build()
	return Runner{Client: c, Template: client.ObjectKeyFromObject(template), PreviewNamespace: "preview",
		Size: resource.MustParse("2Gi"), FreshFor: time.Hour, SnapshotClass: "snap", SourceSecret: "source", Policy: "rules", ImportImage: "worker"}
}

func TestRefreshBoundaries(t *testing.T) {
	for _, failure := range []string{"none", "build", "snapshot", "restore interrupted", "verify", "expired", "conflict", "lost response"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			restoreInterrupted := errors.New("connection closed after restore allocation")
			var verified bool
			hooks := interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, item client.Object, opts ...client.CreateOption) error {
					item.SetUID(types.UID("uid-" + item.GetName()))
					switch obj := item.(type) {
					case *core.PersistentVolumeClaim:
						if obj.Labels[stageLabel] == "build" {
							if obj.Spec.DataSource != nil || obj.Spec.DataSourceRef != nil {
								t.Fatal("inherited source storage")
							}
						} else if ref := obj.Spec.DataSource; ref == nil || ref.Kind != "VolumeSnapshot" || ref.Name+checkSuffix != obj.Name {
							t.Fatal("did not verify the candidate")
						} else if failure == "restore interrupted" {
							if err := c.Create(ctx, obj.DeepCopy(), opts...); err != nil {
								t.Fatal(err)
							}
							return restoreInterrupted
						}
					case *core.Pod:
						stage := obj.Labels[stageLabel]
						if obj.Spec.AutomountServiceAccountToken == nil || *obj.Spec.AutomountServiceAccountToken {
							t.Fatal("worker received API token")
						}
						hasSource := false
						for _, v := range obj.Spec.Volumes {
							if v.Secret != nil {
								hasSource = true
							}
						}
						if hasSource != (stage == "build") {
							t.Fatal("unexpected access to source credentials")
						}
						obj.Status.Phase = core.PodSucceeded
						if failure == stage {
							obj.Status.Phase = core.PodFailed
						}
						verified = stage == "verify" && obj.Status.Phase == core.PodSucceeded
					case *snapshot.VolumeSnapshot:
						size := resource.MustParse("2Gi")
						obj.Status = &snapshot.VolumeSnapshotStatus{ReadyToUse: new(true), RestoreSize: &size, BoundVolumeSnapshotContentName: new("bound")}
						if failure == "snapshot" {
							obj.Status.Error = &snapshot.VolumeSnapshotError{}
						}
					}
					return c.Create(ctx, item, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if sub != "status" || !verified {
						t.Fatal("unverified publication")
					}
					if failure == "conflict" {
						return apierrors.NewConflict(graft.GroupVersion.WithResource("databasetemplates").GroupResource(), obj.GetName(), errors.New("lost race"))
					}
					if err := c.Status().Update(ctx, obj, opts...); err != nil {
						return err
					}
					if failure == "lost response" {
						return errors.New("connection closed after write")
					}
					return nil
				},
			}
			r := pilot(t, hooks)
			if failure == "expired" {
				r.FreshFor = time.Nanosecond
			}
			ctx := t.Context()
			err := r.Run(ctx)
			if (err == nil) != (failure == "none") {
				t.Fatalf("unexpected refresh result: %v", err)
			}
			if failure == "restore interrupted" && !errors.Is(err, restoreInterrupted) {
				t.Fatalf("lost restore error: %v", err)
			}
			if failure == "conflict" && (!apierrors.IsConflict(err) || !strings.HasPrefix(err.Error(), "template publication conflict:")) {
				t.Fatalf("missing publication conflict: %v", err)
			}
			template, err := r.template(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var pods core.PodList
			var claims core.PersistentVolumeClaimList
			var snaps snapshot.VolumeSnapshotList
			for _, list := range []client.ObjectList{&pods, &claims, &snaps} {
				if err := r.List(ctx, list); err != nil {
					t.Fatal(err)
				}
			}
			if len(pods.Items) != 0 {
				t.Fatal("worker left behind")
			}
			if failure == "none" || failure == "lost response" {
				g := template.Status.Active
				if g == nil || len(snaps.Items) != 1 || len(claims.Items) != 1 || string(snaps.Items[0].UID) != g.SnapshotUID || claims.Items[0].Name != g.SnapshotRef {
					t.Fatal("missing published snapshot or its base")
				}
			} else if template.Status.Active != nil || len(claims.Items)+len(snaps.Items) != 0 {
				t.Fatal("failed candidate published or leaked")
			}
		})
	}
}

func TestSweepPreservesLiveAndForeignClaims(t *testing.T) {
	ctx := t.Context()
	r := pilot(t, interceptor.Funcs{})
	template, err := r.template(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"abandoned", "young", "foreign", "active"} {
		b := build{Runner: r, template: template, name: "graft-gen-" + name}
		pvc := b.claim(nil)
		pvc.UID = types.UID(name)
		pvc.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
		switch name {
		case "young":
			pvc.CreationTimestamp = metav1.Now()
		case "foreign":
			pvc.Labels[templateLabel] = "other"
		case "active":
			template.Status.Active = &graft.SnapshotGeneration{SnapshotRef: b.name, SnapshotUID: "live"}
		}
		if err := r.Create(ctx, pvc); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Status().Update(ctx, template); err != nil {
		t.Fatal(err)
	}
	if err := r.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	var list core.PersistentVolumeClaimList
	if err := r.List(ctx, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("retained %d claims", len(list.Items))
	}
	for _, pvc := range list.Items {
		if pvc.UID == "abandoned" {
			t.Fatal("leaked abandoned build")
		}
	}
}

func TestSweepRefusesReplacedBase(t *testing.T) {
	ctx := t.Context()
	r := pilot(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if claims, ok := list.(*core.PersistentVolumeClaimList); ok {
				claims.Items[0].UID = "original"
			}
			return nil
		},
	})
	template, err := r.template(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b := build{Runner: r, template: template, name: "graft-gen-reused"}
	claim := b.claim(nil)
	claim.UID = "replacement"
	claim.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	if err := r.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if err := r.Collect(ctx); err == nil {
		t.Fatal("accepted a replaced claim")
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(claim), claim); err != nil {
		t.Fatal(err)
	}
}
