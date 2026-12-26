package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +kubebuilder:validation:XValidation:rule="self.templateRef == oldSelf.templateRef && duration(self.ttl) == duration(oldSelf.ttl)",message="branch spec is immutable"
type DatabaseBranchSpec struct {
	// TemplateRef names an approved template in the operator's runtime namespace.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	TemplateRef string `json:"templateRef"`

	// TTL is measured from creation, including provisioning time.
	// +kubebuilder:default="2h"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('10s') && duration(self) <= duration('24h')",message="ttl must be between 10s and 24h"
	TTL metav1.Duration `json:"ttl,omitzero"`
}

type DatabaseBranchStatus struct {
	// +kubebuilder:validation:Enum=Pending;Provisioning;Ready;Failed;Deleting
	Phase              string       `json:"phase,omitempty"`
	ObservedGeneration int64        `json:"observedGeneration,omitempty"`
	ExpiresAt          *metav1.Time `json:"expiresAt,omitempty"`
	SnapshotRef        string       `json:"snapshotRef,omitempty"`
	Managed            bool         `json:"managed,omitempty"`
	SnapshotUID        string       `json:"snapshotUID,omitempty"`
	TemplateUID        string       `json:"templateUID,omitempty"`
	Endpoint           string       `json:"endpoint,omitempty"`
	SecretName         string       `json:"secretName,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Template",type=string,JSONPath=`.spec.templateRef`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Expires",type=string,JSONPath=`.status.expiresAt`
type DatabaseBranch struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DatabaseBranchSpec   `json:"spec"`
	Status            DatabaseBranchStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DatabaseBranchList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DatabaseBranch `json:"items"`
}
