// This file is the cluster-free half of the PreviewEnvironment reconciler,
// beside managedapp_objects.go and paymentstack_objects.go and following the
// same rule: what the owned object should look like, and what the CR's status
// should say about it. Nothing here talks to an API server.
//
// It is also clock-free, which is a stronger claim than it looks. A preview
// environment is the first thing in this operator whose desired state depends
// on the wall clock, and the two places that dependency could have leaked into
// are exactly the two this file refuses it: the expiry is *derived* on every
// call rather than stamped into status, and the conditions are a function of
// the spec and the child alone, never of "how long is left". The one function
// that reads a clock is Reconcile, which owns the single `now` the whole pass
// is judged against.
package controller

import (
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// previewEnvironmentFieldManager is the field manager the child PaymentStack is
// applied under. It is distinct from the other two controllers' for the reason
// ADR-0013 gives: managedFields entries are cluster-global and a manager name is
// effectively immutable, so the three controllers' claims are kept apart from
// the first apply rather than untangled later.
const previewEnvironmentFieldManager = "bosun-previewenvironment-controller"

// reasonExpired is an event reason and *only* an event reason: no condition ever
// carries it. An expired environment is deleted, and a condition describing a
// deleted object has nobody left to read it — ADR-0019 already keeps this
// operator from writing status while a CR is terminating, so the event is the
// whole record of why the object went away. It is also why no third condition
// type appears here (ADR-0010 caps them at Ready and Progressing).
const reasonExpired = "Expired"

// previewStackChildSuffix identifies the one child a PreviewEnvironment owns. It
// is a constant rather than a literal for databaseChildSuffix's reason next door:
// teardown finds the child by recomputing its name, so the write and the read
// have to spell the suffix the same way for ever.
const previewStackChildSuffix = "stack"

// previewStackName is the child PaymentStack's name: the environment's name,
// ADR-0024's doubled dash, and the suffix. Every site that names the child goes
// through it — the builder, the label value, the not-ready message, and the Get
// teardown starts from — so no caller can name the child a second, differing way.
// The argument for deriving the name at all is on desiredPaymentStack below.
func previewStackName(env *platformv1alpha1.PreviewEnvironment) string {
	return env.Name + "--" + previewStackChildSuffix
}

// expiresAt is when the environment's TTL runs out: the moment the API server
// recorded its creation, plus the minutes the spec asks for.
//
// It is recomputed on every call and never stamped into status, which is the
// decision this function exists to make. Both operands are already stored by the
// API server, and one of them — ttlMinutes — is a mutable spec field: a stamped
// expiry would go stale the instant somebody extended a preview they were still
// debugging, and the operator would then collect an environment whose spec says
// it has hours left. Deriving it costs an addition and cannot disagree with the
// object it was derived from.
//
// It takes no clock. "When does this expire" is a property of the object; "has
// it expired" is a question about the present, and answering the second one is
// the caller's job — Reconcile computes `remaining := expiresAt(env).Sub(now)`
// once per pass, so every decision in that pass is judged against a single
// instant rather than against however many times a helper happened to look.
//
// TTLMinutes is dereferenced without a nil check, on the same basis as the
// PaymentStack builders next door: the field carries a +kubebuilder:default, so
// an environment that came from the API server always has it populated, and one
// that did not cannot reach a reconciler.
func expiresAt(env *platformv1alpha1.PreviewEnvironment) time.Time {
	return env.CreationTimestamp.Add(time.Duration(*env.Spec.TTLMinutes) * time.Minute)
}

// desiredPaymentStack builds the one child a PreviewEnvironment owns: the stack
// its template describes.
//
// The child's name is derived, not borrowed: previewStackName appends "--stack",
// so a PreviewEnvironment and the PaymentStack it owns never contend for one name
// in the namespace. That the two kinds cannot collide *in etcd* is true and beside
// the point — the collision that matters is with *another PaymentStack*, and this
// operator is no longer the only writer of them. ArgoCD delivers a deliberately
// environment-neutral PaymentStack "payments" into every namespace it manages
// (config/gitops/base/paymentstack.yaml), and an environment called "payments" in
// that namespace, applied with ForceOwnership, would replace that stack's spec,
// stamp bosun's controller reference onto it, and collect it — its Cluster and its
// PVC included — the moment the TTL ran out.
//
// The separator is ADR-0024's doubled dash, for its reason: suffixes contain no
// "--" and both sides of the joint are alphanumeric, so the last "--" is always
// the separator and the environment's name is recoverable from the child's. It is
// derived on every read as well as every write, so teardown finds the child by
// recomputing its name rather than by listing.
//
// A suffix makes a collision improbable; it cannot make it impossible, because
// nothing stops a human from naming a stack "foo--stack". The guarantee lives in
// ensureChildStack, which refuses to apply over an object this environment does
// not already control. The accepted cost is seven characters: a name that composes
// past the 63-character label-value limit is rejected seven characters sooner than
// before, which is ADR-0024's known gap, not a new one.
//
// The spec is the template verbatim — the whole point of inlining PaymentStackSpec
// in the API was that the API server validates and defaults the template on write,
// so there is nothing left for this function to check or fill in. It is deep-copied
// rather than assigned, so that no slice or pointer in the child aliases the
// environment it was read from and a caller mutating one cannot rewrite the other.
//
// The claim is otherwise the same shape as everywhere else in this package:
// identity, the two labels, one controller owner reference, and the spec. Nothing
// else — under server-side apply a field present here is a field bosun owns
// forever, so the omissions are as much of the contract as the values.
func desiredPaymentStack(env *platformv1alpha1.PreviewEnvironment) *platformv1alpha1.PaymentStack {
	// Two kinds in the same group and version, and they are not interchangeable:
	// the child is a PaymentStack, its owner is the PreviewEnvironment.
	gvk := platformv1alpha1.SchemeGroupVersion.WithKind("PaymentStack")
	ownerGVK := platformv1alpha1.SchemeGroupVersion.WithKind("PreviewEnvironment")
	controller, blockOwnerDeletion := true, true
	name := previewStackName(env)

	return &platformv1alpha1.PaymentStack{
		// Spelled out rather than left to the client: an apply request body is
		// the object's identity, and there is nothing to infer these from once
		// the object is converted to unstructured on its way out.
		TypeMeta: metav1.TypeMeta{APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: env.Namespace,
			Labels:    stackChildLabels(name),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: ownerGVK.GroupVersion().String(),
				Kind:       ownerGVK.Kind,
				// The owner's name, not the child's: this reference names the
				// PreviewEnvironment, which is the one place in the document the
				// undecorated name still belongs.
				Name: env.Name,
				// The garbage collector resolves an owner by UID, not by name.
				UID:                env.UID,
				Controller:         &controller,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: *env.Spec.Template.DeepCopy(),
	}
}

// derivePreviewEnvironmentConditions maps the child stack's conditions onto the
// environment's own Ready and Progressing. stackConditions is what the child
// reported, and a nil slice means the child said nothing — either it has not been
// read yet or it has no status; a non-nil ensureErr means the child could not be
// put in place at all.
//
// It deliberately takes no clock, and that absence is the design, not an
// omission. The Ready message quotes the expiry as an absolute RFC3339 instant
// rather than as a countdown, so it is byte-identical on every pass that observed
// the same object. A countdown would differ on every pass, which would flip
// Reconcile's write-status-only-when-it-changed gate, and each write would wake
// the environment's own watch — a status write feeding the loop that produced it.
// The gate is a correctness guard against exactly that, and a message carrying
// the current time is the one thing that defeats it. Since expiresAt needs no
// clock either, there is nothing for a `now` parameter to be used for, and adding
// one would make the hot loop expressible again.
//
// The shape mirrors deriveStackConditions: two-state Ready, the same reasons, and
// no LastTransitionTime — meta.SetStatusCondition owns that field and only
// advances it when the status actually flips.
func derivePreviewEnvironmentConditions(
	env *platformv1alpha1.PreviewEnvironment,
	stackConditions []metav1.Condition,
	ensureErr error,
) []metav1.Condition {
	ready := metav1.Condition{Type: platformv1alpha1.ConditionReady, ObservedGeneration: env.Generation}
	progressing := metav1.Condition{Type: platformv1alpha1.ConditionProgressing, ObservedGeneration: env.Generation}

	if ensureErr != nil {
		// Not progressing either: nothing is converging, because the write that
		// would start the convergence is what failed.
		message := fmt.Sprintf("failed to ensure the environment's stack: %v", ensureErr)
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonReconcileFailed, message
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionFalse, reasonReconcileFailed, message
		return []metav1.Condition{ready, progressing}
	}

	// Reused rather than restated: a stack reporting nothing and a stack
	// reporting Ready=False send a debugger to different places, and that
	// distinction is already made once, for the same reason, in
	// childNotReadyMessage. The kind is a literal here and at every other site
	// that names it — six in the reconciler, two in this file — because it cannot
	// vary: the child is a platformv1alpha1.PaymentStack, a compile-time type, so
	// there is no drift for a constant to prevent. Most of those sites spell it
	// inside a sentence, where a constant would cost the sentence more than the
	// repetition costs the reader.
	//
	// The name is the derived one, so the message sends a debugger to an object
	// `kubectl get` can find.
	if offender := childNotReadyMessage("PaymentStack", previewStackName(env), stackConditions); offender != "" {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonChildNotReady, offender
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionTrue, reasonChildNotReady, offender
		return []metav1.Condition{ready, progressing}
	}

	// Normalised to UTC before formatting so that the instant prints one way and
	// only one way. A creationTimestamp read back from the API server is already
	// UTC, so this changes nothing in practice; what it buys is that the message
	// cannot start differing because some other decoder handed the same instant
	// over in a different zone.
	message := fmt.Sprintf("the stack is ready; the environment expires at %s",
		expiresAt(env).UTC().Format(time.RFC3339))
	ready.Status, ready.Reason, ready.Message = metav1.ConditionTrue, reasonAvailable, message
	progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionFalse, reasonAvailable, message

	return []metav1.Condition{ready, progressing}
}
