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

func cluster(t *testing.T, objects []client.Object, afterCreate func(client.Object) error) client.WithWatch {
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
				pv := bind(o)
				for _, item := range objects {
					if sc, ok := item.(*storage.StorageClass); ok {
						pv.Spec.CSI.Driver = sc.Provisioner
					}
				}
				if err := c.Create(ctx, pv); err != nil {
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
		{"missing reclaim policy", "immediate", func(o client.Object) { o.(*storage.StorageClass).ReclaimPolicy = nil }},
		{"missing binding mode", "immediate", func(o client.Object) { o.(*storage.StorageClass).VolumeBindingMode = nil }},
		{"delayed binding", "immediate", func(o client.Object) {
			o.(*storage.StorageClass).VolumeBindingMode = new(storage.VolumeBindingWaitForFirstConsumer)
		}},
		{"duplicate source handle", "pv-wal", func(o client.Object) { o.(*core.PersistentVolume).Spec.CSI.VolumeHandle = "volume-data" }},
		{"replaced source", "data", func(o client.Object) { o.SetUID("another") }},
		{"block claim", "wal", func(o client.Object) {
			o.(*core.PersistentVolumeClaim).Spec.VolumeMode = new(core.PersistentVolumeBlock)
		}},
		{"block snapshot", "content-wal", func(o client.Object) {
			o.(*snap.VolumeSnapshotContent).Spec.SourceVolumeMode = new(core.PersistentVolumeBlock)
		}},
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
			assertCaptureRejected(t, objects, tt.object, tt.change)
		})
	}
}

func assertCaptureRejected(t *testing.T, objects []client.Object, name string, change func(client.Object)) {
	t.Helper()
	if change != nil {
		for _, obj := range objects {
			if obj.GetName() == name {
				change(obj)
			}
		}
	}
	c := cluster(t, objects, func(obj client.Object) error {
		if _, ok := obj.(*core.PersistentVolumeClaim); ok {
			t.Fatalf("restored %s on invalid capture", obj.GetName())
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := Restore(ctx, c, plan()); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected rejection, got %v", err)
	}
	assertGone(t, c)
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

func TestRejectInvalidPlanBeforeDiscovery(t *testing.T) {
	for name, change := range map[string]func(*Plan){
		"duplicate UID":         func(p *Plan) { p.Volumes[1].UID = p.Volumes[0].UID },
		"missing UID":           func(p *Plan) { p.Volumes[0].UID = "" },
		"duplicate name":        func(p *Plan) { p.Volumes[1].Target = p.Volumes[0].Source },
		"empty selector":        func(p *Plan) { p.Selector = nil },
		"invalid storage class": func(p *Plan) { p.StorageClass = "other/class" },
		"missing group class":   func(p *Plan) { p.GroupClass = "" },
	} {
		t.Run(name, func(t *testing.T) {
			p := plan()
			change(&p)
			if err := p.validate(); err == nil {
				t.Fatal("invalid plan accepted")
			}
		})
	}
}

func TestRejectMutatedRestoreBindings(t *testing.T) {
	for name, change := range map[string]func(*core.PersistentVolumeClaim){
		"missing source":    func(c *core.PersistentVolumeClaim) { c.Spec.DataSource = nil },
		"wrong source kind": func(c *core.PersistentVolumeClaim) { c.Spec.DataSource.Kind = "PersistentVolumeClaim" },
		"undersized": func(c *core.PersistentVolumeClaim) {
			c.Spec.Resources.Requests[core.ResourceStorage] = resource.MustParse("1Mi")
		},
		"block": func(c *core.PersistentVolumeClaim) { c.Spec.VolumeMode = new(core.PersistentVolumeBlock) },
		"different source": func(c *core.PersistentVolumeClaim) {
			c.Spec.DataSourceRef = &core.TypedObjectReference{APIGroup: new(snap.GroupName), Kind: "VolumeSnapshot", Name: "member-data"}
		},
		"cross namespace": func(c *core.PersistentVolumeClaim) {
			c.Spec.DataSourceRef = &core.TypedObjectReference{APIGroup: new(snap.GroupName), Kind: "VolumeSnapshot", Name: "member-wal", Namespace: new("other")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var c client.Client
			c = cluster(t, fixture(), func(obj client.Object) error {
				if obj.GetName() == "copy-wal" {
					change(obj.(*core.PersistentVolumeClaim))
					if err := c.Update(t.Context(), obj); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := Restore(ctx, c, plan()); err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected invalid binding rejection, got %v", err)
			}
			assertGone(t, c)
		})
	}
}

func TestRestoreRollsBackIfMemberContentIsReplacedAfterBinding(t *testing.T) {
	created := 0
	base := cluster(t, fixture(), func(o client.Object) error {
		if _, ok := o.(*core.PersistentVolumeClaim); ok {
			created++
		}
		return nil
	})
	p := plan()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if key.Name == "content-wal" && created == len(p.Volumes) {
				obj.SetUID("replacement")
			}
			return nil
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := Restore(ctx, c, p); err == nil || err.Error() != "group changed during restore" {
		t.Fatalf("expected changed member identity rejection, got %v", err)
	}
	assertGone(t, c)
}

func TestRollbackRechecksOwnershipAfterConflict(t *testing.T) {
	for name, preserve := range map[string]bool{"label removed": true, "status changed": false} {
		t.Run(name, func(t *testing.T) {
			claim := &core.PersistentVolumeClaim{ObjectMeta: object("ingest", "copy-data")}
			claim.Labels = map[string]string{runLabel: "run"}
			base := fake.NewClientBuilder().WithObjects(claim).Build()
			attempts := 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					conditions := new(client.DeleteOptions).ApplyOptions(opts).Preconditions
					if conditions == nil || value(conditions.UID) != claim.UID || value(conditions.ResourceVersion) != obj.GetResourceVersion() {
						t.Fatal("missing rollback preconditions")
					}
					attempts++
					if attempts == 1 {
						if preserve {
							obj.SetLabels(nil)
							if err := c.Update(ctx, obj); err != nil {
								t.Fatal(err)
							}
						}
						return apierrors.NewConflict(core.Resource("persistentvolumeclaims"), obj.GetName(), errors.New("changed"))
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			if err := rollback(t.Context(), c, []client.Object{claim}, "run"); err != nil {
				t.Fatal(err)
			}
			err := c.Get(t.Context(), client.ObjectKeyFromObject(claim), &core.PersistentVolumeClaim{})
			if (preserve && err != nil) || (!preserve && !apierrors.IsNotFound(err)) {
				t.Fatalf("unexpected rollback result: %v", err)
			}
		})
	}
}

func withoutSizes(driver string) []client.Object {
	objects := fixture()
	capacity := func(name string) core.ResourceList {
		size := "2Gi"
		if name == "wal" {
			size = "1Gi"
		}
		return core.ResourceList{core.ResourceStorage: resource.MustParse(size)}
	}
	for _, o := range objects {
		switch item := o.(type) {
		case *group.VolumeGroupSnapshotClass:
			item.Driver = driver
		case *storage.StorageClass:
			item.Provisioner = driver
		case *group.VolumeGroupSnapshotContent:
			item.Spec.Driver = driver
			for i := range item.Status.VolumeSnapshotInfoList {
				item.Status.VolumeSnapshotInfoList[i].RestoreSize = nil
			}
		case *snap.VolumeSnapshot:
			item.Status.RestoreSize = nil
		case *snap.VolumeSnapshotContent:
			item.Spec.Driver = driver
			item.Status.RestoreSize = nil
		case *core.PersistentVolume:
			item.Spec.CSI.Driver = driver
			item.Spec.Capacity = capacity(item.Spec.ClaimRef.Name)
		case *core.PersistentVolumeClaim:
			item.Status.Capacity = capacity(item.Name)
		}
	}
	return objects
}

func TestLonghornUsesVerifiedCapacityWhenAllSizesAreAbsent(t *testing.T) {
	c := cluster(t, withoutSizes(longhornDriver), nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	p := plan()
	if err := Restore(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	for _, v := range p.Volumes {
		var pvc core.PersistentVolumeClaim
		if err := c.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: v.Target}, &pvc); err != nil {
			t.Fatal(err)
		}
		if pvc.Spec.Resources.Requests.Storage().Value() != map[string]int64{"data": 2 << 30, "wal": 1 << 30}[v.Source] {
			t.Fatalf("wrong size for %s", v.Target)
		}
	}
}

func TestRejectUnverifiedRestoreSizes(t *testing.T) {
	for _, tt := range []struct {
		name, driver, object string
		change               func(client.Object)
	}{
		{"unknown driver", driver, "", nil},
		{"missing claim capacity", longhornDriver, "wal", func(o client.Object) { o.(*core.PersistentVolumeClaim).Status.Capacity = nil }},
		{"missing PV capacity", longhornDriver, "pv-wal", func(o client.Object) { o.(*core.PersistentVolume).Spec.Capacity = nil }},
		{"different capacities", longhornDriver, "pv-wal", func(o client.Object) {
			o.(*core.PersistentVolume).Spec.Capacity[core.ResourceStorage] = resource.MustParse("2Gi")
		}},
		{"partial group sizes", longhornDriver, "content", func(o client.Object) {
			o.(*group.VolumeGroupSnapshotContent).Status.VolumeSnapshotInfoList[1].RestoreSize = new(int64(2 << 30))
		}},
		{"partial snapshot sizes", longhornDriver, "member-wal", func(o client.Object) {
			o.(*snap.VolumeSnapshot).Status.RestoreSize = resource.NewQuantity(2<<30, resource.BinarySI)
		}},
		{"partial content sizes", longhornDriver, "content-wal", func(o client.Object) { o.(*snap.VolumeSnapshotContent).Status.RestoreSize = new(int64(2 << 30)) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			objects := withoutSizes(tt.driver)
			assertCaptureRejected(t, objects, tt.object, tt.change)
		})
	}
}

func TestRollbackKeepsFirstUIDAfterLostCreateResponse(t *testing.T) {
	claim := &core.PersistentVolumeClaim{ObjectMeta: object("ingest", "copy-data")}
	claim.Labels = map[string]string{runLabel: "run"}
	base := fake.NewClientBuilder().WithObjects(claim).Build()
	attempted := claim.DeepCopy()
	attempted.UID = ""
	c := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetUID() != claim.UID {
				t.Fatal("tried to delete the replacement")
			}
			if err := c.Delete(ctx, obj, opts...); err != nil {
				t.Fatal(err)
			}
			replacement := claim.DeepCopy()
			replacement.UID = "other"
			replacement.ResourceVersion = ""
			if err := c.Create(ctx, replacement); err != nil {
				t.Fatal(err)
			}
			return apierrors.NewConflict(core.Resource("persistentvolumeclaims"), obj.GetName(), errors.New("replaced"))
		},
	})
	if err := rollback(t.Context(), c, []client.Object{attempted}, "run"); err != nil {
		t.Fatal(err)
	}
	var current core.PersistentVolumeClaim
	if err := base.Get(t.Context(), client.ObjectKeyFromObject(claim), &current); err != nil || current.UID != "other" {
		t.Fatalf("replacement missing: %v", err)
	}
}

func TestRestoreRejectsUnexpectedMemberOnLaterPage(t *testing.T) {
	c := interceptor.NewClient(cluster(t, fixture(), nil), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			snapshots, ok := list.(*snap.VolumeSnapshotList)
			if !ok {
				return c.List(ctx, list, opts...)
			}
			options := new(client.ListOptions).ApplyOptions(opts)
			if options.Namespace != plan().Namespace || options.Limit == 0 {
				t.Error("expected bounded snapshot list")
			}
			if options.Continue == "next" {
				snapshots.Items = []snap.VolumeSnapshot{{ObjectMeta: object(plan().Namespace, "extra"), Status: &snap.VolumeSnapshotStatus{VolumeGroupSnapshotName: new(plan().Name)}}}
				return nil
			}
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			snapshots.Continue = "next"
			return nil
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := Restore(ctx, c, plan()); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected invalid owner rejection, got %v", err)
	}
	assertGone(t, c)
}
