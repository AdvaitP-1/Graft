package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="template spec is immutable"
type DatabaseTemplateSpec struct {
	// SnapshotRef names the approved VolumeSnapshot in the template namespace.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	SnapshotRef string `json:"snapshotRef"`

	// SnapshotUID pins the approved snapshot across name reuse.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`
	SnapshotUID string `json:"snapshotUID"`

	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	StorageClassName string `json:"storageClassName"`

	// +kubebuilder:default=postgres
	// +kubebuilder:validation:Enum=postgres
	Engine string `json:"engine,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Snapshot",type=string,JSONPath=`.spec.snapshotRef`
// +kubebuilder:printcolumn:name="Storage",type=string,JSONPath=`.spec.storageClassName`
type DatabaseTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DatabaseTemplateSpec `json:"spec"`
}

// +kubebuilder:object:root=true
type DatabaseTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DatabaseTemplate `json:"items"`
}
