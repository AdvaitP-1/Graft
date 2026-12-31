// Package grouprestore captures and restores one explicitly approved set of CSI volumes.
package grouprestore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"time"

	group "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumegroupsnapshot/v1"
	snap "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Plan struct {
	Namespace    string            `json:"namespace"`
	Name         string            `json:"name"`
	GroupClass   string            `json:"groupClass"`
	StorageClass string            `json:"storageClass"`
	Selector     map[string]string `json:"selector"`
	Volumes      []Volume          `json:"volumes"`
}

type Volume struct {
	Source string    `json:"source"`
	UID    types.UID `json:"uid"`
	Target string    `json:"target"`
}

const runLabel = "graft.dev/group-run"

// Restore returns only after all target claims bind and their source identities are rechecked.
func Restore(ctx context.Context, c client.Client, p Plan) (err error) {
	driver, err := p.preflight(ctx, c)
	if err != nil {
		return err
	}
	sources, err := p.sources(ctx, c, driver)
	if err != nil {
		return err
	}
	run := restoreRun{id: rand.Text(), namespace: p.Namespace}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			err = errors.Join(err, rollback(cleanup, c, run.attempted, run.id))
		}
	}()
	g := &group.VolumeGroupSnapshot{ObjectMeta: run.metadata(p.Name), Spec: group.VolumeGroupSnapshotSpec{
		VolumeGroupSnapshotClassName: &p.GroupClass,
		Source:                       group.VolumeGroupSnapshotSource{Selector: &metav1.LabelSelector{MatchLabels: p.Selector}},
	}}
	if err := run.create(ctx, c, g); err != nil {
		return fmt.Errorf("create v1 group snapshot: %w", err)
	}
	capture := capture{plan: p, uid: g.UID, driver: driver, sources: sources}
	var members map[string]member
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var err error
		members, err = capture.inspect(ctx, c)
		return members != nil, err
	})
	if err != nil {
		return fmt.Errorf("verify group: %w", err)
	}

	targets := map[string]types.UID{}
	for _, v := range p.Volumes {
		m := members[v.Source]
		claim := &core.PersistentVolumeClaim{ObjectMeta: run.metadata(v.Target), Spec: core.PersistentVolumeClaimSpec{
			AccessModes:      []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
			StorageClassName: &p.StorageClass,
			Resources:        core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: *resource.NewQuantity(m.bytes, resource.BinarySI)}},
			DataSource:       &core.TypedLocalObjectReference{APIGroup: new(snap.GroupName), Kind: "VolumeSnapshot", Name: m.name},
		}}
		if err := run.create(ctx, c, claim); err != nil {
			return fmt.Errorf("restore %s: %w", v.Target, err)
		}
		targets[v.Target] = claim.UID
	}
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		return p.bound(ctx, c, driver, members, targets)
	})
	if err != nil {
		return fmt.Errorf("bind restored claims: %w", err)
	}
	current, err := capture.inspect(ctx, c)
	if err != nil {
		return err
	}
	if !maps.Equal(current, members) {
		return errors.New("group changed during restore")
	}
	return nil
}

type restoreRun struct {
	id, namespace string
	attempted     []client.Object
}

func (r *restoreRun) metadata(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: r.namespace, Labels: map[string]string{runLabel: r.id}}
}

func (r *restoreRun) create(ctx context.Context, c client.Client, o client.Object) error {
	// An interrupted Create may have reached the API server.
	r.attempted = append(r.attempted, o)
	if err := c.Create(ctx, o); err != nil {
		return err
	}
	if o.GetUID() == "" || o.GetLabels()[runLabel] != r.id {
		return fmt.Errorf("missing identity for %s", o.GetName())
	}
	return nil
}

func (p Plan) validate() error {
	if len(validation.IsDNS1123Label(p.Namespace)) > 0 || len(validation.IsDNS1123Subdomain(p.Name)) > 0 || len(p.Selector) == 0 || len(p.Volumes) < 2 {
		return errors.New("expected a namespace, group name, nonempty selector and at least two volumes")
	}
	if len(validation.IsDNS1123Subdomain(p.GroupClass)) > 0 || len(validation.IsDNS1123Subdomain(p.StorageClass)) > 0 {
		return errors.New("expected named group and storage classes")
	}
	if _, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: p.Selector}); err != nil {
		return err
	}
	return p.validateVolumes()
}

func (p Plan) validateVolumes() error {
	seen := map[string]bool{}
	uids := map[types.UID]bool{}
	for _, v := range p.Volumes {
		if v.UID == "" || uids[v.UID] {
			return errors.New("expected a distinct UID for each source")
		}
		uids[v.UID] = true
		for _, name := range []string{v.Source, v.Target} {
			if seen[name] || len(validation.IsDNS1123Subdomain(name)) > 0 {
				return errors.New("expected unique PVC names and pinned source UIDs")
			}
			seen[name] = true
		}
	}
	return nil
}

func (p Plan) preflight(ctx context.Context, c client.Reader) (string, error) {
	if err := p.validate(); err != nil {
		return "", err
	}
	var gc group.VolumeGroupSnapshotClass
	if err := c.Get(ctx, client.ObjectKey{Name: p.GroupClass}, &gc); err != nil {
		return "", fmt.Errorf("v1 group snapshot class unavailable: %w", err)
	}
	var sc storage.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: p.StorageClass}, &sc); err != nil {
		return "", err
	}
	if gc.Driver == "" || gc.Driver != sc.Provisioner || gc.DeletionTimestamp != nil || sc.DeletionTimestamp != nil ||
		gc.DeletionPolicy != snap.VolumeSnapshotContentDelete || value(sc.ReclaimPolicy) != core.PersistentVolumeReclaimDelete ||
		value(sc.VolumeBindingMode) != storage.VolumeBindingImmediate {
		return "", errors.New("group restore requires one driver, Delete policies and immediate binding")
	}
	return gc.Driver, nil
}

func (p Plan) bound(ctx context.Context, c client.Reader, driver string, members map[string]member, targets map[string]types.UID) (bool, error) {
	handles := map[string]bool{}
	for _, m := range members {
		handles[m.sourceHandle] = true
	}
	for _, v := range p.Volumes {
		var claim core.PersistentVolumeClaim
		if err := c.Get(ctx, client.ObjectKey{Name: v.Target, Namespace: p.Namespace}, &claim); err != nil {
			return false, err
		}
		if err := members[v.Source].validateTarget(&claim, targets[v.Target], p.StorageClass); err != nil {
			return false, err
		}
		if claim.Status.Phase != core.ClaimBound {
			return false, nil
		}
		pv, err := boundVolume(ctx, c, &claim, driver)
		if err != nil {
			return false, err
		}
		handle := pv.Spec.CSI.VolumeHandle
		if handles[handle] {
			return false, fmt.Errorf("reused volume for %s", v.Target)
		}
		handles[handle] = true
	}
	return true, nil
}

func (m member) validateTarget(claim *core.PersistentVolumeClaim, uid types.UID, storageClass string) error {
	size := claim.Spec.Resources.Requests.Storage()
	if size == nil || size.Value() < m.bytes || value(claim.Spec.VolumeMode) == core.PersistentVolumeBlock {
		return fmt.Errorf("invalid restore size or mode for %s", claim.Name)
	}
	if !m.allowsDataSourceRef(claim.Spec.DataSourceRef) {
		return fmt.Errorf("conflicting restore reference for %s", claim.Name)
	}
	ref := claim.Spec.DataSource
	if claim.UID != uid || claim.DeletionTimestamp != nil || claim.Status.Phase == core.ClaimLost ||
		value(claim.Spec.StorageClassName) != storageClass || ref == nil || !m.matchesSnapshot(ref.APIGroup, ref.Kind, ref.Name) {
		return fmt.Errorf("invalid restore binding for %s", claim.Name)
	}
	return nil
}

func (m member) allowsDataSourceRef(source *core.TypedObjectReference) bool {
	return source == nil || (source.Namespace == nil && m.matchesSnapshot(source.APIGroup, source.Kind, source.Name))
}

func (m member) matchesSnapshot(apiGroup *string, kind, name string) bool {
	return value(apiGroup) == snap.GroupName && kind == "VolumeSnapshot" && name == m.name
}

func rollback(ctx context.Context, c client.Client, objects []client.Object, run string) error {
	var result error
	for i := len(objects) - 1; i >= 0; i-- {
		want := objects[i]
		expectedUID := want.GetUID()
		err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 2*time.Second, true, func(ctx context.Context) (bool, error) {
			got := want.DeepCopyObject().(client.Object)
			if err := c.Get(ctx, client.ObjectKeyFromObject(want), got); err != nil {
				return true, client.IgnoreNotFound(err)
			}
			if got.GetLabels()[runLabel] != run || (expectedUID != "" && got.GetUID() != expectedUID) {
				return true, nil
			}
			uid, version := got.GetUID(), got.GetResourceVersion()
			if uid == "" || version == "" {
				return false, errors.New("missing rollback identity")
			}
			expectedUID = uid
			err := c.Delete(ctx, got, client.Preconditions{UID: &uid, ResourceVersion: &version})
			if apierrors.IsConflict(err) {
				return false, nil
			}
			return true, client.IgnoreNotFound(err)
		})
		if err != nil {
			result = errors.Join(result, fmt.Errorf("rollback %s: %w", want.GetName(), err))
		}
	}
	return result
}
