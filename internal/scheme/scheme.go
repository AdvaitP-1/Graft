package scheme

import (
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"

	graftv1 "github.com/AdvaitP-1/Graft/api/v1alpha1"
)

func New() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	register := runtime.NewSchemeBuilder(corev1.AddToScheme, networkingv1.AddToScheme, rbacv1.AddToScheme, snapshotv1.AddToScheme, graftv1.AddToScheme)
	if err := register.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, nil
}
