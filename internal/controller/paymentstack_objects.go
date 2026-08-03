// This file is the cluster-free half of the PaymentStack reconciler, sitting
// beside managedapp_objects.go and following the same rule: what the owned
// objects should look like, and what the CR's status should say about them.
// Nothing here talks to an API server, so all of it is testable without a
// control plane.
//
// Two of the three children are kinds this module does not compile against —
// CloudNativePG's Cluster and Redpanda's Topic — so they are built as
// *unstructured.Unstructured rather than as typed Go structs. That is a
// deliberate trade: a typed builder would cost two operator module
// dependencies, their transitive graphs and their release cadence, for objects
// bosun writes a handful of fields on and never reads back field by field. The
// price is that the field names below are strings the compiler cannot check;
// what checks them is the vendored CRD schema under config/crd/vendor, which
// envtest enforces against the very same bodies.
package controller

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// paymentStackFieldManager is the field manager every object this file
// describes is applied under. It is distinct from the ManagedApp controller's:
// managedFields entries are cluster-global and a manager name is effectively
// immutable, so the two controllers' claims are kept apart from the first apply
// rather than untangled later. Spelled in full for the same reason a rename is
// not an option — it strands every entry already recorded.
const paymentStackFieldManager = "bosun-paymentstack-controller"

// reasonChildNotReady is the reason on both conditions whenever some part of the
// stack has not converged. There is deliberately no per-kind reason: a reason is
// what a client matches on, and "which child" is a question the message answers
// with a name, not something a caller should have to enumerate kinds to ask.
const reasonChildNotReady = "ChildNotReady"

// databaseChildSuffix names the one database a stack has. It is a constant
// rather than a spec field because childName's injectivity depends on the
// suffix space, and a user-chosen database suffix could collide with an app or
// topic name.
const databaseChildSuffix = "db"

// managedAppKind is the one child kind bosun owns the Go type for, spelled once
// because it is now part of a map key (childConditionKey) that a write site in
// paymentstack_controller.go and a read site here have to agree on exactly, as
// well as the kind an event and a log line name.
const managedAppKind = "ManagedApp"

// The two third-party kinds this controller composes. They are GroupVersionKind
// values rather than imported types on purpose (see the file comment), and the
// versions are the ones the vendored CRDs actually serve: CloudNativePG's
// Cluster at v1, and Redpanda's Topic at v1alpha2 — v1alpha1 is still served but
// is no longer the storage version.
var (
	cnpgClusterGVK   = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
	redpandaTopicGVK = schema.GroupVersionKind{Group: "cluster.redpanda.com", Version: "v1alpha2", Kind: "Topic"}
)

// childName is the single naming rule for everything a PaymentStack owns: the
// stack's name, a doubled dash, and the suffix identifying the part — an app's
// name, a topic's name, or databaseChildSuffix.
//
// The doubled dash is what makes the rule injective namespace-wide rather than
// only within one stack: suffixes contain no "--", and both sides of the joint
// are alphanumeric (stack names end alphanumeric per DNS-1123, suffixes start
// alphanumeric per pattern), so no "--" can straddle or follow the joint;
// therefore the last "--" in a child name is always the separator and
// (stack, suffix) is recoverable. That argument depends on the CRD patterns for
// spec.apps[].name and spec.messaging.topics[].name forbidding a doubled dash —
// this function and those patterns are one contract, not two, and loosening
// either pattern breaks the rule here even though nothing in this file names it.
// A single dash bought only within-stack injectivity: stack "payments" with app
// "eu-api" and stack "payments-eu" with app "api" both derived "payments-eu-api".
//
// It is also pure and non-sanitising, and those properties are load-bearing
// rather than incidental. Every builder here derives a child's name through this
// function, and so does teardown: a child is found by recomputing its name from
// the spec, never by listing objects and guessing which ones look like they
// belong to this stack. Truncating or hashing a long name would buy a shorter
// string and lose that — "checkout-eu" and "checkout-us" truncated to a common
// prefix are one child as far as the caller can tell, and a stack would then
// delete or adopt an object belonging to something else.
//
// The consequence, accepted knowingly: a stack name may be up to 253 characters,
// so a composed name can exceed the 63-character limit on a *label value* and
// the objects below would be rejected. That is the same constraint the ManagedApp
// controller already lives with, and shortening the name is not the fix — the
// fix, on the day it bites, is a bound on the stack's own name.
func childName(stack *platformv1alpha1.PaymentStack, suffix string) string {
	return stack.Name + "--" + suffix
}

// stackChildLabels returns the two identifying labels every child of a stack
// carries. name is the child's own name, matching what selectorLabels puts on a
// ManagedApp's own children, so a Deployment two levels down and the Cluster
// beside it are labelled by the same rule.
//
// Each call returns a fresh map, so callers can hand different copies to fields
// that must not alias one another.
func stackChildLabels(name string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       name,
		"app.kubernetes.io/managed-by": managedByLabelValue,
	}
}

// stackChildLabelsMap is the unstructured twin of stackChildLabels. The
// conversion is not cosmetic: an unstructured object's content must be built
// from the JSON-compatible types runtime.DeepCopyJSON understands, and a
// map[string]string inside one panics the first time the client deep-copies it.
func stackChildLabelsMap(name string) map[string]any {
	labels := make(map[string]any, 2)
	for key, value := range stackChildLabels(name) {
		labels[key] = value
	}
	return labels
}

// ownerReferenceMap is the unstructured twin of ownerReference, field for field:
// the named owner as the single controlling owner, blocking its own deletion
// until the child is reaped. It exists because the third-party children in this
// file and the four observability children in managedapp_objects.go are all
// built as maps, and a metav1.OwnerReference dropped into one would be a Go
// struct where the unstructured rules require a map[string]any.
//
// kind and name are taken rather than a typed owner, so this one function
// serves both files' owner kinds (PaymentStack here, ManagedApp there) instead
// of a second copy differing only in the literal "ManagedApp"/"PaymentStack"
// string and the field it reads the name from.
//
// The UID is converted explicitly. types.UID is a defined string type, which
// runtime.DeepCopyJSON rejects just as firmly as an int32 would.
func ownerReferenceMap(kind, name string, uid types.UID) map[string]any {
	gvk := platformv1alpha1.SchemeGroupVersion.WithKind(kind)

	return map[string]any{
		"apiVersion": gvk.GroupVersion().String(),
		"kind":       gvk.Kind,
		"name":       name,
		// The garbage collector resolves an owner by UID, not by name: an owner
		// reference carrying the wrong one points at nothing and its objects are
		// never reaped.
		"uid":                string(uid),
		"controller":         true,
		"blockOwnerDeletion": true,
	}
}

// desiredManagedApp builds the child ManagedApp for one entry of spec.apps.
//
// The claim is the same shape as everywhere else in this package: identity, the
// two labels, one controller owner reference, and the spec fields the stack
// actually chose. Nothing else — no status, no annotations, no finalizer. Under
// server-side apply a field present here is a field bosun owns forever, so the
// omissions are as much of the contract as the values.
//
// Replicas and Port are dereferenced without a nil check, and so are the four
// pointers the two builders below read. Every optional field on a PaymentStack
// carries a +kubebuilder:default, so a stack that came from the API server has
// all six populated — pinned by TestPaymentStackDefaultsEveryOptionalField in
// api/v1alpha1. The alternative, restating those six defaults here as Go
// constants, would duplicate the API's own defaulting in a second place that can
// silently drift from the markers; a stack this controller could reach with a
// nil there does not exist. Test fixtures populate them for the same reason.
//
// The values are copied rather than the pointers aliased, so a caller mutating
// the child cannot reach back into the stack it was derived from.
func desiredManagedApp(stack *platformv1alpha1.PaymentStack, app platformv1alpha1.PaymentStackApp) *platformv1alpha1.ManagedApp {
	name := childName(stack, app.Name)
	// Two kinds in the same group and version, and they are not interchangeable:
	// the child is a ManagedApp, its owner is the PaymentStack.
	gvk := platformv1alpha1.SchemeGroupVersion.WithKind("ManagedApp")
	ownerGVK := platformv1alpha1.SchemeGroupVersion.WithKind("PaymentStack")

	// Not `if replicas > 0`: zero is a legal desired state — scale the app to
	// nothing without removing it from the stack.
	replicas := *app.Replicas
	port := *app.Port
	controller, blockOwnerDeletion := true, true

	return &platformv1alpha1.ManagedApp{
		// Spelled out rather than left to the client: an apply request body is
		// the object's identity, and there is nothing to infer these from once
		// the object is converted to unstructured on its way out.
		TypeMeta: metav1.TypeMeta{APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: stack.Namespace,
			Labels:    stackChildLabels(name),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         ownerGVK.GroupVersion().String(),
				Kind:               ownerGVK.Kind,
				Name:               stack.Name,
				UID:                stack.UID,
				Controller:         &controller,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: platformv1alpha1.ManagedAppSpec{
			Image:    app.Image,
			Replicas: &replicas,
			Port:     &port,
		},
	}
}

// desiredCNPGCluster builds the one CloudNativePG Cluster a stack shares,
// named childName(stack, "db").
//
// The claim is deliberately two fields deep: how many instances, and how much
// disk each one gets. Everything else CloudNativePG needs — the bootstrap
// method, the superuser secret, the image, the postgres configuration — is left
// entirely to that operator's own defaulting, which is both better informed than
// bosun and free to change between its releases. A field bosun spelled out here
// would be a field it owns and force-corrects forever, including the ones a DBA
// is meant to tune.
//
// The storage size is round-tripped through resource.Quantity rather than passed
// through as the string it already is, so the value written is a canonical
// quantity rather than whatever spelling reached the CR. MustParse cannot panic
// on it: the CRD's ^[1-9][0-9]*(Mi|Gi)$ pattern is enforced by the API server
// before any of this runs, and the pattern is a strict subset of what Quantity
// parses.
func desiredCNPGCluster(stack *platformv1alpha1.PaymentStack) *unstructured.Unstructured {
	name := childName(stack, databaseChildSuffix)
	storage := resource.MustParse(*stack.Spec.Database.StorageSize)

	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": cnpgClusterGVK.GroupVersion().String(),
		"kind":       cnpgClusterGVK.Kind,
		"metadata": map[string]any{
			"name":            name,
			"namespace":       stack.Namespace,
			"labels":          stackChildLabelsMap(name),
			"ownerReferences": []any{ownerReferenceMap("PaymentStack", stack.Name, stack.UID)},
		},
		"spec": map[string]any{
			// int64, not int32: unstructured content is JSON-shaped, and any
			// other integer width panics runtime.DeepCopyJSON.
			"instances": int64(*stack.Spec.Database.Instances),
			"storage":   map[string]any{"size": storage.String()},
		},
	}}
}

// desiredTopic builds the Redpanda Topic for one entry of spec.messaging.topics.
//
// The topic's Kubernetes name goes through childName unchanged: the CRD
// constrains a topic name to a DNS-1123 subdomain precisely so that it can be
// used as a name suffix verbatim. Sanitising it here instead would destroy
// childName's injectivity — "Payments_v2" and "payments-v2" would sanitise to
// the same object — and injectivity is what lets teardown find a child by
// deriving its name.
//
// spec.overwriteTopicName is therefore set on every topic, unconditionally. The
// object's name always carries the stack's name as a prefix, so it can never
// equal the name the topic must have in the broker; a conditional "only when
// they differ" would be a branch that is never false, which reads as live logic
// while being dead. Unconditional also means a stack renamed around a topic
// leaves the broker-side name alone, which is the only safe answer — a renamed
// Kafka topic is a new, empty topic.
//
// clusterRef carries a name and nothing else. Group and kind default on the
// topic API's side, and its group field carries a CEL rule rejecting anything
// containing a slash, so the field bosun does not claim is the field it cannot
// get wrong.
func desiredTopic(stack *platformv1alpha1.PaymentStack, t platformv1alpha1.PaymentStackTopic) *unstructured.Unstructured {
	name := childName(stack, t.Name)

	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": redpandaTopicGVK.GroupVersion().String(),
		"kind":       redpandaTopicGVK.Kind,
		"metadata": map[string]any{
			"name":            name,
			"namespace":       stack.Namespace,
			"labels":          stackChildLabelsMap(name),
			"ownerReferences": []any{ownerReferenceMap("PaymentStack", stack.Name, stack.UID)},
		},
		"spec": map[string]any{
			"cluster": map[string]any{
				"clusterRef": map[string]any{"name": stack.Spec.Messaging.ClusterRef},
			},
			"overwriteTopicName": t.Name,
			"partitions":         int64(*t.Partitions),
			"replicationFactor":  int64(*t.ReplicationFactor),
		},
	}}
}

// unstructuredConditions reads the standard condition list off a child. It is
// the one adapter between what an apply hands back and what deriveStackConditions
// consumes: every child is applied as an *unstructured.Unstructured — the
// ManagedApp included, since client.Apply takes an apply configuration and none
// is generated for bosun's own types — so all three kinds come through here and
// the aggregation below speaks plain []metav1.Condition.
//
// A child with no status, or a status without conditions, yields nothing rather
// than an error. So does an entry that will not convert — a list holding
// something other than an object, or a condition whose fields are the wrong
// shape. That is not an error being swallowed but the same answer stated once:
// a condition this operator cannot read is a condition it does not have, and
// deriveStackConditions already treats a missing Ready as not ready. Returning
// an error instead would give the caller a second way to express the state it
// would then have to collapse back into the same one.
func unstructuredConditions(u *unstructured.Unstructured) []metav1.Condition {
	raw, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if !found || err != nil {
		return nil
	}

	conditions := make([]metav1.Condition, 0, len(raw))
	for _, item := range raw {
		content, ok := item.(map[string]any)
		if !ok {
			continue
		}

		var condition metav1.Condition
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(content, &condition); err != nil {
			continue
		}
		conditions = append(conditions, condition)
	}

	return conditions
}

// childConditionKey is how an observed child is addressed in the map
// ensureStackChildren fills and deriveStackConditions reads.
//
// Kind *and* name, because the name alone is not unique across the stack's
// children: an app and a topic may legitimately share a name — "payments" is a
// valid DNS label and a valid Kafka topic — and keying by name alone would fold
// the two children into one entry, so the offender message could name the wrong
// kind, or a ready Topic could vouch for a ManagedApp that is not ready. The
// alternative was a third CEL rule forbidding the overlap, which would reject a
// spec that is legal in both namespaces to spare this concatenation.
//
// The key never leaves the process: the map is function-local, so this format is
// not API and not persisted (ADR-0027 — the status carries conditions only).
func childConditionKey(kind, name string) string {
	return kind + "/" + name
}

// deriveStackConditions maps the children's conditions onto the stack's own Ready
// and Progressing. childConditions is keyed by childConditionKey — the kind and
// the name childName produces — and a non-nil ensureErr means the reconcile could
// not put the children in place at all.
//
// Ready is two-state: the stack is ready when every child is, and not ready
// otherwise. A child with no Ready condition counts as not ready, which is the
// honest reading of "nothing has told us it works" and covers both the pass
// right after creation and a third-party operator that never reports.
//
// The message names the first offending child and stops there. Not a count, and
// not a list: a count tells an operator how bad it is but not what to look at,
// and one name is a `kubectl describe` away from the real reason. The two
// wordings are kept distinct on purpose — a child reporting Ready=False has an
// operator working on it, while a child reporting nothing at all may have no
// operator watching it, and those send a debugger to different places.
//
// The traversal order is the spec's — apps in declaration order, then the
// database, then the topics — and it is load-bearing rather than tidy. Ranging
// childConditions instead would pick an offender at random on every reconcile,
// so the message would flap between passes that observed exactly the same
// cluster, defeating the caller's "write the status only when it changed" gate
// and filling the CR's history with churn. Deriving the keys from the spec makes
// the message a pure function of the spec and the children's readiness.
//
// The kind in the message comes from the branch that produced the key, not from
// anything in the map: the key names a kind because the caller was told which one
// it was applying, and the value it holds — a list of conditions — does not.
//
// The returned conditions carry ObservedGeneration and a reason but no
// LastTransitionTime: the caller applies them with meta.SetStatusCondition,
// which owns that field and only advances it when the status actually flips.
func deriveStackConditions(
	stack *platformv1alpha1.PaymentStack,
	childConditions map[string][]metav1.Condition,
	ensureErr error,
) []metav1.Condition {
	ready := metav1.Condition{Type: platformv1alpha1.ConditionReady, ObservedGeneration: stack.Generation}
	progressing := metav1.Condition{Type: platformv1alpha1.ConditionProgressing, ObservedGeneration: stack.Generation}

	if ensureErr != nil {
		// Not progressing either: nothing is converging, because the write that
		// would start the convergence is what failed.
		message := fmt.Sprintf("failed to ensure the stack's children: %v", ensureErr)
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonReconcileFailed, message
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionFalse, reasonReconcileFailed, message
		return []metav1.Condition{ready, progressing}
	}

	offender := ""
	for _, app := range stack.Spec.Apps {
		name := childName(stack, app.Name)
		offender = childNotReadyMessage(managedAppKind, name, childConditions[childConditionKey(managedAppKind, name)])
		if offender != "" {
			break
		}
	}
	if offender == "" {
		kind, name := cnpgClusterGVK.Kind, childName(stack, databaseChildSuffix)
		offender = childNotReadyMessage(kind, name, childConditions[childConditionKey(kind, name)])
	}
	if offender == "" {
		kind := redpandaTopicGVK.Kind
		for _, topic := range stack.Spec.Messaging.Topics {
			name := childName(stack, topic.Name)
			offender = childNotReadyMessage(kind, name, childConditions[childConditionKey(kind, name)])
			if offender != "" {
				break
			}
		}
	}

	if offender != "" {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonChildNotReady, offender
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionTrue, reasonChildNotReady, offender
		return []metav1.Condition{ready, progressing}
	}

	// Counted from the spec, not from the map: the map holds what was observed,
	// and the claim being made is about what the stack declares. The one is the
	// database, which every stack has exactly one of.
	total := len(stack.Spec.Apps) + 1 + len(stack.Spec.Messaging.Topics)
	message := fmt.Sprintf("all %d children are ready", total)
	ready.Status, ready.Reason, ready.Message = metav1.ConditionTrue, reasonAvailable, message
	progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionFalse, reasonAvailable, message

	return []metav1.Condition{ready, progressing}
}

// childNotReadyMessage returns the message naming this child as the reason the
// stack is not ready, or the empty string when the child is ready. kind is
// supplied by the caller because the map's *value* is a list of conditions, which
// says nothing about the kind it was read off — the caller has just used the same
// kind to build the key.
func childNotReadyMessage(kind, name string, conditions []metav1.Condition) string {
	condition := meta.FindStatusCondition(conditions, platformv1alpha1.ConditionReady)

	switch {
	case condition == nil:
		return fmt.Sprintf("%s %s reports no Ready condition", kind, name)
	case condition.Status != metav1.ConditionTrue:
		return fmt.Sprintf("%s %s is not ready", kind, name)
	default:
		return ""
	}
}
