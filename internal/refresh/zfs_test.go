package refresh

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	snapshot "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func zfsBuild(t *testing.T, hooks interceptor.Funcs) build {
	t.Helper()
	r := pilot(t, hooks)
	r.ZFSNamespace = "openebs"
	template, err := r.template(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b := build{Runner: r, template: template, name: "graft-gen-old", baseUID: "base", snapshotUID: "candidate"}
	base := b.claim(nil)
	base.UID = "base"
	base.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	base.Spec.VolumeName = "pv-base"
	snap := b.snapshot()
	snap.UID = "candidate"
	snap.Status = &snapshot.VolumeSnapshotStatus{ReadyToUse: new(true), BoundVolumeSnapshotContentName: new("snapcontent-candidate")}
	for _, obj := range []client.Object{base, snap} {
		if err := r.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func TestReclamationResumesAfterSnapshotDeletion(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	reads := 0
	var recorded bool
	b := zfsBuild(t, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*unstructured.Unstructured); !ok {
				return c.Get(ctx, key, obj, opts...)
			}
			gvk := schema.GroupVersionKind{Group: "zfs.openebs.io", Version: "v1", Kind: "ZFSSnapshot"}
			if obj.GetObjectKind().GroupVersionKind() != gvk || key.String() != "openebs/snapshot-candidate" {
				t.Fatalf("unexpected backend lookup %s %s", obj.GetObjectKind().GroupVersionKind(), key)
			}
			reads++
			switch reads {
			case 1:
				obj.SetLabels(map[string]string{"openebs.io/persistent-volume": "pv-base"})
			case 2:
				stop()
			case 3:
				return apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: "zfssnapshots"}, key.Name)
			default:
				t.Fatal("unexpected backend read")
			}
			return nil
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			body, err := patch.Data(obj)
			if err != nil {
				t.Fatal(err)
			}
			var meta metav1.PartialObjectMetadata
			if err := json.Unmarshal(body, &meta); err != nil {
				t.Fatal(err)
			}
			if meta.ResourceVersion == "" || meta.Annotations[snapshotBarrierKey] != "openebs/snapshot-candidate" {
				t.Fatal("missing conditional recovery record")
			}
			recorded = true
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			switch obj.(type) {
			case *snapshot.VolumeSnapshot:
				if !recorded {
					t.Fatal("snapshot deleted before recording backend identity")
				}
			case *core.PersistentVolumeClaim:
				if reads != 3 {
					t.Fatal("base removed before backend reclamation")
				}
			default:
				t.Fatalf("unexpected deletion %T", obj)
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	if err := b.destroy(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected interrupted cleanup, got %v", err)
	}
	key := client.ObjectKey{Namespace: b.template.Namespace, Name: b.name}
	if err := b.Get(t.Context(), key, &snapshot.VolumeSnapshot{}); !apierrors.IsNotFound(err) {
		t.Fatalf("snapshot remains: %v", err)
	}
	if err := b.Get(t.Context(), key, &core.PersistentVolumeClaim{}); err != nil {
		t.Fatalf("base unavailable for later collection: %v", err)
	}
	if err := b.Runner.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.Get(t.Context(), key, &core.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
		t.Fatalf("base not reclaimed: %v", err)
	}
}

func TestZFSBarrierRejectsUnsafeCleanup(t *testing.T) {
	for _, failure := range []string{"missing", "wrong volume", "wrong snapshot", "denied", "patch conflict", "wrong namespace"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			b := zfsBuild(t, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*unstructured.Unstructured); !ok {
						return c.Get(ctx, key, obj, opts...)
					}
					switch failure {
					case "missing":
						return apierrors.NewNotFound(schema.GroupResource{Resource: "zfssnapshots"}, key.Name)
					case "denied":
						return errors.New("denied")
					case "wrong volume":
						obj.SetLabels(map[string]string{"openebs.io/persistent-volume": "other"})
					default:
						obj.SetLabels(map[string]string{"openebs.io/persistent-volume": "pv-base"})
					}
					return nil
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if failure != "patch conflict" {
						t.Fatal("recorded an unverified snapshot")
					}
					return apierrors.NewConflict(core.Resource("persistentvolumeclaims"), obj.GetName(), errors.New("replaced"))
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					t.Fatal("deleted storage without establishing backend identity")
					return nil
				},
			})
			switch failure {
			case "wrong snapshot":
				b.snapshotUID = "replacement"
			case "wrong namespace":
				var base core.PersistentVolumeClaim
				if err := b.Get(ctx, client.ObjectKey{Namespace: b.template.Namespace, Name: b.name}, &base); err != nil {
					t.Fatal(err)
				}
				base.Annotations = map[string]string{snapshotBarrierKey: "another/snapshot-candidate"}
				if err := b.Update(ctx, &base); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.destroy(ctx); err == nil {
				t.Fatal("unsafe cleanup succeeded")
			}
		})
	}
}

func TestZFSBarrierRejectsInvalidRecoveryIdentity(t *testing.T) {
	for _, tc := range []struct{ name, uid, record string }{
		{"replaced", "candidate", "openebs/snapshot-replacement"},
		{"missing UID", "", "openebs/snapshot-"},
		{"nested path", "", "openebs/snapshot-candidate/other"},
		{"wrong prefix", "", "openebs/volume-candidate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			b := zfsBuild(t, interceptor.Funcs{})
			b.snapshotUID = tc.uid
			var base core.PersistentVolumeClaim
			if err := b.Get(ctx, client.ObjectKey{Namespace: b.template.Namespace, Name: b.name}, &base); err != nil {
				t.Fatal(err)
			}
			base.Annotations = map[string]string{snapshotBarrierKey: tc.record}
			if err := b.Update(ctx, &base); err != nil {
				t.Fatal(err)
			}
			key, err := b.snapshotBarrier(ctx)
			if err == nil || key != (client.ObjectKey{}) || b.snapshotUID != tc.uid {
				t.Fatalf("unexpected recovery result: key=%v uid=%q err=%v", key, b.snapshotUID, err)
			}
		})
	}
}
