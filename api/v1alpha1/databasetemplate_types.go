package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="template spec is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.managed) && self.managed ? !has(self.snapshotRef) && !has(self.snapshotUID) : has(self.snapshotRef) && has(self.snapshotUID)",message="choose either managed publication or a static snapshot name and UID"
type DatabaseTemplateSpec struct {
	Managed bool `json:"managed,omitempty"`

	// SnapshotRef names the approved VolumeSnapshot in the template namespace.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	SnapshotRef string `json:"snapshotRef,omitempty"`

	// SnapshotUID pins the approved snapshot across name reuse.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`
	SnapshotUID string `json:"snapshotUID,omitempty"`

	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	StorageClassName string `json:"storageClassName"`

	// +kubebuilder:default=postgres
	// +kubebuilder:validation:Enum=postgres
	Engine string `json:"engine,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.expiresAt > self.publishedAt",message="expiration must follow publication"
type SnapshotGeneration struct {
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	SnapshotRef string `json:"snapshotRef"`
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`
	// +kubebuilder:validation:MaxLength=36
	SnapshotUID string      `json:"snapshotUID"`
	PublishedAt metav1.Time `json:"publishedAt"`
	ExpiresAt   metav1.Time `json:"expiresAt"`
	Revoked     bool        `json:"revoked,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.active) || !has(self.active.revoked) || !self.active.revoked",message="a revoked generation cannot be active"
// +kubebuilder:validation:XValidation:rule="!has(self.active) || !has(self.previous) || (size(self.previous) < 128 && self.previous.all(g, g.snapshotUID != self.active.snapshotUID && g.snapshotRef != self.active.snapshotRef))",message="reserve a history slot for the distinct active generation"
type DatabaseTemplateStatus struct {
	Active *SnapshotGeneration `json:"active,omitempty"`
	// +kubebuilder:validation:MaxItems=128
	// +listType=map
	// +listMapKey=snapshotUID
	Previous []SnapshotGeneration `json:"previous,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Active",type=string,JSONPath=`.status.active.snapshotRef`
// +kubebuilder:printcolumn:name="Snapshot",type=string,JSONPath=`.spec.snapshotRef`
// +kubebuilder:printcolumn:name="Storage",type=string,JSONPath=`.spec.storageClassName`
type DatabaseTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DatabaseTemplateSpec   `json:"spec"`
	Status            DatabaseTemplateStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DatabaseTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DatabaseTemplate `json:"items"`
}
