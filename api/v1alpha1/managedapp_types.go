package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ManagedAppSpec is the desired state of a ManagedApp: the smallest description
// of a stateless workload from which the operator can derive a Deployment.
type ManagedAppSpec struct {
	// Image is the container image the application runs, including its tag.
	// +kubebuilder:validation:MinLength=1
	// +required
	Image string `json:"image"`

	// Replicas is the desired number of pods. Zero is legal: it scales the
	// application to nothing without deleting its configuration.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
}

// +kubebuilder:object:root=true

// ManagedApp declares an application the operator owns. The API carries desired
// state only; observed state arrives with the reconciler that reports it.
type ManagedApp struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ManagedApp
	// +required
	Spec ManagedAppSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// ManagedAppList is the list form of ManagedApp returned by collection reads.
type ManagedAppList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ManagedApp `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ManagedApp{}, &ManagedAppList{})
		return nil
	})
}
