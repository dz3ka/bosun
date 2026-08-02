package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// PreviewEnvironmentSpec is the desired state of a PreviewEnvironment: a stack
// to run and how long to keep it. The stack is described in full rather than
// referenced, so a preview is self-contained — deleting it takes everything it
// created with it, and nothing outside it has to be edited to create one.
type PreviewEnvironmentSpec struct {
	// TTLMinutes is how long the environment lives, counted from the moment it
	// was created; the operator deletes it once that many minutes have passed.
	//
	// It is a count of minutes rather than a duration string such as "1h30m"
	// because a custom resource is stored as unstructured JSON: the API server
	// checks it against this CRD's OpenAPI schema and never calls a Go type's
	// own UnmarshalJSON, so a duration-shaped field would admit "abc" here and
	// fail much later, inside the operator, where the client that wrote it is
	// long gone. An integer is fully checked at the boundary by the two bounds
	// below. The unit lives in the field's name so that 60 needs no explanation.
	//
	// The pointer is what makes an explicit 0 a rejection: without it, "unset"
	// and "zero" are the same value, so ttlMinutes: 0 would be silently replaced
	// by the default below instead of failing the minimum — an environment asked
	// to expire immediately would quietly live for an hour.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10080
	// +kubebuilder:default=60
	// +optional
	TTLMinutes *int32 `json:"ttlMinutes,omitempty"`

	// Template is the stack the environment runs, written exactly as a
	// PaymentStack's own spec. Inlining the whole spec rather than naming a
	// subset of it means controller-gen copies PaymentStack's validation into
	// this CRD verbatim — the name patterns, the size pattern and both CEL
	// uniqueness rules — and the API server applies PaymentStack's defaults to
	// this field on write, so a template is checked and completed here, before
	// any child object is built from it.
	// +required
	Template PaymentStackSpec `json:"template"`
}

// PreviewEnvironmentStatus is the observed state of a PreviewEnvironment,
// written only by the operator and only through the status subresource.
type PreviewEnvironmentStatus struct {
	// ObservedGeneration is the .metadata.generation the operator last acted on.
	// A value behind .metadata.generation means the conditions below describe an
	// older spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions report the environment's state in the standard Kubernetes
	// vocabulary; see the Condition* constants for the types this operator sets.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// Age must be restated: declaring any printer column replaces the API server's
// implicit NAME+AGE set, so omitting it would silently drop Age from kubectl get.
// Here it carries a second meaning — the expiry is derived from the creation
// timestamp, so Age is also how far through its TTL an environment is.
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// PreviewEnvironment declares a temporary payment stack the operator owns and
// eventually collects: it runs the templated stack until the environment's TTL
// elapses, then deletes it. Spec is desired state from a client; status is
// observed state, written only by the operator.
type PreviewEnvironment struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of PreviewEnvironment
	// +required
	Spec PreviewEnvironmentSpec `json:"spec"`

	// status defines the observed state of PreviewEnvironment
	// +optional
	Status PreviewEnvironmentStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// PreviewEnvironmentList is the list form of PreviewEnvironment returned by
// collection reads.
type PreviewEnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []PreviewEnvironment `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PreviewEnvironment{}, &PreviewEnvironmentList{})
		return nil
	})
}
