package grouprestore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/AdvaitP-1/Graft/internal/inventory"
	group "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumegroupsnapshot/v1"
	snap "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type capture struct {
	plan    Plan
	uid     types.UID
	driver  string
	sources map[string]sourceVolume
}

const longhornDriver = "driver.longhorn.io"

type sourceVolume struct {
	name     string
	capacity int64
}

type member struct {
	name, sourceHandle, snapshotHandle, groupHandle string
	uid, contentUID, groupContentUID                types.UID
	bytes                                           int64
	fromCapacity                                    bool
}

func value[T any](p *T) T {
	if p != nil {
		return *p
	}
	var zero T
	return zero
}

func matches(ref *core.ObjectReference, obj client.Object) bool {
	return ref != nil && obj.GetUID() != "" && ref.UID == obj.GetUID() && ref.Namespace == obj.GetNamespace() && ref.Name == obj.GetName()
}

func boundVolume(ctx context.Context, c client.Reader, claim *core.PersistentVolumeClaim, driver string) (*core.PersistentVolume, error) {
	var pv core.PersistentVolume
	if err := c.Get(ctx, client.ObjectKey{Name: claim.Spec.VolumeName}, &pv); err != nil {
		return nil, err
	}
	csi := pv.Spec.CSI
	if value(claim.Spec.VolumeMode) == core.PersistentVolumeBlock || !matches(pv.Spec.ClaimRef, claim) || pv.DeletionTimestamp != nil || pv.Status.Phase != core.VolumeBound ||
		csi == nil || csi.Driver != driver || csi.VolumeHandle == "" || value(pv.Spec.VolumeMode) == core.PersistentVolumeBlock {
		return nil, fmt.Errorf("expected bound CSI filesystem for %s", claim.Name)
	}
	return &pv, nil
}

func (p Plan) sources(ctx context.Context, c client.Reader, driver string) (map[string]sourceVolume, error) {
	var claims core.PersistentVolumeClaimList
	if err := c.List(ctx, &claims, client.InNamespace(p.Namespace), client.MatchingLabels(p.Selector), client.Limit(len(p.Volumes)+1)); err != nil {
		return nil, err
	}
	expected := map[string]types.UID{}
	for _, v := range p.Volumes {
		expected[v.Source] = v.UID
	}
	if claims.Continue != "" || len(claims.Items) != len(expected) {
		return nil, errors.New("selector did not match exact source set")
	}
	result := map[string]sourceVolume{}
	for i := range claims.Items {
		claim := &claims.Items[i]
		if claim.UID == "" || expected[claim.Name] != claim.UID || claim.DeletionTimestamp != nil || claim.Status.Phase != core.ClaimBound {
			return nil, fmt.Errorf("unexpected or unbound source %s", claim.Name)
		}
		pv, err := boundVolume(ctx, c, claim, driver)
		if err != nil {
			return nil, err
		}
		handle := pv.Spec.CSI.VolumeHandle
		if _, exists := result[handle]; exists {
			return nil, errors.New("duplicate source volume handle")
		}
		source := sourceVolume{name: claim.Name}
		if driver == longhornDriver {
			capacity := claim.Status.Capacity.Storage()
			bytes, exact := capacity.AsInt64()
			if !exact || bytes <= 0 || capacity.Cmp(*pv.Spec.Capacity.Storage()) != 0 {
				return nil, fmt.Errorf("unverified source capacity for %s", claim.Name)
			}
			source.capacity = bytes
		}
		result[handle] = source
	}
	return result, nil
}

// A nil result with no error means the CSI controllers have not finished binding.
func (a capture) inspect(ctx context.Context, c client.Reader) (map[string]member, error) {
	var g group.VolumeGroupSnapshot
	if err := c.Get(ctx, client.ObjectKey{Name: a.plan.Name, Namespace: a.plan.Namespace}, &g); err != nil {
		return nil, err
	}
	selector := g.Spec.Source.Selector
	if g.UID != a.uid || g.DeletionTimestamp != nil || selector == nil || len(selector.MatchExpressions) != 0 ||
		!maps.Equal(a.plan.Selector, selector.MatchLabels) || value(g.Spec.VolumeGroupSnapshotClassName) != a.plan.GroupClass ||
		g.Status != nil && g.Status.Error != nil {
		return nil, errors.New("group snapshot changed or failed")
	}
	if g.Status == nil || !value(g.Status.ReadyToUse) {
		return nil, nil
	}
	current, err := a.plan.sources(ctx, c, a.driver)
	if err != nil {
		return nil, err
	}
	if !maps.Equal(a.sources, current) {
		return nil, errors.New("source bindings changed during capture")
	}
	var gc group.VolumeGroupSnapshotContent
	if err := c.Get(ctx, client.ObjectKey{Name: value(g.Status.BoundVolumeGroupSnapshotContentName)}, &gc); err != nil {
		return nil, err
	}
	expected, err := a.expectedMembers(&g, &gc)
	if err != nil {
		return nil, err
	}
	return a.resolve(ctx, c, &g, expected)
}

func (a capture) expectedMembers(g *group.VolumeGroupSnapshot, gc *group.VolumeGroupSnapshotContent) (map[string]member, error) {
	if gc.UID == "" || gc.DeletionTimestamp != nil || !matches(&gc.Spec.VolumeGroupSnapshotRef, g) || gc.Spec.Driver != a.driver ||
		value(gc.Spec.VolumeGroupSnapshotClassName) != a.plan.GroupClass || gc.Spec.DeletionPolicy != snap.VolumeSnapshotContentDelete ||
		gc.Spec.Source.GroupSnapshotHandles != nil || !slices.Equal(slices.Sorted(maps.Keys(a.sources)), slices.Sorted(slices.Values(gc.Spec.Source.VolumeHandles))) {
		return nil, errors.New("invalid group content binding")
	}
	status := gc.Status
	if status == nil || !value(status.ReadyToUse) || status.Error != nil || value(status.VolumeGroupSnapshotHandle) == "" || len(status.VolumeSnapshotInfoList) != len(a.sources) {
		return nil, errors.New("incomplete group content")
	}
	expected := map[string]member{}
	seen := map[string]bool{}
	fromCapacity := a.driver == longhornDriver && !slices.ContainsFunc(status.VolumeSnapshotInfoList, func(info group.VolumeSnapshotInfo) bool {
		return info.RestoreSize != nil
	})
	for _, i := range status.VolumeSnapshotInfoList {
		source, ok := a.sources[i.VolumeHandle]
		if !ok || expected[source.name].sourceHandle != "" || i.SnapshotHandle == "" || seen[i.SnapshotHandle] || !value(i.ReadyToUse) {
			return nil, errors.New("incomplete or duplicate member in group content")
		}
		size := value(i.RestoreSize)
		if fromCapacity {
			size = source.capacity
		}
		if size <= 0 || (source.capacity > 0 && size != source.capacity) {
			return nil, fmt.Errorf("invalid group restore size for %s", source.name)
		}
		seen[i.SnapshotHandle] = true
		expected[source.name] = member{
			sourceHandle:    i.VolumeHandle,
			snapshotHandle:  i.SnapshotHandle,
			bytes:           size,
			fromCapacity:    fromCapacity,
			groupHandle:     *status.VolumeGroupSnapshotHandle,
			groupContentUID: gc.UID,
		}
	}
	return expected, nil
}

func (a capture) resolve(ctx context.Context, c client.Reader, g *group.VolumeGroupSnapshot, expected map[string]member) (map[string]member, error) {
	members := map[string]member{}
	pending := false
	err := inventory.Walk(ctx, c, func(list *snap.VolumeSnapshotList) error {
		for i := range list.Items {
			s := &list.Items[i]
			if !belongsTo(s, g) {
				if s.Status != nil && value(s.Status.VolumeGroupSnapshotName) == g.Name {
					return fmt.Errorf("invalid group owner for %s", s.Name)
				}
				continue
			}
			source := value(s.Spec.Source.PersistentVolumeClaimName)
			m, ok := expected[source]
			if !ok || members[source].uid != "" || s.DeletionTimestamp != nil || s.Spec.Source.VolumeSnapshotContentName != nil || s.Status != nil && s.Status.Error != nil {
				return fmt.Errorf("invalid group member %s", s.Name)
			}
			if s.Status == nil || !value(s.Status.ReadyToUse) || s.Status.VolumeGroupSnapshotName == nil {
				pending = true
				continue
			}
			if *s.Status.VolumeGroupSnapshotName != g.Name {
				return fmt.Errorf("wrong group for snapshot %s", s.Name)
			}
			var content snap.VolumeSnapshotContent
			if err := c.Get(ctx, client.ObjectKey{Name: value(s.Status.BoundVolumeSnapshotContentName)}, &content); err != nil {
				return err
			}
			if !m.valid(s, &content, a.driver) {
				return fmt.Errorf("invalid member binding for %s", source)
			}
			m.name, m.uid, m.contentUID = s.Name, s.UID, content.UID
			members[source] = m
		}
		return nil
	}, client.InNamespace(g.Namespace))
	if err != nil {
		return nil, err
	}
	if pending || len(members) != len(expected) {
		return nil, nil
	}
	return members, nil
}

func belongsTo(s *snap.VolumeSnapshot, g *group.VolumeGroupSnapshot) bool {
	for _, owner := range s.OwnerReferences {
		if owner.Kind == "VolumeGroupSnapshot" && owner.APIVersion == group.SchemeGroupVersion.String() && owner.Name == g.Name && owner.UID == g.UID {
			return true
		}
	}
	return false
}

func (m member) valid(s *snap.VolumeSnapshot, c *snap.VolumeSnapshotContent, driver string) bool {
	spec, status := c.Spec, c.Status
	return c.UID != "" && c.DeletionTimestamp == nil && matches(&spec.VolumeSnapshotRef, s) &&
		value(spec.SourceVolumeMode) != core.PersistentVolumeBlock && spec.Driver == driver && spec.DeletionPolicy == snap.VolumeSnapshotContentDelete &&
		spec.Source.SnapshotHandle == nil && value(spec.Source.VolumeHandle) == m.sourceHandle &&
		status != nil && status.Error == nil && value(status.ReadyToUse) && value(status.VolumeGroupSnapshotHandle) == m.groupHandle &&
		value(status.SnapshotHandle) == m.snapshotHandle && m.validSizes(s.Status, status)
}

func (m member) validSizes(snapshot *snap.VolumeSnapshotStatus, content *snap.VolumeSnapshotContentStatus) bool {
	if m.fromCapacity {
		return snapshot.RestoreSize == nil && content.RestoreSize == nil
	}
	return value(content.RestoreSize) == m.bytes && snapshot.RestoreSize != nil && snapshot.RestoreSize.Value() == m.bytes
}
