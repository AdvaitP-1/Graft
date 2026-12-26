package grouprestore

import (
	"context"
	"errors"
	"testing"
	"time"

	group "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumegroupsnapshot/v1"
	snap "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const driver = "test.csi"

func plan() Plan {
	return Plan{Namespace: "ingest", Name: "capture", Selector: map[string]string{"cluster": "test"}, GroupClass: "group", StorageClass: "immediate",
		Volumes: []Volume{{Source: "data", UID: "uid-data", Target: "copy-data"}, {Source: "wal", UID: "uid-wal", Target: "copy-wal"}}}
}

func object(ns, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("uid-" + name)}
}

func ref(o client.Object) core.ObjectReference {
	return core.ObjectReference{Name: o.GetName(), Namespace: o.GetNamespace(), UID: o.GetUID()}
}

func bind(claim *core.PersistentVolumeClaim) *core.PersistentVolume {
	claim.Status.Phase = core.ClaimBound
	claim.Spec.VolumeName = "pv-" + claim.Name
	pv := &core.PersistentVolume{ObjectMeta: object("", claim.Spec.VolumeName)}
	pv.Spec.ClaimRef = new(ref(claim))
	pv.Spec.CSI = &core.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: "volume-" + claim.Name}
	pv.Status.Phase = core.VolumeBound
	return pv
}

// Model the controller's dynamically provisioned content chain, including its reverse bindings.
func fixture() []client.Object {
	p := plan()
	gc := &group.VolumeGroupSnapshotClass{ObjectMeta: object("", p.GroupClass), Driver: driver, DeletionPolicy: snap.VolumeSnapshotContentDelete}
	sc := &storage.StorageClass{ObjectMeta: object("", p.StorageClass), Provisioner: driver, VolumeBindingMode: new(storage.VolumeBindingImmediate), ReclaimPolicy: new(core.PersistentVolumeReclaimDelete)}
	content := &group.VolumeGroupSnapshotContent{ObjectMeta: object("", "content")}
	content.Spec = group.VolumeGroupSnapshotContentSpec{
		VolumeGroupSnapshotRef: ref(&group.VolumeGroupSnapshot{ObjectMeta: object(p.Namespace, p.Name)}),
		Driver:                 driver, VolumeGroupSnapshotClassName: &p.GroupClass, DeletionPolicy: gc.DeletionPolicy,
	}
	content.Status = &group.VolumeGroupSnapshotContentStatus{ReadyToUse: new(true), VolumeGroupSnapshotHandle: new("group-handle")}
	objects := []client.Object{gc, sc, content}
	for _, v := range p.Volumes {
		claim := &core.PersistentVolumeClaim{ObjectMeta: object(p.Namespace, v.Source)}
		claim.Labels = p.Selector
		pv := bind(claim)
		info := group.VolumeSnapshotInfo{VolumeHandle: pv.Spec.CSI.VolumeHandle, SnapshotHandle: "snapshot-" + v.Source, ReadyToUse: new(true), RestoreSize: new(int64(1 << 30))}
		content.Spec.Source.VolumeHandles = append(content.Spec.Source.VolumeHandles, info.VolumeHandle)
		content.Status.VolumeSnapshotInfoList = append(content.Status.VolumeSnapshotInfoList, info)
		s := &snap.VolumeSnapshot{ObjectMeta: object(p.Namespace, "member-"+v.Source)}
		s.OwnerReferences = []metav1.OwnerReference{{APIVersion: group.SchemeGroupVersion.String(), Kind: "VolumeGroupSnapshot", Name: p.Name, UID: content.Spec.VolumeGroupSnapshotRef.UID}}
		s.Spec.Source.PersistentVolumeClaimName = &v.Source
		m := &snap.VolumeSnapshotContent{ObjectMeta: object("", "content-"+v.Source)}
		s.Status = &snap.VolumeSnapshotStatus{BoundVolumeSnapshotContentName: &m.Name, ReadyToUse: new(true), VolumeGroupSnapshotName: &p.Name, RestoreSize: resource.NewQuantity(*info.RestoreSize, resource.BinarySI)}
		m.Spec.Driver = driver
		m.Spec.DeletionPolicy = gc.DeletionPolicy
		m.Spec.VolumeSnapshotRef = ref(s)
		m.Spec.Source.VolumeHandle = new(info.VolumeHandle)
		m.Status = &snap.VolumeSnapshotContentStatus{ReadyToUse: new(true), VolumeGroupSnapshotHandle: new("group-handle"), SnapshotHandle: new(info.SnapshotHandle), RestoreSize: info.RestoreSize}
		objects = append(objects, claim, pv, s, m)
	}
	return objects
}

func cluster(t *testing.T, objects []client.Object, afterCreate func(client.Object) error) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	register := runtime.NewSchemeBuilder(core.AddToScheme, storage.AddToScheme, snap.AddToScheme, group.AddToScheme)
	if err := register.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			obj.SetUID(types.UID("uid-" + obj.GetName()))
			switch o := obj.(type) {
			case *group.VolumeGroupSnapshot:
				o.Status = &group.VolumeGroupSnapshotStatus{ReadyToUse: new(true), BoundVolumeGroupSnapshotContentName: new("content")}
			case *core.PersistentVolumeClaim:
				if err := c.Create(ctx, bind(o)); err != nil {
					return err
				}
			default:
				t.Fatalf("unexpected workload or resource: %T", obj)
			}
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			if afterCreate != nil {
				return afterCreate(obj)
			}
			return nil
		},
	}).Build()
}

func TestRestoreUsesTheCorrectSnapshotForEachClaim(t *testing.T) {
	c := cluster(t, fixture(), nil)
	p := plan()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := Restore(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	for _, v := range p.Volumes {
		var got core.PersistentVolumeClaim
		if err := c.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: v.Target}, &got); err != nil {
			t.Fatal(err)
		}
		if got.Spec.DataSource.Name != "member-"+v.Source || got.Status.Phase != core.ClaimBound || got.Spec.Resources.Requests.Storage().Value() != 1<<30 {
			t.Fatalf("wrong restore %s: %+v", v.Target, got.Spec)
		}
	}
}

func TestRejectUnsafeCaptureBeforeRestoring(t *testing.T) {
	tests := []struct {
		name, object string
		change       func(client.Object)
	}{
		{"driver mismatch", "group", func(o client.Object) { o.(*group.VolumeGroupSnapshotClass).Driver = "other" }},
		{"delayed binding", "immediate", func(o client.Object) {
			o.(*storage.StorageClass).VolumeBindingMode = new(storage.VolumeBindingWaitForFirstConsumer)
		}},
		{"replaced source", "data", func(o client.Object) { o.SetUID("another") }},
		{"wrong PV claim", "pv-wal", func(o client.Object) { o.(*core.PersistentVolume).Spec.ClaimRef.UID = "another" }},
		{"wrong group", "content", func(o client.Object) {
			o.(*group.VolumeGroupSnapshotContent).Spec.VolumeGroupSnapshotRef.UID = "another"
		}},
		{"incomplete set", "content", func(o client.Object) { o.(*group.VolumeGroupSnapshotContent).Status.VolumeSnapshotInfoList = nil }},
		{"repeated handle", "content", func(o client.Object) {
			members := o.(*group.VolumeGroupSnapshotContent).Status.VolumeSnapshotInfoList
			members[0].SnapshotHandle = members[1].SnapshotHandle
		}},
		{"wrong owner", "member-data", func(o client.Object) { o.(*snap.VolumeSnapshot).OwnerReferences[0].UID = "another" }},
		{"wrong member", "content-data", func(o client.Object) { o.(*snap.VolumeSnapshotContent).Spec.VolumeSnapshotRef.UID = "another" }},
		{"mixed group", "content-wal", func(o client.Object) { o.(*snap.VolumeSnapshotContent).Status.VolumeGroupSnapshotHandle = new("stale") }},
		{"swapped handle", "content-data", func(o client.Object) { o.(*snap.VolumeSnapshotContent).Status.SnapshotHandle = new("snapshot-wal") }},
		{"missing capability", "group", func(o client.Object) { o.SetName("absent") }},
		{"failed snapshot", "member-wal", func(o client.Object) { o.(*snap.VolumeSnapshot).Status.Error = &snap.VolumeSnapshotError{} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := fixture()
			for _, obj := range objects {
				if obj.GetName() == tt.object {
					tt.change(obj)
				}
			}
			c := cluster(t, objects, func(o client.Object) error {
				if _, ok := o.(*core.PersistentVolumeClaim); ok {
					t.Fatalf("created %s on invalid capture", o.GetName())
				}
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := Restore(ctx, c, plan()); err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected rejection, got %v", err)
			}
			assertGone(t, c)
		})
	}
}

func assertGone(t *testing.T, c client.Client) {
	t.Helper()
	p := plan()
	for name, o := range map[string]client.Object{p.Name: &group.VolumeGroupSnapshot{}, "copy-data": &core.PersistentVolumeClaim{}, "copy-wal": &core.PersistentVolumeClaim{}} {
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: p.Namespace, Name: name}, o); !apierrors.IsNotFound(err) {
			t.Fatalf("%s not cleaned up: %v", name, err)
		}
	}
}

func TestLostCreateResponseRollsBackAfterCancellation(t *testing.T) {
	for _, name := range []string{"capture", "copy-data", "copy-wal"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			lost := errors.New("response lost")
			c := cluster(t, fixture(), func(o client.Object) error {
				if o.GetName() == name {
					cancel()
					return lost
				}
				return nil
			})
			if err := Restore(ctx, c, plan()); !errors.Is(err, lost) {
				t.Fatalf("expected lost response, got %v", err)
			}
			assertGone(t, c)
		})
	}
}

func TestMissingMemberDoesNotStartRestore(t *testing.T) {
	objects := fixture()
	c := cluster(t, objects, func(o client.Object) error {
		if _, ok := o.(*core.PersistentVolumeClaim); ok {
			t.Fatalf("created %s with an incomplete snapshot", o.GetName())
		}
		return nil
	})
	p := plan()
	s := &snap.VolumeSnapshot{ObjectMeta: object(p.Namespace, "member-wal")}
	if err := c.Delete(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := Restore(ctx, c, p); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout, got %v", err)
	}
	assertGone(t, c)
}

func TestRollbackPreservesForeignClaim(t *testing.T) {
	p := plan()
	foreign := &core.PersistentVolumeClaim{ObjectMeta: object(p.Namespace, "copy-wal")}
	foreign.UID = "different-run"
	c := cluster(t, append(fixture(), foreign), nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := Restore(ctx, c, p); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("expected name conflict, got %v", err)
	}
	var claim core.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKeyFromObject(foreign), &claim); err != nil || claim.UID != foreign.UID {
		t.Fatalf("lost foreign claim: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: "copy-data"}, &claim); !apierrors.IsNotFound(err) {
		t.Fatalf("partial restore survived: %v", err)
	}
}
