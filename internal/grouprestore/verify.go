package grouprestore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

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
	sources map[string]string
}

type member struct {
	name, sourceHandle, snapshotHandle, groupHandle string
	uid, contentUID, groupContentUID                types.UID
	bytes                                           int64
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

func volumeHandle(ctx context.Context, c client.Reader, claim *core.PersistentVolumeClaim, driver string) (string, error) {
	var pv core.PersistentVolume
	if err := c.Get(ctx, client.ObjectKey{Name: claim.Spec.VolumeName}, &pv); err != nil {
		return "", err
	}
	csi := pv.Spec.CSI
	if !matches(pv.Spec.ClaimRef, claim) || pv.DeletionTimestamp != nil || pv.Status.Phase != core.VolumeBound ||
		csi == nil || csi.Driver != driver || csi.VolumeHandle == "" || value(pv.Spec.VolumeMode) == core.PersistentVolumeBlock {
		return "", fmt.Errorf("expected bound CSI filesystem for %s", claim.Name)
	}
	return csi.VolumeHandle, nil
}

func (p Plan) sources(ctx context.Context, c client.Reader, driver string) (map[string]string, error) {
	var claims core.PersistentVolumeClaimList
	if err := c.List(ctx, &claims, client.InNamespace(p.Namespace), client.MatchingLabels(p.Selector)); err != nil {
		return nil, err
	}
	expected := map[string]types.UID{}
	for _, v := range p.Volumes {
		expected[v.Source] = v.UID
	}
	if len(claims.Items) != len(expected) {
		return nil, errors.New("selector did not match exact source set")
	}
	result := map[string]string{}
	for i := range claims.Items {
		claim := &claims.Items[i]
		if claim.UID == "" || expected[claim.Name] != claim.UID || claim.DeletionTimestamp != nil || claim.Status.Phase != core.ClaimBound {
			return nil, fmt.Errorf("unexpected or unbound source %s", claim.Name)
		}
		handle, err := volumeHandle(ctx, c, claim, driver)
		if err != nil {
			return nil, err
		}
		if result[handle] != "" {
			return nil, errors.New("duplicate source volume handle")
		}
		result[handle] = claim.Name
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
		return nil, errors.New("source handles changed during capture")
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
	for _, i := range status.VolumeSnapshotInfoList {
		source := a.sources[i.VolumeHandle]
		if source == "" || expected[source].sourceHandle != "" || i.SnapshotHandle == "" || seen[i.SnapshotHandle] || !value(i.ReadyToUse) || value(i.RestoreSize) <= 0 {
			return nil, errors.New("incomplete or duplicate member in group content")
		}
		seen[i.SnapshotHandle] = true
		expected[source] = member{
			sourceHandle:    i.VolumeHandle,
			snapshotHandle:  i.SnapshotHandle,
			bytes:           *i.RestoreSize,
			groupHandle:     *status.VolumeGroupSnapshotHandle,
			groupContentUID: gc.UID,
		}
	}
	return expected, nil
}

func (a capture) resolve(ctx context.Context, c client.Reader, g *group.VolumeGroupSnapshot, expected map[string]member) (map[string]member, error) {
	var list snap.VolumeSnapshotList
	if err := c.List(ctx, &list, client.InNamespace(g.Namespace)); err != nil {
		return nil, err
	}
	members := map[string]member{}
	for i := range list.Items {
		s := &list.Items[i]
		if !belongsTo(s, g) {
			if s.Status != nil && value(s.Status.VolumeGroupSnapshotName) == g.Name {
				return nil, fmt.Errorf("invalid group owner for %s", s.Name)
			}
			continue
		}
		source := value(s.Spec.Source.PersistentVolumeClaimName)
		m, ok := expected[source]
		if !ok || members[source].uid != "" || s.DeletionTimestamp != nil || s.Spec.Source.VolumeSnapshotContentName != nil || s.Status != nil && s.Status.Error != nil {
			return nil, fmt.Errorf("invalid group member %s", s.Name)
		}
		if s.Status == nil || !value(s.Status.ReadyToUse) || s.Status.VolumeGroupSnapshotName == nil {
			return nil, nil
		}
		if *s.Status.VolumeGroupSnapshotName != g.Name {
			return nil, fmt.Errorf("wrong group for snapshot %s", s.Name)
		}
		var content snap.VolumeSnapshotContent
		if err := c.Get(ctx, client.ObjectKey{Name: value(s.Status.BoundVolumeSnapshotContentName)}, &content); err != nil {
			return nil, err
		}
		if !m.valid(s, &content, a.driver) {
			return nil, fmt.Errorf("invalid member binding for %s", source)
		}
		m.name, m.uid, m.contentUID = s.Name, s.UID, content.UID
		members[source] = m
	}
	if len(members) != len(expected) {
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
		spec.Driver == driver && spec.DeletionPolicy == snap.VolumeSnapshotContentDelete && spec.Source.SnapshotHandle == nil && value(spec.Source.VolumeHandle) == m.sourceHandle &&
		status != nil && status.Error == nil && value(status.ReadyToUse) && value(status.VolumeGroupSnapshotHandle) == m.groupHandle &&
		value(status.SnapshotHandle) == m.snapshotHandle && value(status.RestoreSize) == m.bytes &&
		s.Status.RestoreSize != nil && s.Status.RestoreSize.Value() == m.bytes
}
