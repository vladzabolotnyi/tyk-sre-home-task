package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	// ConditionPolicyApplied reports whether the deny policy exists, not whether traffic is blocked.
	ConditionPolicyApplied = "PolicyApplied"

	// ConditionPodsMatched reports whether both selectors match at least one pod.
	ConditionPodsMatched = "PodsMatched"

	// ConditionWarning is true when the isolation needs attention even though its policy exists.
	ConditionWarning = "Warning"
)

// WorkloadIsolationSpec says which two workloads must not exchange traffic.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable: create a new WorkloadIsolation instead"
// +kubebuilder:validation:XValidation:rule="dyn(self.a) != dyn(self.b)",message="a and b must be different workloads"
type WorkloadIsolationSpec struct {
	// +required
	A WorkloadSelector `json:"a"`

	// +required
	B WorkloadSelector `json:"b"`
}

// WorkloadSelector picks pods by label within a single namespace.
type WorkloadSelector struct {
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace"`

	// Selector must not be empty, because Kubernetes reads an empty selector as "every pod".
	// +required
	// +kubebuilder:validation:XValidation:rule="(has(self.matchLabels) && size(self.matchLabels) > 0) || (has(self.matchExpressions) && size(self.matchExpressions) > 0)",message="selector must not be empty: it would match every pod in the namespace"
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, e.operator in ['In', 'NotIn', 'Exists', 'DoesNotExist'])",message="operator must be In, NotIn, Exists or DoesNotExist"
	Selector metav1.LabelSelector `json:"selector"`
}

// WorkloadIsolationStatus is what the controller last observed.
type WorkloadIsolationStatus struct {
	// PodsA is how many pods side A matched at the last check.
	// +optional
	PodsA int64 `json:"podsA"`

	// PodsB is how many pods side B matched at the last check.
	// +optional
	PodsB int64 `json:"podsB"`

	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Policy Applied",type=string,JSONPath=`.status.conditions[?(@.type=="PolicyApplied")].status`
// +kubebuilder:printcolumn:name="Pods A",type=integer,JSONPath=`.status.podsA`
// +kubebuilder:printcolumn:name="Pods B",type=integer,JSONPath=`.status.podsB`
// +kubebuilder:printcolumn:name="Warning",type=string,JSONPath=`.status.conditions[?(@.type=="Warning")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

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
