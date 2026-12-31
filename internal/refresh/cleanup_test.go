package refresh

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestRemoveRetriesWithCurrentVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var updated string
		b := zfsBuild(t, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
				if pre == nil || pre.UID == nil || *pre.UID != "base" || pre.ResourceVersion == nil || *pre.ResourceVersion != obj.GetResourceVersion() {
					t.Fatalf("missing claim identity or stale delete preconditions: %+v", pre)
				}
				if updated == "" {
					claim := obj.(*core.PersistentVolumeClaim).DeepCopy()
					claim.Status.Phase = core.ClaimBound
					if err := c.Status().Update(ctx, claim); err != nil {
						t.Fatal(err)
					}
					updated = claim.ResourceVersion
					if updated == obj.GetResourceVersion() {
						t.Fatal("claim version did not advance")
					}
					return apierrors.NewConflict(core.Resource("persistentvolumeclaims"), obj.GetName(), errors.New("claim bound"))
				}
				if *pre.ResourceVersion != updated {
					t.Fatal("retried delete without rereading the claim")
				}
				return c.Delete(ctx, obj, opts...)
			},
		})
		if err := b.remove(ctx, &core.PersistentVolumeClaim{}, false, b.baseUID); err != nil {
			t.Fatal(err)
		}
		if err := b.Get(ctx, client.ObjectKeyFromObject(b.claim(nil)), &core.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected claim to be gone, got %v", err)
		}
	})
}

func TestRemovePinsFirstIdentityAcrossConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		b := zfsBuild(t, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetUID() != "base" {
					t.Fatal("attempted to delete the replacement")
				}
				if err := c.Delete(ctx, obj, opts...); err != nil {
					t.Fatal(err)
				}
				replacement := obj.(*core.PersistentVolumeClaim).DeepCopy()
				replacement.UID, replacement.ResourceVersion = "replacement", ""
				if err := c.Create(ctx, replacement); err != nil {
					t.Fatal(err)
				}
				return apierrors.NewConflict(core.Resource("persistentvolumeclaims"), obj.GetName(), errors.New("replaced"))
			},
		})
		var observed core.PersistentVolumeClaim
		err := b.remove(ctx, &observed, false, "")
		if err == nil || ctx.Err() != nil || observed.UID != "replacement" {
			t.Fatalf("expected rejection after reading replacement, got UID %q and error %v", observed.UID, err)
		}
	})
}

func TestRemoveReturnsPermissionError(t *testing.T) {
	attempts := 0
	denied := apierrors.NewForbidden(core.Resource("persistentvolumeclaims"), "graft-gen-old", errors.New("denied"))
	b := zfsBuild(t, interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			attempts++
			return denied
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := b.remove(ctx, &core.PersistentVolumeClaim{}, false, b.baseUID); !errors.Is(err, denied) || attempts != 1 {
		t.Fatalf("expected one forbidden delete, got %d attempts and error %v", attempts, err)
	}
}
