package scheme

import (
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	graftv1 "github.com/AdvaitP-1/Graft/api/v1alpha1"
)

func TestRegisteredKinds(t *testing.T) {
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(s).Build()
	for _, objects := range []client.ObjectList{
		&graftv1.DatabaseBranchList{},
		&graftv1.DatabaseTemplateList{},
		&snapshotv1.VolumeSnapshotList{},
		&networkingv1.NetworkPolicyList{},
		&corev1.PersistentVolumeClaimList{},
	} {
		if err := c.List(t.Context(), objects); err != nil {
			t.Errorf("list %T: %v", objects, err)
		}
	}
}
