package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// WorkloadIsolationSpec says which two workloads must not exchange traffic.
type WorkloadIsolationSpec struct{}

// WorkloadIsolationStatus is what the controller last observed.
type WorkloadIsolationStatus struct {
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster

// WorkloadIsolation blocks traffic between two workloads for as long as it exists.
type WorkloadIsolation struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec WorkloadIsolationSpec `json:"spec"`

	// +optional
	Status WorkloadIsolationStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// WorkloadIsolationList contains a list of WorkloadIsolation.
type WorkloadIsolationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`

	Items []WorkloadIsolation `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &WorkloadIsolation{}, &WorkloadIsolationList{})

		return nil
	})
}
