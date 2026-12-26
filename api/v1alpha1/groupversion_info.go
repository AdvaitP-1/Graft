// Package v1alpha1 defines the Graft database branching API.
// +kubebuilder:object:generate=true
// +groupName=graft.dev
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	GroupVersion  = schema.GroupVersion{Group: "graft.dev", Version: "v1alpha1"}
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	AddToScheme   = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DatabaseTemplate{}, &DatabaseTemplateList{}, &DatabaseBranch{}, &DatabaseBranchList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
