// Package v1alpha1 contains API Schema definitions for the sre v1alpha1 API group.
// +kubebuilder:object:generate=true
// +groupName=sre.tyk.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// SchemeGroupVersion is the group and version our kinds are registered under.
	SchemeGroupVersion = schema.GroupVersion{Group: "sre.tyk.io", Version: "v1alpha1"}

	// SchemeBuilder collects the types to register.
	SchemeBuilder = runtime.NewSchemeBuilder(func(scheme *runtime.Scheme) error {
		metav1.AddToGroupVersion(scheme, SchemeGroupVersion)

		return nil
	})

	// AddToScheme registers our types with a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
