package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	// ConditionPreviewed reports whether status shows a complete preview.
	ConditionPreviewed = "Previewed"

	// ConditionApplied is true once every change was applied and stayed healthy.
	ConditionApplied = "Applied"

	// ConditionUndone is true once the applied changes were removed again.
	ConditionUndone = "Undone"
)

// HardeningMode says whether a WorkloadHardening only reports or also changes workloads.
// +kubebuilder:validation:Enum=Preview;Apply;Undo
type HardeningMode string

const (
	// ModePreview calculates the changes and reports them without making any.
	ModePreview HardeningMode = "Preview"

	// ModeApply makes the changes once, one workload at a time.
	ModeApply HardeningMode = "Apply"

	// ModeUndo removes the changes that this request applied, one workload at a time.
	ModeUndo HardeningMode = "Undo"
)

// HardeningAction says what the tool would do with a workload.
type HardeningAction string

const (
	// ActionPatch means the listed changes can be applied.
	ActionPatch HardeningAction = "Patch"

	// ActionReport means a person has to act, because the tool will not change this workload.
	ActionReport HardeningAction = "Report"
)

// RolloutResult says how far applying the changes to one workload got.
type RolloutResult string

const (
	// ResultPending means the workload is waiting for its turn.
	ResultPending RolloutResult = "Pending"

	// ResultRollingOut means the workload is being changed and watched.
	ResultRollingOut RolloutResult = "RollingOut"

	// ResultHealthy means the workload was changed and stayed healthy.
	ResultHealthy RolloutResult = "Healthy"

	// ResultFailed means the workload did not become healthy after the change.
	ResultFailed RolloutResult = "Failed"

	// ResultSkipped means the workload was left as it was, for the given reason.
	ResultSkipped RolloutResult = "Skipped"

	// ResultUndone means the changes were removed and the workload stayed healthy.
	ResultUndone RolloutResult = "Undone"
)

// WorkloadHardeningSpec says which workloads to harden and with what defaults.
// +kubebuilder:validation:XValidation:rule="self.namespaces == oldSelf.namespaces && has(self.selector) == has(oldSelf.selector) && (!has(self.selector) || self.selector == oldSelf.selector) && self.defaults == oldSelf.defaults && self.rolloutTimeoutSeconds == oldSelf.rolloutTimeoutSeconds",message="only mode can change: create a new WorkloadHardening instead"
// +kubebuilder:validation:XValidation:rule="oldSelf.mode == self.mode || (oldSelf.mode == 'Preview' && self.mode == 'Apply') || (oldSelf.mode == 'Apply' && self.mode == 'Undo')",message="mode can only go from Preview to Apply to Undo"
// +kubebuilder:validation:XValidation:rule="self.mode != 'Undo' || oldSelf.hasValue()",optionalOldSelf=true,message="only a WorkloadHardening that was applied can be undone"
type WorkloadHardeningSpec struct {
	// +required
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	Namespaces []string `json:"namespaces"`

	// Selector narrows the workloads by their pod labels, and covers all of them when left out.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, e.operator in ['In', 'NotIn', 'Exists', 'DoesNotExist'])",message="operator must be In, NotIn, Exists or DoesNotExist"
	Selector *metav1.LabelSelector `json:"selector,omitempty"`

	// +optional
	// +kubebuilder:default=Preview
	Mode HardeningMode `json:"mode,omitempty"`

	// +optional
	// +kubebuilder:default={}
	Defaults ResourceDefaults `json:"defaults,omitzero"`

	// RolloutTimeoutSeconds is how long one workload may take to become healthy before the run stops.
	// +optional
	// +kubebuilder:default=300
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=3600
	RolloutTimeoutSeconds int32 `json:"rolloutTimeoutSeconds,omitempty"`
}

// ResourceDefaults are the values given to containers that set none of their own.
// +kubebuilder:validation:XValidation:rule="!has(self.cpuRequest) || !has(self.cpuLimit) || quantity(string(self.cpuRequest)).compareTo(quantity(string(self.cpuLimit))) <= 0",message="cpuRequest must not exceed cpuLimit"
// +kubebuilder:validation:XValidation:rule="!has(self.memoryRequest) || !has(self.memoryLimit) || quantity(string(self.memoryRequest)).compareTo(quantity(string(self.memoryLimit))) <= 0",message="memoryRequest must not exceed memoryLimit"
type ResourceDefaults struct {
	// +optional
	// +kubebuilder:default="100m"
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="must be more than zero"
	CPURequest resource.Quantity `json:"cpuRequest,omitzero"`

	// +optional
	// +kubebuilder:default="500m"
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="must be more than zero"
	CPULimit resource.Quantity `json:"cpuLimit,omitzero"`

	// +optional
	// +kubebuilder:default="128Mi"
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="must be more than zero"
	MemoryRequest resource.Quantity `json:"memoryRequest,omitzero"`

	// +optional
	// +kubebuilder:default="512Mi"
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="must be more than zero"
	MemoryLimit resource.Quantity `json:"memoryLimit,omitzero"`
}

// WorkloadHardeningStatus is what the controller last observed.
type WorkloadHardeningStatus struct {
	// ToPatch is how many workloads have changes the tool can apply.
	// +optional
	ToPatch int64 `json:"toPatch"`

	// ToReport is how many workloads only a person can fix.
	// +optional
	ToReport int64 `json:"toReport"`

	// Compliant is how many workloads need nothing.
	// +optional
	Compliant int64 `json:"compliant"`

	// Workloads lists the workloads that are not compliant, up to a size limit.
	// +optional
	// +listType=atomic
	Workloads []WorkloadReport `json:"workloads,omitempty"`

	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// WorkloadReport is the result for one workload.
type WorkloadReport struct {
	Kind      string          `json:"kind"`
	Namespace string          `json:"namespace"`
	Name      string          `json:"name"`
	Action    HardeningAction `json:"action"`

	// Reason explains why the workload is only reported, was skipped or failed.
	// +optional
	Reason string `json:"reason,omitempty"`

	// Changes are the settings that are missing and safe to add.
	// +optional
	// +listType=atomic
	Changes []string `json:"changes,omitempty"`

	// Findings are the problems that a person has to judge.
	// +optional
	// +listType=atomic
	Findings []string `json:"findings,omitempty"`

	// Risks are what could go wrong while the changes roll out.
	// +optional
	// +listType=atomic
	Risks []string `json:"risks,omitempty"`

	// Result is only set when mode is Apply or Undo.
	// +optional
	Result RolloutResult `json:"result,omitempty"`

	// StartedAt is when the tool changed this workload.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// HealthySince is when the changed workload was first seen healthy without interruption.
	// +optional
	HealthySince *metav1.Time `json:"healthySince,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`
// +kubebuilder:printcolumn:name="Applied",type=string,JSONPath=`.status.conditions[?(@.type=="Applied")].reason`
// +kubebuilder:printcolumn:name="Undone",type=string,JSONPath=`.status.conditions[?(@.type=="Undone")].reason`
// +kubebuilder:printcolumn:name="To Patch",type=integer,JSONPath=`.status.toPatch`
// +kubebuilder:printcolumn:name="To Report",type=integer,JSONPath=`.status.toReport`
// +kubebuilder:printcolumn:name="Compliant",type=integer,JSONPath=`.status.compliant`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// WorkloadHardening finds workloads that lack resource limits or security settings.
type WorkloadHardening struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec WorkloadHardeningSpec `json:"spec"`

	// +optional
	Status WorkloadHardeningStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// WorkloadHardeningList contains a list of WorkloadHardening.
type WorkloadHardeningList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`

	Items []WorkloadHardening `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &WorkloadHardening{}, &WorkloadHardeningList{})

		return nil
	})
}
