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

	// Port is the TCP port the container listens on; the Service publishes and
	// targets the same number.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	Port *int32 `json:"port,omitempty"`
}

// ManagedAppStatus is the observed state of a ManagedApp, written only by the
// operator and only through the status subresource.
type ManagedAppStatus struct {
	// ObservedGeneration is the .metadata.generation the operator last acted on.
	// A value behind .metadata.generation means the conditions below describe an
	// older spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions report the app's state in the standard Kubernetes vocabulary;
	// see the Condition* constants for the types this operator sets.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// Condition types this operator sets on a ManagedApp. They are exported because
// a client switching on condition.Type is reading API surface, not internals.
// The reasons that accompany them belong to whoever computes them, not here.
const (
	// ConditionReady reports whether the app's Deployment has all desired
	// replicas available.
	ConditionReady = "Ready"

	// ConditionProgressing reports whether a rollout is still converging.
	ConditionProgressing = "Progressing"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// Age must be restated: declaring any printer column replaces the API server's
// implicit NAME+AGE set, so omitting it would silently drop Age from kubectl get.
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ManagedApp declares an application the operator owns. Spec is desired state
// from a client; status is observed state, written only by the operator.
type ManagedApp struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ManagedApp
	// +required
	Spec ManagedAppSpec `json:"spec"`

	// status defines the observed state of ManagedApp
	// +optional
	Status ManagedAppStatus `json:"status,omitzero"`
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
