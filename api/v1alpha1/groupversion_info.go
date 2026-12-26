// Package v1alpha1 defines the Graft database branching API.
// +kubebuilder:object:generate=true
// +groupName=graft.dev
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	GroupVersion  = schema.GroupVersion{Group: "graft.dev", Version: "v1alpha1"}
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}
	AddToScheme   = SchemeBuilder.AddToScheme
)

func init() {
	SchemeBuilder.Register(&DatabaseTemplate{}, &DatabaseTemplateList{}, &DatabaseBranch{}, &DatabaseBranchList{})
}
