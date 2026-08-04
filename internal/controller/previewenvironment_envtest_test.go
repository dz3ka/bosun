// These tests exercise the PreviewEnvironment reconciler against the same real
// kube-apiserver the other two suites use, and they share this package's single
// TestMain: the control plane, the uncached client, newNamespace and the
// write-counting wrapper all come from managedapp_envtest_test.go (ADR-0007 is
// one control plane per envtest *package*, and this is the same package).
//
// One thing here is unlike anything else in the suite. This is the only
// controller whose output depends on the wall clock, so it is the only one whose
// tests cannot reach half of their subject by writing objects: creationTimestamp
// is assigned by the API server and immutable, and ttlMinutes has Minimum=1, so
// no combination of legal writes puts an environment past its deadline. The
// injected clock is the whole seam — every expiry case below advances a fake one
// and none of them sleeps, which is what keeps "an hour has passed" a
// deterministic statement rather than an hour of test time.
//
// What the environment still cannot do is the same as next door: no PaymentStack
// controller runs against this API server, so the child stack is permanently
// statusless unless a test writes its status itself, and a child that has to sit
// Terminating is held open by a finalizer the test puts on it.
package controller_test

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
	"github.com/dz3ka/bosun/internal/controller"
	"github.com/dz3ka/bosun/internal/preview"
)

// Restated as the literals they are, for the reason the other two suites restate
// theirs: these strings are what reach the cluster and what an operator reads back
// out of it, so a test referencing the controller's unexported constants would be
// asserting a variable name instead of the value a `kubectl describe` shows.
const (
	previewEnvironmentFinalizer = "platform.bosun.dev/previewenvironment-teardown"
	eventReasonExpired          = "Expired"
)

// The suffix the one child's name is composed from, spelled out here rather than
// imported for databaseChildSuffix's reason: the derived name is the contract
// teardown and every operator's `kubectl get` depend on, so the tests state the
// name they expect in full.
const previewStackChildSuffix = "stack"

// previewStackChild is the name the reconciler gives the child of env, restated
// as the rule rather than derived from the reconciler's own function.
func previewStackChild(env *platformv1alpha1.PreviewEnvironment) string {
	return env.Name + "--" + previewStackChildSuffix
}

// fakeClock is the wall clock the reconciler reads, under the test's control.
//
// It is pinned to the environment's own creationTimestamp rather than started at
// zero: the expiry is derived from that timestamp, which the API server assigns,
// so a clock anchored anywhere else would make every offset below approximate.
// Anchored to it, "the TTL has elapsed" is exact arithmetic.
//
// No mutex, for recordingSink's reason: every reconcile that reads this is
// invoked directly from the test goroutine, and no test here runs a manager.
type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) set(instant time.Time)   { c.now = instant }
func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }

// newPreviewEnvironmentReconciler mirrors newReconciler and
// newPaymentStackReconciler, plus the dependency neither of them has: the clock.
func newPreviewEnvironmentReconciler(t *testing.T) (
	*controller.PreviewEnvironmentReconciler,
	*events.FakeRecorder,
	*writeCounts,
	*fakeClock,
) {
	t.Helper()

	counts := new(writeCounts)
	recorder := events.NewFakeRecorder(32)
	clock := &fakeClock{now: time.Now()}
	reconciler := &controller.PreviewEnvironmentReconciler{
		Client:   writeCountingClient{Client: envtestClient(t), counts: counts},
		Recorder: recorder,
		Now:      clock.Now,
	}
	return reconciler, recorder, counts, clock
}

// samplePreviewSpec is the environment every test below starts from: the same
// five-child stack the PaymentStack suite uses, templated verbatim, and no
// ttlMinutes — the API server's default is what a preview environment normally
// gets, and reading the stored value back is what keeps these tests from
// restating the number the CRD owns.
func samplePreviewSpec() platformv1alpha1.PreviewEnvironmentSpec {
	return platformv1alpha1.PreviewEnvironmentSpec{Template: sampleStackSpec()}
}

// createPreviewEnvironment stores a PreviewEnvironment and returns what the API
// server made of it, which is where both halves of the defaulting become visible:
// ttlMinutes from this CRD's own marker, and every template default copied into
// its schema from PaymentStack's.
func createPreviewEnvironment(
	ctx context.Context,
	t *testing.T,
	namespace, name string,
	spec platformv1alpha1.PreviewEnvironmentSpec,
) *platformv1alpha1.PreviewEnvironment {
	t.Helper()

	env := &platformv1alpha1.PreviewEnvironment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       spec,
	}
	if name == "" {
		env.GenerateName = "bosun-test-"
	}
	if err := envtestClient(t).Create(ctx, env); err != nil {
		t.Fatalf("create PreviewEnvironment: %v", err)
	}
	return env
}

func getPreviewEnvironment(ctx context.Context, t *testing.T, namespace, name string) *platformv1alpha1.PreviewEnvironment {
	t.Helper()

	var env platformv1alpha1.PreviewEnvironment
	if err := envtestClient(t).Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &env); err != nil {
		t.Fatalf("get PreviewEnvironment %s/%s: %v", namespace, name, err)
	}
	return &env
}

// previewEnvironmentIsGone reports whether the API server has finished deleting an
// environment, which is the user-visible statement that bosun released it. Only
// NotFound counts, for stackIsGone's reason: reading any other error as "gone"
// would turn a broken environment into a passing assertion.
func previewEnvironmentIsGone(ctx context.Context, t *testing.T, namespace, name string) bool {
	t.Helper()

	var env platformv1alpha1.PreviewEnvironment
	err := envtestClient(t).Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &env)
	if err == nil {
		return false
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("get PreviewEnvironment %s/%s: %v", namespace, name, err)
	}
	return true
}

// deletePreviewEnvironment is deleteStack's twin, and its Get is load-bearing for
// the same reason: while any finalizer remains the API server marks the object
// instead of removing it, so an environment that vanished on DELETE is the failure
// this helper reports — the finalizer was never stored.
func deletePreviewEnvironment(ctx context.Context, t *testing.T, namespace, name string) *platformv1alpha1.PreviewEnvironment {
	t.Helper()

	stub := &platformv1alpha1.PreviewEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	if err := envtestClient(t).Delete(ctx, stub); err != nil {
		t.Fatalf("delete PreviewEnvironment %s/%s: %v", namespace, name, err)
	}

	var terminating platformv1alpha1.PreviewEnvironment
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := envtestClient(t).Get(ctx, key, &terminating); err != nil {
		t.Fatalf("get PreviewEnvironment %s/%s after deleting it: %v (the finalizer should have kept it visible)",
			namespace, name, err)
	}
	return &terminating
}

// reconcilePreviewOnce drives a single pass and returns the Result beside the
// error, which is the one thing reconcileOnce and reconcileStackOnce cannot do:
// both of them fail the test when RequeueAfter is non-zero, and a timed requeue is
// exactly the behaviour under test here. This is the only controller in the
// operator that asks for one — everywhere else the Owns() watch is the only
// trigger (ADR-0008), and a deadline is the one thing no watch delivers.
//
// So it is a third near-copy rather than a generalisation of the other two. The
// seam that would unify all three is reconcile.Reconciler, a *production*
// interface every one of these reconcilers already satisfies — not something
// written for the tests alone — so the extraction is real and available; it is
// simply not worth making for three call sites that assert three different things
// about the Result. A fourth kind is the trigger.
func reconcilePreviewOnce(
	ctx context.Context,
	t *testing.T,
	r *controller.PreviewEnvironmentReconciler,
	namespace, name string,
) (ctrl.Result, error) {
	t.Helper()

	return r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: namespace, Name: name},
	})
}

// previewEnvironmentCondition reads one condition off the stored environment.
func previewEnvironmentCondition(
	ctx context.Context,
	t *testing.T,
	namespace, name, conditionType string,
) *metav1.Condition {
	t.Helper()

	env := getPreviewEnvironment(ctx, t, namespace, name)
	condition := meta.FindStatusCondition(env.Status.Conditions, conditionType)
	if condition == nil {
		t.Fatalf("PreviewEnvironment %s/%s has no %s condition, want one", namespace, name, conditionType)
	}
	return condition
}

// markChildStackReady writes the Ready condition a running PaymentStack
// controller would write. It is markManagedAppReady one kind up: envtest starts no
// controllers at all, so every child status in this file is fabricated.
func markChildStackReady(ctx context.Context, t *testing.T, namespace, name string) {
	t.Helper()

	stack := getStack(ctx, t, namespace, name)
	meta.SetStatusCondition(&stack.Status.Conditions, metav1.Condition{
		Type:    platformv1alpha1.ConditionReady,
		Status:  metav1.ConditionTrue,
		Reason:  "TestFabricated",
		Message: "fabricated by the test: envtest runs no PaymentStack controller",
	})
	if err := envtestClient(t).Status().Update(ctx, stack); err != nil {
		t.Fatalf("write the Ready condition on PaymentStack %s/%s: %v", namespace, name, err)
	}
}

// updateChildStack applies mutate to the child PaymentStack, retrying on conflict.
// It is updateManagedApp for the one kind a PreviewEnvironment owns.
func updateChildStack(
	ctx context.Context,
	t *testing.T,
	namespace, name string,
	mutate func(*platformv1alpha1.PaymentStack),
) {
	t.Helper()

	c := envtestClient(t)
	err := wait.PollUntilContextTimeout(ctx, pollInterval, pollTimeout, true,
		func(ctx context.Context) (bool, error) {
			var stack platformv1alpha1.PaymentStack
			if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &stack); err != nil {
				return false, err
			}
			mutate(&stack)
			if err := c.Update(ctx, &stack); err != nil {
				if apierrors.IsConflict(err) {
					return false, nil
				}
				return false, err
			}
			return true, nil
		})
	if err != nil {
		t.Fatalf("update PaymentStack %s/%s: %v", namespace, name, err)
	}
}

// holdChildStack puts testHoldFinalizer on the child so that bosun's DELETE marks
// it Terminating instead of removing it. It does not fake a slow teardown, it
// produces one — and on a real cluster the stack's own paymentstack-teardown
// finalizer produces exactly the same state, since a PaymentStack takes its
// ManagedApps, its Cluster and its Topics apart in two ordered phases (ADR-0026).
// Nothing runs that controller here, so the test's own string stands in for it.
func holdChildStack(ctx context.Context, t *testing.T, namespace, name string) {
	t.Helper()
	updateChildStack(ctx, t, namespace, name, func(stack *platformv1alpha1.PaymentStack) {
		controllerutil.AddFinalizer(stack, testHoldFinalizer)
	})
}

func releaseChildStack(ctx context.Context, t *testing.T, namespace, name string) {
	t.Helper()
	updateChildStack(ctx, t, namespace, name, func(stack *platformv1alpha1.PaymentStack) {
		controllerutil.RemoveFinalizer(stack, testHoldFinalizer)
	})
}

// assertControllerOwnedByEnvironment is assertControllerOwnedByStack for a
// PreviewEnvironment owner, and checks the same two flags for the same two
// reasons: Controller is what makes this environment the child's single
// reconciler, and BlockOwnerDeletion is what makes deleting the environment wait
// for the stack rather than orphan it.
func assertControllerOwnedByEnvironment(
	t *testing.T,
	refs []metav1.OwnerReference,
	env *platformv1alpha1.PreviewEnvironment,
	what string,
) {
	t.Helper()

	if len(refs) != 1 {
		t.Fatalf("%s owner reference count = %d, want 1", what, len(refs))
	}
	ref := refs[0]

	if want := platformv1alpha1.SchemeGroupVersion.String(); ref.APIVersion != want {
		t.Errorf("%s owner APIVersion = %q, want %q", what, ref.APIVersion, want)
	}
	if ref.Kind != "PreviewEnvironment" {
		t.Errorf("%s owner Kind = %q, want %q", what, ref.Kind, "PreviewEnvironment")
	}
	if ref.Name != env.Name {
		t.Errorf("%s owner Name = %q, want %q", what, ref.Name, env.Name)
	}
	if ref.UID != env.UID {
		t.Errorf("%s owner UID = %q, want %q", what, ref.UID, env.UID)
	}
	if ref.Controller == nil || !*ref.Controller {
		t.Errorf("%s owner Controller = %v, want true", what, ref.Controller)
	}
	if ref.BlockOwnerDeletion == nil || !*ref.BlockOwnerDeletion {
		t.Errorf("%s owner BlockOwnerDeletion = %v, want true", what, ref.BlockOwnerDeletion)
	}
}

// listStacks returns every PaymentStack in a namespace, which is how "exactly one
// child" is stated: reading the expected name back would find the one object it
// asked for and say nothing about a second one beside it.
func listStacks(ctx context.Context, t *testing.T, namespace string) []platformv1alpha1.PaymentStack {
	t.Helper()

	var stacks platformv1alpha1.PaymentStackList
	if err := envtestClient(t).List(ctx, &stacks, client.InNamespace(namespace)); err != nil {
		t.Fatalf("list PaymentStacks in %s: %v", namespace, err)
	}
	return stacks.Items
}

// countReasons is the recorder assertion these tests make most: not "an event of
// this reason appeared" but "exactly this many did", because every event the
// expiry and teardown paths emit is supposed to be bounded by the environment
// rather than by the workqueue (ADR-0017).
func countReasons(reasons []string, want string) int {
	count := 0
	for _, reason := range reasons {
		if reason == want {
			count++
		}
	}
	return count
}

func TestPreviewEnvironmentReconcileCreatesItsStack(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _, clock := newPreviewEnvironmentReconciler(t)

	env := createPreviewEnvironment(ctx, t, namespace, "", samplePreviewSpec())
	clock.set(env.CreationTimestamp.Time)

	if _, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	t.Run("exactly one PaymentStack, named for the environment and controlled by it", func(t *testing.T) {
		stacks := listStacks(ctx, t, namespace)
		if len(stacks) != 1 {
			names := make([]string, 0, len(stacks))
			for _, stack := range stacks {
				names = append(names, stack.Name)
			}
			t.Fatalf("PaymentStacks in the namespace = %v, want exactly one", names)
		}
		if want := previewStackChild(env); stacks[0].Name != want {
			t.Errorf("PaymentStack name = %q, want %q (the environment's name, a doubled dash, and the suffix)",
				stacks[0].Name, want)
		}
		assertControllerOwnedByEnvironment(t, stacks[0].OwnerReferences, env, "PaymentStack")
	})

	// The template is an inlined PaymentStackSpec, so the API server defaulted it
	// on the *environment* before this controller ever saw it. What this asserts is
	// that those filled-in values survived the trip out again: the child is applied
	// unstructured, and the conversion is where an int32 written as something else,
	// or a field the copy dropped, would silently disappear. Read back off the
	// stored child rather than off the builder's return, because a pruned field and
	// a field that was never set are indistinguishable before the round trip.
	t.Run("the template reaches the child with its defaults intact", func(t *testing.T) {
		stack := getStack(ctx, t, namespace, previewStackChild(env))

		if got := len(stack.Spec.Apps); got != 2 {
			t.Fatalf("child spec.apps length = %d, want 2", got)
		}
		if got := stack.Spec.Apps[0].Name; got != "api" {
			t.Errorf("child spec.apps[0].name = %q, want %q (declaration order is load-bearing)", got, "api")
		}
		if got := int32Value(t, stack.Spec.Apps[0].Replicas, "child spec.apps[0].replicas"); got != 2 {
			t.Errorf("child spec.apps[0].replicas = %d, want 2 (the value the template spelled out)", got)
		}
		// The second app spells out neither replicas nor port, so it is the half of
		// the claim that is about defaulting rather than about copying.
		if got := int32Value(t, stack.Spec.Apps[1].Replicas, "child spec.apps[1].replicas"); got != 1 {
			t.Errorf("defaulted child spec.apps[1].replicas = %d, want 1", got)
		}
		if got := int32Value(t, stack.Spec.Apps[1].Port, "child spec.apps[1].port"); got != 8080 {
			t.Errorf("defaulted child spec.apps[1].port = %d, want 8080", got)
		}
		if stack.Spec.Database.StorageSize == nil || *stack.Spec.Database.StorageSize != "1Gi" {
			t.Errorf("defaulted child spec.database.storageSize = %v, want %q", stack.Spec.Database.StorageSize, "1Gi")
		}
		if got := stack.Spec.Messaging.ClusterRef; got != "payments" {
			t.Errorf("child spec.messaging.clusterRef = %q, want %q", got, "payments")
		}
		if got := len(stack.Spec.Messaging.Topics); got != 2 {
			t.Fatalf("child spec.messaging.topics length = %d, want 2", got)
		}
		if got := int32Value(t, stack.Spec.Messaging.Topics[1].Partitions, "child topic partitions"); got != 1 {
			t.Errorf("defaulted child spec.messaging.topics[1].partitions = %d, want 1", got)
		}
	})

	t.Run("the finalizer is stored in the same pass", func(t *testing.T) {
		stored := getPreviewEnvironment(ctx, t, namespace, env.Name)
		if !slices.Contains(stored.Finalizers, previewEnvironmentFinalizer) {
			t.Errorf("finalizers = %v, want them to contain %q", stored.Finalizers, previewEnvironmentFinalizer)
		}
	})
}

// The only RequeueAfter in this operator, and the reason it is not a poll: a
// converging pass asks to be woken once, when the TTL runs out, rather than at
// some fixed interval. The window is what makes that true — a requeue longer than
// the TTL would let an expired environment outlive its deadline, and one that is
// not positive would either never fire or hot-loop the workqueue.
func TestPreviewEnvironmentRequeuesForTheRemainingTTL(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _, clock := newPreviewEnvironmentReconciler(t)

	env := createPreviewEnvironment(ctx, t, namespace, "", samplePreviewSpec())

	// One second into the environment's life. Anchoring to the stored
	// creationTimestamp rather than to the real clock is what makes the arithmetic
	// below exact instead of approximate.
	const elapsed = time.Second
	clock.set(env.CreationTimestamp.Add(elapsed))
	ttl := time.Duration(*getPreviewEnvironment(ctx, t, namespace, env.Name).Spec.TTLMinutes) * time.Minute

	result, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if result.RequeueAfter <= 0 || result.RequeueAfter > ttl {
		t.Errorf("RequeueAfter = %v, want it in (0, %v]: the environment must be woken before its deadline, "+
			"and a non-positive requeue is either never or immediately", result.RequeueAfter, ttl)
	}
	// The exact value, which the window alone does not pin: everything feeding it is
	// deterministic here, so a requeue that is not what is *left* of the TTL — a
	// fixed interval, or the whole TTL restarted on every pass — is a failure even
	// when it lands inside the window.
	if want := ttl - elapsed; result.RequeueAfter != want {
		t.Errorf("RequeueAfter = %v, want %v (the TTL minus the time already spent)", result.RequeueAfter, want)
	}
}

// Idempotence, and the specific way this controller could lose it. It wakes itself
// on a timer, so a status message that differed between two passes over the same
// cluster would flip the write-only-when-changed gate, and every write would wake
// the For() watch on top of the timer — a hot loop bounded by nothing.
//
// Advancing the clock between the two passes is what makes that claim testable.
// The Ready message quotes the expiry as an absolute RFC3339 instant precisely so
// that it is byte-identical however much time has passed, and
// derivePreviewEnvironmentConditions takes no clock at all; a message carrying a
// countdown would pass every other test in this file and fail this one.
func TestPreviewEnvironmentReconcileIsIdempotent(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts, clock := newPreviewEnvironmentReconciler(t)

	env := createPreviewEnvironment(ctx, t, namespace, "", samplePreviewSpec())
	clock.set(env.CreationTimestamp.Time)

	if _, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if counts.applies != 1 {
		t.Fatalf("applies on the first Reconcile = %d, want 1 (the one child stack)", counts.applies)
	}
	if counts.mutations != 2 {
		t.Fatalf("mutations on the first Reconcile = %d, want 2 (the finalizer add and the status update)",
			counts.mutations)
	}

	// No PaymentStack controller runs here, so the child would report nothing for
	// ever and the environment would never reach the Ready branch — the one whose
	// message quotes the deadline, and therefore the only one where a clock could
	// leak into the status.
	markChildStackReady(ctx, t, namespace, previewStackChild(env))
	*counts = writeCounts{}
	recordedReasons(t, recorder)

	// The control pass. An assertion that the next pass mutates nothing proves
	// nothing unless the same counters saw this one mutate something.
	secondResult, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if counts.applies != 1 || counts.mutations != 1 {
		t.Fatalf("applies/mutations on the pass that saw the child become ready = %d/%d, want 1/1 "+
			"(one apply, one status write)", counts.applies, counts.mutations)
	}
	if want := corev1.EventTypeNormal + " " + eventReasonAvailable; countReasons(recordedReasons(t, recorder), want) != 1 {
		t.Errorf("recorded events on the Ready transition = ..., want exactly one %q", want)
	}

	ready := previewEnvironmentCondition(ctx, t, namespace, env.Name, platformv1alpha1.ConditionReady)
	if ready.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %s (%s: %s), want True once the child stack reports Ready",
			ready.Status, ready.Reason, ready.Message)
	}
	// The property the whole test rests on: the message names an instant, not a
	// remaining duration. Asserted directly as well as through the byte comparison
	// below, so a failure says which of the two broke.
	expiry := env.CreationTimestamp.Add(time.Duration(*getPreviewEnvironment(ctx, t, namespace, env.Name).
		Spec.TTLMinutes) * time.Minute).UTC().Format(time.RFC3339)
	if !strings.Contains(ready.Message, expiry) {
		t.Errorf("Ready message = %q, want it to quote the absolute expiry %s", ready.Message, expiry)
	}

	versionBefore := getPreviewEnvironment(ctx, t, namespace, env.Name).ResourceVersion
	childVersionBefore := getStack(ctx, t, namespace, previewStackChild(env)).ResourceVersion

	// Ten minutes of the environment's hour, spent between two otherwise identical
	// passes. Everything a countdown would have moved moves here; nothing the design
	// puts in the status does.
	clock.advance(10 * time.Minute)

	thirdResult, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name)
	if err != nil {
		t.Fatalf("third Reconcile: %v", err)
	}

	t.Run("the second pass mutates nothing", func(t *testing.T) {
		// Cumulative, not reset: "the status-write count stays at one" is the claim,
		// and it is only sayable against a counter that carried the first write
		// forward. The finalizer is already stored by now, so a status update is the
		// only mutation either pass could have issued.
		if counts.mutations != 1 {
			t.Errorf("status writes across both passes = %d, want 1: the Ready message quotes an absolute "+
				"instant, so ten more minutes changes no byte of the status", counts.mutations)
		}
		if counts.applies != 2 {
			t.Errorf("applies across both passes = %d, want 2 (one per pass: SSA applies unconditionally)",
				counts.applies)
		}
		if stored := getPreviewEnvironment(ctx, t, namespace, env.Name); stored.ResourceVersion != versionBefore {
			t.Errorf("PreviewEnvironment resourceVersion = %q, want %q", stored.ResourceVersion, versionBefore)
		}
		if stored := getStack(ctx, t, namespace, previewStackChild(env)); stored.ResourceVersion != childVersionBefore {
			t.Errorf("child PaymentStack resourceVersion = %q, want %q (an unchanged apply is a no-op)",
				stored.ResourceVersion, childVersionBefore)
		}
		if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
			t.Errorf("events on a converged pass = %v, want none", reasons)
		}
		after := previewEnvironmentCondition(ctx, t, namespace, env.Name, platformv1alpha1.ConditionReady)
		if after.Message != ready.Message {
			t.Errorf("Ready message = %q, want it unchanged at %q", after.Message, ready.Message)
		}
		if !after.LastTransitionTime.Equal(&ready.LastTransitionTime) {
			t.Errorf("Ready lastTransitionTime = %v, want it unchanged at %v",
				after.LastTransitionTime, ready.LastTransitionTime)
		}
	})

	t.Run("and still asks to be woken at the deadline", func(t *testing.T) {
		if thirdResult.RequeueAfter <= 0 {
			t.Fatalf("RequeueAfter = %v, want a positive requeue: a converged pass is still the only thing "+
				"that schedules the environment's collection", thirdResult.RequeueAfter)
		}
		// Ten minutes closer than the pass before it. A requeue that did not shrink
		// would be a fixed interval wearing the deadline's clothes.
		if want := secondResult.RequeueAfter - 10*time.Minute; thirdResult.RequeueAfter != want {
			t.Errorf("RequeueAfter = %v, want %v (ten minutes less than the previous pass asked for)",
				thirdResult.RequeueAfter, want)
		}
	})
}

// The milestone's whole point: the environment collects itself. Nothing outside
// bosun deletes it, no cron runs, and the only input that changed between the pass
// before this one and this one is the clock.
//
// It deletes *itself* rather than its stack, which is why the assertions below are
// about a deletionTimestamp rather than about a missing child: the environment's
// own finalizer then runs the same teardown a `kubectl delete` would, so a TTL
// running out and a human deleting the object leave the cluster in the same state.
func TestPreviewEnvironmentDeletesItselfWhenTheTTLElapses(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts, clock := newPreviewEnvironmentReconciler(t)

	env := createPreviewEnvironment(ctx, t, namespace, "", samplePreviewSpec())
	clock.set(env.CreationTimestamp.Time)
	if _, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name); err != nil {
		t.Fatalf("converging Reconcile: %v", err)
	}

	stored := getPreviewEnvironment(ctx, t, namespace, env.Name)
	ttl := time.Duration(*stored.Spec.TTLMinutes) * time.Minute
	*counts = writeCounts{}
	recordedReasons(t, recorder)

	// One second past the deadline. The boundary itself — exactly at the expiry —
	// is pinned by TestTheExpiryBoundary in the cluster-free half.
	clock.set(env.CreationTimestamp.Add(ttl + time.Second))

	result, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name)
	if err != nil {
		t.Fatalf("expiring Reconcile: %v", err)
	}

	t.Run("the environment is deleted", func(t *testing.T) {
		terminating := getPreviewEnvironment(ctx, t, namespace, env.Name)
		if terminating.DeletionTimestamp.IsZero() {
			t.Fatal("PreviewEnvironment deletionTimestamp = nil, want the expired environment deleted")
		}
		// Still visible because bosun's own finalizer is what the delete ran into, so
		// the teardown of the child stack happens on a later pass rather than being
		// skipped.
		if !slices.Contains(terminating.Finalizers, previewEnvironmentFinalizer) {
			t.Errorf("finalizers = %v, want them to still contain %q", terminating.Finalizers, previewEnvironmentFinalizer)
		}
	})

	t.Run("exactly one Expired event, and no status write", func(t *testing.T) {
		reasons := recordedReasons(t, recorder)
		want := corev1.EventTypeNormal + " " + eventReasonExpired
		if got := countReasons(reasons, want); got != 1 {
			t.Errorf("recorded events = %v, want exactly one %q: the expiry is announced once per environment, "+
				"not once per pass", reasons, want)
		}
		// ADR-0019 by way of the delete: the expiring pass returns before the status
		// block, so an expired environment's last status is the one it had while it
		// was alive.
		if counts.mutations != 0 {
			t.Errorf("Create/Update/Patch/status writes on the expiring pass = %d, want 0", counts.mutations)
		}
		if counts.applies != 0 {
			t.Errorf("applies on the expiring pass = %d, want 0: an expired environment is not converged first",
				counts.applies)
		}
	})

	t.Run("and it asks for no further requeue", func(t *testing.T) {
		// The deadline has been acted on, so there is nothing left to wake up for: the
		// delete it just issued produces its own watch event, and the next pass takes
		// the terminating exit.
		if result.RequeueAfter != 0 {
			t.Errorf("RequeueAfter = %v, want 0 on the pass that collected the environment", result.RequeueAfter)
		}
	})
}

// An environment whose TTL was already over on its first pass — a manifest applied
// from a branch nobody merged for two hours, or a controller that was down while
// the deadline went by. It must create nothing at all: the expiry check sits
// *before* ensureFinalizer, so an environment that never reached the converge
// branch owns nothing, and deleting it therefore orphans nothing.
//
// The order is the whole claim. Converging first and expiring afterwards would
// apply a stack, then delete its owner, and leave the cluster to garbage-collect a
// PaymentStack that was created for no reason — five children, on a cluster where
// bosun's stack controller would have had to reconcile them first.
func TestPreviewEnvironmentCreatesNoStackWhenItIsAlreadyExpired(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts, clock := newPreviewEnvironmentReconciler(t)

	env := createPreviewEnvironment(ctx, t, namespace, "", samplePreviewSpec())
	stored := getPreviewEnvironment(ctx, t, namespace, env.Name)
	clock.set(env.CreationTimestamp.Add(time.Duration(*stored.Spec.TTLMinutes)*time.Minute + time.Second))

	result, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if stacks := listStacks(ctx, t, namespace); len(stacks) != 0 {
		t.Errorf("PaymentStacks in the namespace = %d, want none: an environment that expired before its first "+
			"pass never gets a finalizer, and therefore never gets a child", len(stacks))
	}
	// No finalizer was ever stored, so this delete is not a mark — the object is
	// gone outright, which is the observable difference between this case and the
	// one above.
	if !previewEnvironmentIsGone(ctx, t, namespace, env.Name) {
		t.Error("PreviewEnvironment still exists, want it deleted outright: nothing put a finalizer on it")
	}
	if counts.applies != 0 || counts.mutations != 0 {
		t.Errorf("applies/mutations = %d/%d, want 0/0: the expiry exit precedes both the finalizer and the child",
			counts.applies, counts.mutations)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want 0", result.RequeueAfter)
	}
	reasons := recordedReasons(t, recorder)
	if want := corev1.EventTypeNormal + " " + eventReasonExpired; countReasons(reasons, want) != 1 {
		t.Errorf("recorded events = %v, want exactly one %q", reasons, want)
	}
}

// Teardown, and the reason it is not a single pass like ManagedApp's (ADR-0016):
// the child carries its own finalizer, so a DELETE only *starts* its teardown.
// Releasing the environment's finalizer in the same pass would make
// `kubectl delete previewenvironment` return while the stack, its ManagedApps, its
// Cluster and its Topics were all still terminating — and re-creating the
// environment under the same name would then wedge, since the API server does not
// resurrect a terminating object.
//
// The waiting pass is the other half of the claim: it removed nothing, so it says
// nothing (ADR-0017) and writes nothing (ADR-0019). An event per waiting pass
// would be a stream bounded by the workqueue rather than by the teardown.
func TestPreviewEnvironmentTeardownWaitsForItsStack(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts, clock := newPreviewEnvironmentReconciler(t)

	env := createPreviewEnvironment(ctx, t, namespace, "", samplePreviewSpec())
	clock.set(env.CreationTimestamp.Time)
	if _, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name); err != nil {
		t.Fatalf("converging Reconcile: %v", err)
	}

	holdChildStack(ctx, t, namespace, previewStackChild(env))
	deletePreviewEnvironment(ctx, t, namespace, env.Name)
	*counts = writeCounts{}
	recordedReasons(t, recorder)

	result, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name)
	if err != nil {
		t.Fatalf("first teardown Reconcile: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter on a teardown pass = %v, want 0: the child's own Delete event wakes the next one",
			result.RequeueAfter)
	}

	t.Run("the stack is deleted once and the environment keeps its finalizer", func(t *testing.T) {
		child := getStack(ctx, t, namespace, previewStackChild(env))
		if child.DeletionTimestamp.IsZero() {
			t.Error("child PaymentStack deletionTimestamp = nil, want the teardown to have deleted it")
		}

		reasons := recordedReasons(t, recorder)
		if want := corev1.EventTypeNormal + " " + eventReasonDeleted; countReasons(reasons, want) != 1 {
			t.Errorf("recorded events = %v, want exactly one %q", reasons, want)
		}

		stored := getPreviewEnvironment(ctx, t, namespace, env.Name)
		if !slices.Contains(stored.Finalizers, previewEnvironmentFinalizer) {
			t.Errorf("finalizers = %v, want them to still contain %q: the child is still terminating",
				stored.Finalizers, previewEnvironmentFinalizer)
		}
		if counts.mutations != 0 {
			t.Errorf("Create/Update/Patch/status writes on a terminating pass = %d, want 0", counts.mutations)
		}
		if counts.applies != 0 {
			t.Errorf("applies on a terminating pass = %d, want 0: a terminating environment is never re-applied",
				counts.applies)
		}
	})

	t.Run("a pass with the stack still terminating is silent", func(t *testing.T) {
		*counts = writeCounts{}
		versionBefore := getPreviewEnvironment(ctx, t, namespace, env.Name).ResourceVersion

		if _, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name); err != nil {
			t.Fatalf("waiting teardown Reconcile: %v", err)
		}

		if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
			t.Errorf("events on a waiting pass = %v, want none: it removed nothing", reasons)
		}
		if counts.mutations != 0 {
			t.Errorf("writes on a waiting pass = %d, want 0", counts.mutations)
		}
		stored := getPreviewEnvironment(ctx, t, namespace, env.Name)
		if stored.ResourceVersion != versionBefore {
			t.Errorf("PreviewEnvironment resourceVersion = %q, want %q", stored.ResourceVersion, versionBefore)
		}
		if !slices.Contains(stored.Finalizers, previewEnvironmentFinalizer) {
			t.Errorf("finalizers = %v, want them to still contain %q", stored.Finalizers, previewEnvironmentFinalizer)
		}
	})

	t.Run("teardown completes once the stack is released", func(t *testing.T) {
		releaseChildStack(ctx, t, namespace, previewStackChild(env))
		waitUntil(ctx, t, "the child PaymentStack is gone", func(ctx context.Context) bool {
			return stackIsGone(ctx, t, namespace, previewStackChild(env))
		})

		if _, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name); err != nil {
			t.Fatalf("final teardown Reconcile: %v", err)
		}

		if !previewEnvironmentIsGone(ctx, t, namespace, env.Name) {
			t.Error("PreviewEnvironment still exists, want the finalizer removed once its stack was gone")
		}
		// Nothing to announce: this pass removed nothing, the Deleted event for the
		// stack was emitted by the pass that issued the DELETE.
		if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
			t.Errorf("events on the completing pass = %v, want none", reasons)
		}
	})
}

// foreignStackSpec is a PaymentStack spec no PreviewEnvironment in this file
// templates, so that "the stack was left alone" is a statement about its contents
// and not only about its resourceVersion: an apply that replaced this spec with
// samplePreviewSpec's would be visible field by field.
func foreignStackSpec() platformv1alpha1.PaymentStackSpec {
	spec := sampleStackSpec()
	spec.Apps = []platformv1alpha1.PaymentStackApp{{Name: "gitops-only", Image: "nginx:1.27"}}
	spec.Messaging.ClusterRef = "delivered-by-argocd"
	return spec
}

// createForeignStack stores a PaymentStack bosun did not create, with whatever
// owner references the case is about. createStack cannot do this: the ownership
// is the whole subject here, and it has to be in place before the first reconcile
// rather than patched on afterwards.
func createForeignStack(
	ctx context.Context,
	t *testing.T,
	namespace, name string,
	refs []metav1.OwnerReference,
) *platformv1alpha1.PaymentStack {
	t.Helper()

	stack := &platformv1alpha1.PaymentStack{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, OwnerReferences: refs},
		Spec:       foreignStackSpec(),
	}
	if err := envtestClient(t).Create(ctx, stack); err != nil {
		t.Fatalf("create the foreign PaymentStack %s/%s: %v", namespace, name, err)
	}
	return stack
}

// assertStackUntouched re-reads a stack and fails if anything about it moved.
// resourceVersion is the byte-level claim — the API server bumps it on any write,
// server-side apply included — and the spec and owner references are compared as
// well so that a failure says which half of the damage was done.
func assertStackUntouched(ctx context.Context, t *testing.T, before *platformv1alpha1.PaymentStack) {
	t.Helper()

	after := getStack(ctx, t, before.Namespace, before.Name)
	if after.ResourceVersion != before.ResourceVersion {
		t.Errorf("PaymentStack %s/%s resourceVersion = %q, want %q: nothing may have written to it",
			before.Namespace, before.Name, after.ResourceVersion, before.ResourceVersion)
	}
	if !reflect.DeepEqual(after.Spec, before.Spec) {
		t.Errorf("PaymentStack %s/%s spec = %+v, want it unchanged at %+v",
			before.Namespace, before.Name, after.Spec, before.Spec)
	}
	if !reflect.DeepEqual(after.OwnerReferences, before.OwnerReferences) {
		t.Errorf("PaymentStack %s/%s ownerReferences = %+v, want them unchanged at %+v: an apply under "+
			"ForceOwnership would have stamped bosun's controller reference on",
			before.Namespace, before.Name, after.OwnerReferences, before.OwnerReferences)
	}
}

// The defect this whole naming rule exists for, from both ends. A PaymentStack
// standing at the child's name that this environment does not control is somebody
// else's object — ArgoCD's, or a human's — and bosun must neither apply over it nor
// collect it. The apply is the dangerous half: it goes out with ForceOwnership, so
// it would replace the stack's spec *and* stamp bosun's controller reference onto
// it, after which teardown would see its own reference and delete the stack, its
// ManagedApps, and its Cluster with the PVC inside.
//
// Both owner-reference shapes are run, because they reach the same predicate from
// different directions: a stack nothing controls (the GitOps case) and a stack a
// *different* environment controls (the same name recreated, ADR-0028's reason for
// matching on UID rather than name). Each case then goes on to expire, so the
// refusal on the way in and the refusal on the way out are pinned by one test —
// they are the same function, and a regression in either half loses the object.
func TestPreviewEnvironmentWillNotAdoptAStackItDoesNotControl(t *testing.T) {
	controllerRef := true

	tests := []struct {
		name string
		refs func(env *platformv1alpha1.PreviewEnvironment) []metav1.OwnerReference
	}{
		{
			name: "a stack nothing controls, as ArgoCD delivers it",
			refs: func(*platformv1alpha1.PreviewEnvironment) []metav1.OwnerReference { return nil },
		},
		{
			name: "a stack controlled by an earlier environment of the same name",
			refs: func(env *platformv1alpha1.PreviewEnvironment) []metav1.OwnerReference {
				return []metav1.OwnerReference{{
					APIVersion: platformv1alpha1.SchemeGroupVersion.String(),
					Kind:       "PreviewEnvironment",
					Name:       env.Name,
					// Same name, different UID: the environment that owned this stack
					// was deleted and recreated, and the object left behind belongs to
					// the dead one.
					UID:        "6b1d0c22-0000-4000-8000-1f0e2d3c4b5a",
					Controller: &controllerRef,
				}}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c := envtestClient(t)
			namespace := newNamespace(ctx, t, c)
			reconciler, recorder, _, clock := newPreviewEnvironmentReconciler(t)

			env := createPreviewEnvironment(ctx, t, namespace, "pr-42", samplePreviewSpec())
			clock.set(env.CreationTimestamp.Time)
			foreign := createForeignStack(ctx, t, namespace, previewStackChild(env), tc.refs(env))

			_, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name)
			if err == nil {
				t.Fatal("Reconcile error = nil, want the pass to fail rather than apply over a foreign PaymentStack")
			}
			if !strings.Contains(err.Error(), "refusing to adopt") {
				t.Errorf("Reconcile error = %v, want it to say the stack was not adopted", err)
			}

			t.Run("the foreign stack is untouched", func(t *testing.T) {
				assertStackUntouched(ctx, t, foreign)
				if stacks := listStacks(ctx, t, namespace); len(stacks) != 1 {
					t.Errorf("PaymentStacks in the namespace = %d, want 1: the refused apply created nothing "+
						"beside it either", len(stacks))
				}
			})

			t.Run("the environment reports the refusal", func(t *testing.T) {
				ready := previewEnvironmentCondition(ctx, t, namespace, env.Name, platformv1alpha1.ConditionReady)
				if ready.Status != metav1.ConditionFalse {
					t.Errorf("Ready = %s, want False", ready.Status)
				}
				if ready.Reason != eventReasonReconcileFailed {
					t.Errorf("Ready reason = %q, want %q", ready.Reason, eventReasonReconcileFailed)
				}
				reasons := recordedReasons(t, recorder)
				if want := corev1.EventTypeWarning + " " + eventReasonReconcileFailed; countReasons(reasons, want) != 1 {
					t.Errorf("recorded events = %v, want exactly one %q", reasons, want)
				}
			})

			// The half the UID guard in tearDownStack was already supposed to cover, now
			// reached through the derived name. Expiry is the realistic route to it: the
			// environment collects itself, and this is the pass where a stack bosun never
			// created would go down with it.
			t.Run("and the expiry collects the environment without collecting the stack", func(t *testing.T) {
				stored := getPreviewEnvironment(ctx, t, namespace, env.Name)
				clock.set(env.CreationTimestamp.Add(time.Duration(*stored.Spec.TTLMinutes)*time.Minute + time.Second))

				if _, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name); err != nil {
					t.Fatalf("expiring Reconcile: %v", err)
				}
				if _, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name); err != nil {
					t.Fatalf("teardown Reconcile: %v", err)
				}

				if !previewEnvironmentIsGone(ctx, t, namespace, env.Name) {
					t.Error("PreviewEnvironment still exists, want teardown to have removed its finalizer: " +
						"a stack that is not bosun's is not something to wait for")
				}
				assertStackUntouched(ctx, t, foreign)
			})
		})
	}
}

// The name-level half of the same defect, in the shape it actually ships in: M4a's
// GitOps layer delivers a deliberately environment-neutral PaymentStack called
// "payments" into every namespace it manages, and nothing stops somebody opening a
// preview environment called "payments" beside it. Before the suffix the two were
// one object; after it they are two, and this test is the one that fails if the
// child's name ever goes back to being borrowed.
func TestPreviewEnvironmentChildDoesNotCollideWithTheGitOpsStack(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _, clock := newPreviewEnvironmentReconciler(t)

	const shared = "payments"
	gitops := createForeignStack(ctx, t, namespace, shared, nil)

	env := createPreviewEnvironment(ctx, t, namespace, shared, samplePreviewSpec())
	clock.set(env.CreationTimestamp.Time)

	if _, err := reconcilePreviewOnce(ctx, t, reconciler, namespace, env.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	t.Run("the environment gets its own stack beside the delivered one", func(t *testing.T) {
		if stacks := listStacks(ctx, t, namespace); len(stacks) != 2 {
			names := make([]string, 0, len(stacks))
			for _, stack := range stacks {
				names = append(names, stack.Name)
			}
			t.Fatalf("PaymentStacks in the namespace = %v, want two: the delivered one and the child", names)
		}
		child := getStack(ctx, t, namespace, shared+"--"+previewStackChildSuffix)
		assertControllerOwnedByEnvironment(t, child.OwnerReferences, env, "child PaymentStack")
		if got := child.Spec.Messaging.ClusterRef; got != "payments" {
			t.Errorf("child spec.messaging.clusterRef = %q, want the environment's template value %q",
				got, "payments")
		}
	})

	t.Run("and the delivered stack is untouched", func(t *testing.T) {
		assertStackUntouched(ctx, t, gitops)
	})
}

// The sample is a file a human applies with kubectl, so what it has to be is
// admissible — and the only way to know that is to send exactly its bytes to a
// real API server. No kustomize and no subprocess, for gitops_manifests's reason:
// anything interposed between the file and the server would be testing the
// interposer.
//
// What this does NOT restate: that the CRD defaults ttlMinutes and every inlined
// template field. That contract belongs to the schema and is pinned by
// TestPreviewEnvironmentDefaultsEveryOptionalField in api/v1alpha1. What is
// asserted here is what *this file* claims — the values it spells out reach the
// object rather than being pruned or overridden, and the one field it deliberately
// omits comes back filled in, because that pairing is the lesson the sample's
// comments teach and a sample whose comments are wrong is worse than none.
func TestPreviewEnvironmentSampleManifestIsValid(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	sample := readApplicationManifest(t,
		filepath.Join("..", "..", "config", "samples", "platform_v1alpha1_previewenvironment.yaml"))

	want := platformv1alpha1.SchemeGroupVersion.WithKind("PreviewEnvironment")
	if got := sample.GroupVersionKind(); got != want {
		t.Fatalf("apiVersion/kind = %s, want %s", got, want)
	}
	// The only edit made to the decoded bytes. The sample declares no namespace —
	// `kubectl apply -f` puts it in whichever one the context names — so a test
	// namespace stands in for that choice; every field the file does spell out is
	// sent exactly as written.
	sample.SetNamespace(namespace)

	t.Run("the API server admits it, and keeps what it spells out", func(t *testing.T) {
		manifest := sample.DeepCopy()
		if err := c.Create(ctx, manifest); err != nil {
			t.Fatalf("create the sample PreviewEnvironment: %v", err)
		}

		// The Get is the assertion, not a formality: what comes back is what the API
		// server kept after defaulting the omissions and pruning anything the schema
		// does not define.
		stored := getPreviewEnvironment(ctx, t, namespace, manifest.GetName())

		// 30, not the schema's 60: a stored default would mean the sample's own line
		// never reached the object, which is exactly what a misspelled field looks
		// like after pruning.
		if stored.Spec.TTLMinutes == nil || *stored.Spec.TTLMinutes != 30 {
			t.Errorf("stored ttlMinutes = %v, want 30 — the value the sample spells out, not the CRD's default",
				stored.Spec.TTLMinutes)
		}
		if got := len(stored.Spec.Template.Apps); got != 2 {
			t.Fatalf("stored template.apps length = %d, want 2", got)
		}
		// The sample's central pairing: checkout spells out the port its image
		// actually serves on, ledger omits it and is given the default that does not
		// match the same image. Both halves are read back, because the comment in the
		// file claims both.
		if got := int32Value(t, stored.Spec.Template.Apps[0].Port, "template.apps[0].port"); got != 80 {
			t.Errorf("stored template.apps[0].port = %d, want 80", got)
		}
		if got := int32Value(t, stored.Spec.Template.Apps[1].Port, "template.apps[1].port"); got != 8080 {
			t.Errorf("stored template.apps[1].port = %d, want 8080 (the default the sample omits on purpose)", got)
		}
		if got := stored.Spec.Template.Messaging.ClusterRef; got != "payments" {
			t.Errorf("stored template.messaging.clusterRef = %q, want %q", got, "payments")
		}
	})

	// The negative control every assertion above rests on. A CRD schema *prunes*
	// fields it does not define rather than rejecting them, so "the server stored
	// what the file says" proves the schema is present only if something proves it
	// is also enforced. ttlMinutes: 0 is the cheapest such proof and the one the
	// pointer in the Go type exists for: an explicit zero is a distinct value from
	// an omitted field, so it reaches Minimum=1 instead of being quietly replaced by
	// the default 60.
	t.Run("the same manifest with ttlMinutes: 0 is rejected", func(t *testing.T) {
		invalid := sample.DeepCopy()
		invalid.SetName(sample.GetName() + "-zero-ttl")
		if err := unstructured.SetNestedField(invalid.Object, int64(0), "spec", "ttlMinutes"); err != nil {
			t.Fatalf("set spec.ttlMinutes on the copied sample: %v", err)
		}

		err := c.Create(ctx, invalid)
		if err == nil {
			t.Fatal("create error = nil, want the CRD's Minimum=1 to reject ttlMinutes: 0")
		}
		// Invalid specifically, not merely non-nil: a NotFound here would mean the CRD
		// never installed and this whole test proves nothing.
		if !apierrors.IsInvalid(err) {
			t.Errorf("create error = %v, want an Invalid from the CRD's Minimum=1 validation", err)
		}
	})
}

// What internal/preview renders is a document for kubectl, so the only question
// worth asking about it is whether an API server takes it. Its own tests are unit
// tests and can only state what Build put in the struct; the schema that decides
// whether that struct is admissible is generated from markers in api/v1alpha1 that
// the rendering package never reads, and neither side fails to compile when they
// drift apart. This is the case that notices.
//
// It renders from config/samples/platform_v1alpha1_paymentstack.yaml because that
// is the file CI points --template at: a stack sample edited into something the
// preview schema rejects fails here rather than in a pull request's pipeline, with
// no cluster of its own to look at.
//
// The neighbouring sample test deliberately does not restate the CRD's defaulting,
// and this one is not restating it either, despite reading two defaults back. The
// claim here is about the *render*: that it leaves ttlMinutes unset and leaves the
// template's omissions alone, deferring both to the schema instead of baking
// numbers of its own into a document nobody would think to check.
func TestPreviewEnvironmentRenderedForAPullRequestIsAdmissible(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	const (
		repository  = "dz3ka/bosun"
		pullRequest = 42
		headSHA     = "0f1e2d3c4b5a69788796a5b4c3d2e1f000112233"
		overrideTag = "pr-42-0f1e2d3"
	)

	template, err := preview.LoadTemplate(
		filepath.Join("..", "..", "config", "samples", "platform_v1alpha1_paymentstack.yaml"))
	if err != nil {
		t.Fatalf("load the stack template: %v", err)
	}

	// No TTLMinutes, which is how CI renders when nobody asked for one. The image
	// override is the reason CI renders at all — it is where the pull request's
	// freshly built tag enters — and the sample's two apps both run nginx, so the
	// one entry has to reach both of them.
	env, err := preview.Build(template, preview.Options{
		Repository:  repository,
		PullRequest: pullRequest,
		HeadSHA:     headSHA,
		Namespace:   namespace,
		Images:      []string{"nginx=" + overrideTag},
	})
	if err != nil {
		t.Fatalf("build the preview environment: %v", err)
	}

	if err := c.Create(ctx, env); err != nil {
		t.Fatalf("create the rendered PreviewEnvironment: %v", err)
	}

	// The read-back is the assertion, not the Create: a CRD schema prunes what it
	// does not define rather than objecting, so what the render actually delivered
	// is only visible in what the API server kept.
	stored := getPreviewEnvironment(ctx, t, namespace, env.Name)

	t.Run("the pull request's identity survives as annotations", func(t *testing.T) {
		// The keys are spelled out rather than imported for this file's usual
		// reason: they are what somebody reads out of a `kubectl describe` when they
		// have an environment on a cluster and need the commit it came from, and the
		// name carries only a digest of the repository.
		if got := stored.Annotations["platform.bosun.dev/repository"]; got != repository {
			t.Errorf("stored repository annotation = %q, want %q", got, repository)
		}
		if got := stored.Annotations["platform.bosun.dev/head-sha"]; got != headSHA {
			t.Errorf("stored head-sha annotation = %q, want %q", got, headSHA)
		}
	})

	t.Run("the TTL the render left unset is the CRD's", func(t *testing.T) {
		if stored.Spec.TTLMinutes == nil || *stored.Spec.TTLMinutes != 60 {
			t.Errorf("stored ttlMinutes = %v, want the schema's own default 60 — a render that"+
				" spelled a number out here would be a second place to change it",
				stored.Spec.TTLMinutes)
		}
	})

	t.Run("the override reaches every app running that image", func(t *testing.T) {
		if got := len(stored.Spec.Template.Apps); got != 2 {
			t.Fatalf("stored template.apps length = %d, want the sample's 2", got)
		}
		for i, app := range stored.Spec.Template.Apps {
			if want := "nginx:" + overrideTag; app.Image != want {
				t.Errorf("stored template.apps[%d] (%s) image = %q, want %q", i, app.Name, app.Image, want)
			}
		}
	})

	t.Run("and the template's omissions are defaulted, not rendered", func(t *testing.T) {
		// The sample omits replicas and port on its second app on purpose. Reading
		// them back filled in is what says the render copied the template rather than
		// completing it: a value invented here would be bosun's opinion of a port,
		// stored on the object, silently disagreeing with the CRD that owns it.
		second := stored.Spec.Template.Apps[1]
		if got := int32Value(t, second.Replicas, "template.apps[1].replicas"); got != 1 {
			t.Errorf("stored template.apps[1].replicas = %d, want the schema's default 1", got)
		}
		if got := int32Value(t, second.Port, "template.apps[1].port"); got != 8080 {
			t.Errorf("stored template.apps[1].port = %d, want the schema's default 8080", got)
		}
		// And the first app's spelled-out port is still its own, which is what makes
		// the line above a default rather than a value written over everything.
		if got := int32Value(t, stored.Spec.Template.Apps[0].Port, "template.apps[0].port"); got != 80 {
			t.Errorf("stored template.apps[0].port = %d, want the sample's 80", got)
		}
	})
}
