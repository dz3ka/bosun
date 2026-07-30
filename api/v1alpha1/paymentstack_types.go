package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// PaymentStackSpec is the desired state of a PaymentStack: the applications to
// run, the PostgreSQL cluster they share, and the streaming topics they use.
// All three parts are required — a stack missing one of them is a different
// kind of thing, not a smaller stack.
type PaymentStackSpec struct {
	// Apps are the applications the stack runs; the operator creates one
	// application per entry. At least one entry is required. Removing an entry
	// deletes the application object that was created for it, along with
	// everything that object owns.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(x, x.name == a.name))",message="app names must be unique within the stack"
	// +required
	Apps []PaymentStackApp `json:"apps"`

	// Database describes the PostgreSQL cluster the stack's applications share.
	// +required
	Database PaymentStackDatabase `json:"database"`

	// Messaging describes the streaming cluster the stack uses and the topics
	// it needs there.
	// +required
	Messaging PaymentStackMessaging `json:"messaging"`
}

// PaymentStackApp is one application in the stack. Name, not position,
// identifies it for as long as the stack lives: the operator matches existing
// applications by name, so reordering this list renames, recreates and disturbs
// nothing. Order is still observable in one place — when several applications
// are not ready, the stack's status reports the first one in the order written
// here.
type PaymentStackApp struct {
	// Name identifies the application within the stack and becomes part of the
	// name of the object created for it, so it must be a DNS label: lowercase
	// letters, digits and dashes, starting and ending alphanumeric. Dashes must
	// also stand alone: a doubled dash is reserved as the separator between the
	// stack's name and this one in the derived child name, and a name containing
	// "--" would make that joint ambiguous, so two different stack-and-app pairs
	// could derive the same object name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+(-[a-z0-9]+)*$`
	// +kubebuilder:validation:MaxLength=40
	// +required
	Name string `json:"name"`

	// Image is the container image this application runs, including its tag.
	// +kubebuilder:validation:MinLength=1
	// +required
	Image string `json:"image"`

	// Replicas is the desired number of pods for this application. Zero is
	// legal: it scales the application to nothing without removing it from the
	// stack.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Port is the TCP port this application's container listens on; its Service
	// publishes and targets the same number.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	Port *int32 `json:"port,omitempty"`
}

// PaymentStackDatabase describes the PostgreSQL cluster the stack's
// applications share. It is a deliberately small subset of the database
// operator's own spec: the sizing choices a stack owner actually makes.
type PaymentStackDatabase struct {
	// Instances is how many PostgreSQL instances the cluster runs: one primary
	// plus one replica for every instance beyond the first.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3
	// +kubebuilder:default=1
	// +optional
	Instances *int32 `json:"instances,omitempty"`

	// StorageSize is the volume size requested for each instance, written as a
	// plain mebibyte or gibibyte quantity such as "10Gi". A leading zero is
	// rejected rather than normalised: "0Gi" and "00Gi" both parse to a
	// quantity that renders as "0", so accepting them would hand the database
	// operator a volume request for nothing at all instead of what was written
	// here. The length limit is there for the same reason: past ten digits the
	// quantity saturates its integer range rather than failing.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*(Mi|Gi)$`
	// +kubebuilder:validation:MaxLength=12
	// +kubebuilder:default="1Gi"
	// +optional
	StorageSize *string `json:"storageSize,omitempty"`
}

// PaymentStackMessaging describes the streaming cluster the stack's topics live
// in, and the topics themselves.
type PaymentStackMessaging struct {
	// ClusterRef is the name of the streaming cluster, in this namespace, that
	// the topics below are created in. It is required: a topic without a
	// cluster to live in is rejected by the topic API itself.
	// +kubebuilder:validation:MinLength=1
	// +required
	ClusterRef string `json:"clusterRef"`

	// Topics are the topics the stack needs; the operator creates one topic per
	// entry. At least one entry is required.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=20
	// +kubebuilder:validation:XValidation:rule="self.all(t, self.exists_one(x, x.name == t.name))",message="topic names must be unique within the stack"
	// +required
	Topics []PaymentStackTopic `json:"topics"`
}

// PaymentStackTopic is one topic the stack needs in its streaming cluster.
type PaymentStackTopic struct {
	// Name is the topic's name in the streaming cluster, and it must also be a
	// legal Kubernetes object name — lowercase letters, digits, dashes and dots,
	// each dot-separated part starting and ending alphanumeric — because it
	// becomes part of the name of the object created for it. Kafka also allows
	// uppercase letters and underscores; those are excluded here so that one
	// topic name maps to exactly one object name, with no rewriting in between
	// that could fold two different topics onto the same object. A doubled dash
	// is excluded for the same reason: it is reserved as the separator between
	// the stack's name and this one in the derived child name, and a name
	// containing "--" would make that joint ambiguous, so two different
	// stack-and-topic pairs could derive the same object name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+(-[a-z0-9]+)*(\.[a-z0-9]+(-[a-z0-9]+)*)*$`
	// +kubebuilder:validation:MaxLength=200
	// +required
	Name string `json:"name"`

	// Partitions is how many partitions the topic is created with.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	Partitions *int32 `json:"partitions,omitempty"`

	// ReplicationFactor is how many brokers each partition is copied to; it
	// cannot exceed the number of brokers in the cluster.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	ReplicationFactor *int32 `json:"replicationFactor,omitempty"`
}

// PaymentStackStatus is the observed state of a PaymentStack, written only by
// the operator and only through the status subresource. It reports the stack as
// a whole; the state of each part is on the object created for that part.
type PaymentStackStatus struct {
	// ObservedGeneration is the .metadata.generation the operator last acted on.
	// A value behind .metadata.generation means the conditions below describe an
	// older spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions report the stack's state in the standard Kubernetes
	// vocabulary, aggregated over everything the stack owns; see the Condition*
	// constants for the types this operator sets.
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
// There is deliberately no "Apps" column yet. The API server's table converter
// takes only the first match of a printer column's JSONPath
// (apiextensions-apiserver tableconvertor.go: `results[0][0]`), so a column over
// `.spec.apps[*].name` would silently print one name out of many, and a count is
// not something JSONPath can compute. Add the column together with the status
// field that holds the number.
// Age must be restated: declaring any printer column replaces the API server's
// implicit NAME+AGE set, so omitting it would silently drop Age from kubectl get.
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// PaymentStack declares a payment application stack the operator owns: its
// applications, its database and its topics, created and torn down together.
// Spec is desired state from a client; status is observed state, written only
// by the operator.
type PaymentStack struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of PaymentStack
	// +required
	Spec PaymentStackSpec `json:"spec"`

	// status defines the observed state of PaymentStack
	// +optional
	Status PaymentStackStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// PaymentStackList is the list form of PaymentStack returned by collection reads.
type PaymentStackList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []PaymentStack `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PaymentStack{}, &PaymentStackList{})
		return nil
	})
}
