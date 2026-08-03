//go:build chaos

// The conformance table for the six owned objects nothing watches (S6a–S6f).
//
// PRD F11 asks for "random deletion of owned resources converges to Ready
// within 2 minutes". For the Deployment and the Service that is true, and
// owned_objects_test.go proves it. For these six it is false, and the falseness
// is a decision rather than a defect: ADR-0055 priced watching them — a
// cluster-wide ConfigMap informer, an unstructured informer per third-party
// kind, and a manager that refuses to boot where a CRD is absent — and rejected
// it. Nothing else fills the gap either: there is no periodic resync anywhere in
// this operator, and the one RequeueAfter it has (previewenvironment_controller.
// go) carries a TTL and never revisits child state. So a deleted ServiceMonitor
// stays deleted *indefinitely*, not merely for a while, until something
// unrelated reconciles its parent.
//
// This file makes that contract executable, in two halves that only mean
// something together:
//
//   - deleted, and left alone, all six stay gone (the watch really is absent);
//   - the parent is touched, and all six come back (the apply really is
//     unconditional, on every pass, so what is missing is the trigger and not
//     the convergence).
//
// The first half alone would pass against an operator that had never written
// these objects at all, which is why the second is not optional.
//
// # One quiet window, not six
//
// All six deletes happen together and share a single ~10s window. That is
// faster than six windows, and it is also the stronger control: one stray
// reconcile of either parent restores every object that parent owns, so a
// single leaked trigger fails the assertion for four kinds at once instead of
// hiding in whichever kind was not being watched at the time.
//
// # Why nothing here waits for the PaymentStack to be Ready
//
// It never will be. deriveStackConditions folds the CNPG Cluster and every Topic
// into stack readiness, and no CloudNativePG or Redpanda operator runs anywhere
// in this repository — the vendored CRDs make those objects creatable and
// nothing reconciles them, so they never acquire a status. A PaymentStack here
// is permanently Ready=False/ChildNotReady. Every wait below is on a child
// object's existence, which is a fact about what bosun wrote.
package chaos

import (
	"context"
	"fmt"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// The topic this scenario's stack declares. It is a plain name and not a
// fixture: childName composes it into the Topic's object name verbatim
// (paymentstack_objects.go), so the string here is half of the name asserted
// below.
const chaosTopicName = "payments"

// touchAnnotation is what a scenario writes onto a parent to provoke a
// reconcile of it.
//
// An annotation and not a spec field, because the point is to trigger the loop
// without changing anything it converges towards — a spec edit would leave
// "were the objects restored, or merely written for the first time under a new
// desired state?" open. Note what this does *not* do: for a custom resource with
// a status subresource the API server increments metadata.generation only when
// something outside metadata changes, so an annotation write leaves the
// generation exactly where it was. It still wakes the controller, because
// SetupWithManager registers For() with no predicate and every update event on
// the parent is enqueued — which is the honest statement of what these six
// objects depend on: not a resync, not a generation bump, just somebody else
// touching the parent.
const touchAnnotation = "chaos.bosun.dev/touched-at"

func TestUnwatchedKinds(t *testing.T) {
	startManager(t)
	ns := newScenarioNamespace(t)

	const appName = "observed"
	const stackName = "stack"

	// The ManagedApp carrying the four app-level unwatched objects. Its own
	// Deployment and Service are watched and are not this file's subject; they
	// are here because the objects under test only exist beside them.
	createChaosApp(t, ns, appName, platformv1alpha1.ManagedAppSpec{
		Image:    workloadImage,
		Replicas: replicas(1),
	})

	// The PaymentStack carrying the other two. Everything optional is left to the
	// CRD's defaults — this scenario asserts nothing about instance counts or
	// partitions, and a number stated here would read as one that mattered.
	stack := &platformv1alpha1.PaymentStack{
		ObjectMeta: metav1.ObjectMeta{Name: stackName, Namespace: ns},
		Spec: platformv1alpha1.PaymentStackSpec{
			Apps: []platformv1alpha1.PaymentStackApp{
				{Name: "api", Image: workloadImage},
			},
			Messaging: platformv1alpha1.PaymentStackMessaging{
				ClusterRef: "redpanda",
				Topics:     []platformv1alpha1.PaymentStackTopic{{Name: chaosTopicName}},
			},
		},
	}
	if err := k8sClient.Create(t.Context(), stack); err != nil {
		t.Fatalf("create PaymentStack %s/%s: %v", ns, stackName, err)
	}

	parents := map[parentKind]string{
		parentManagedApp:   appName,
		parentPaymentStack: stackName,
	}

	// The five statically-nameable kinds from the harness's table, plus the Topic
	// this stack declared. The Topic is built here rather than in the table
	// because its name comes out of spec.messaging.topics: no func(parent string)
	// string can produce it without knowing the spec, and a table entry that
	// guessed a topic name would assert against an object nothing ever wrote.
	cases := append(append([]unwatchedKind{}, unwatchedKinds...), unwatchedKind{
		gvk:    schema.GroupVersionKind{Group: "cluster.redpanda.com", Version: "v1alpha2", Kind: "Topic"},
		name:   func(parent string) string { return parent + "--" + chaosTopicName },
		parent: parentPaymentStack,
	})
	if len(cases) != 6 {
		t.Fatalf("the unwatched-kind table has %d entries, want 6 (S6a–S6f)", len(cases))
	}

	// Step 1: all six exist. A precondition and not a claim — the interesting
	// claims are what happens after they are deleted — but a hard one: an object
	// that was never written cannot be observed to stay away.
	for _, c := range cases {
		parent := parents[c.parent]
		waitFor(t, convergenceTimeout, fmt.Sprintf("%s %s to be created", c.gvk.Kind, c.name(parent)),
			func(ctx context.Context) (bool, error) {
				return unwatchedObjectExists(ctx, c, ns, parent)
			})
	}

	// Everything has to stop moving before anything is deleted. A ManagedApp's
	// status changes as its Deployment rolls out, PaymentStack Owns(ManagedApp),
	// and every one of those status writes is a stack reconcile that re-applies
	// the Cluster and the Topic. Left running into the quiet window that churn
	// would restore the objects legitimately, and the scenario would report a
	// watch that does not exist. This is that hazard's whole treatment, in three
	// steps, because Ready alone is not enough — see waitQuiescent for why a wait
	// for Ready returns with reconciles already pending.
	//
	// First both apps converge.
	waitAppReady(t, ns, appName, appReadyTimeout)
	waitAppReady(t, ns, stackName+"--api", appReadyTimeout)

	// Then the stack's status catches up to the steady state that follows: with
	// its app Ready, the first child that cannot report is the CNPG Cluster, and
	// the stack says so. Waited for and not assumed, because the app going Ready
	// and the stack's status catching up are two writes by two controllers and the
	// second trails the first (owned_crs_test.go makes the same wait for the same
	// reason).
	waitForStackOffender(t, ns, stackName, cnpgClusterKind,
		stackName+"--"+stackDatabaseSuffix, convergenceTimeout)

	// And then all three parents whose reconciles re-apply these six objects have
	// to be quiet: the standalone ManagedApp, the PaymentStack, and the stack's
	// own child ManagedApp, whose writes wake the stack.
	waitQuiescent(t, ns, appName, &platformv1alpha1.ManagedApp{}, quiescenceTimeout)
	waitQuiescent(t, ns, stackName+"--api", &platformv1alpha1.ManagedApp{}, quiescenceTimeout)
	waitQuiescent(t, ns, stackName, &platformv1alpha1.PaymentStack{}, quiescenceTimeout)

	// Step 2: delete all six, as close together as six requests can be.
	for _, c := range cases {
		obj := unwatchedObject(c, ns, parents[c.parent])
		if err := k8sClient.Delete(t.Context(), obj); err != nil {
			t.Fatalf("delete %s %s/%s: %v", c.gvk.Kind, ns, obj.GetName(), err)
		}
	}

	// Step 3: the quiet window. Nothing touches the cluster while it runs, which
	// is the whole experiment — the operator is up, its caches are warm, and it
	// has every reason to notice except the one it does not have.
	//
	// A dead manager would make these assertions pass for the wrong reason, and
	// there is deliberately no liveness check here to catch that: the restoration
	// half below waits through waitFor, whose liveness check would fail the test
	// anyway, so a manager that died during the window cannot leave the run green.
	t.Logf("leaving the cluster alone for %s with all six objects deleted", quietWindow)
	time.Sleep(quietWindow)

	t.Run("StayDeletedWithNoReconcileOfTheParent", func(t *testing.T) {
		for _, c := range cases {
			t.Run(c.gvk.Kind, func(t *testing.T) {
				parent := parents[c.parent]
				name := c.name(parent)

				present, err := unwatchedObjectExists(t.Context(), c, ns, parent)
				if err != nil {
					t.Fatalf("read %s %s/%s back: %v", c.gvk.Kind, ns, name, err)
				}
				if present {
					t.Errorf("%s %s/%s came back within %s of being deleted, with nothing "+
						"reconciling its %s; ADR-0055 says this kind is unwatched and this "+
						"repository has no resync, so something restored it that this suite "+
						"does not know about",
						c.gvk.Kind, ns, name, quietWindow, c.parent)
				}
			})
		}
	})

	// Step 4: touch both parents. This is the "something unrelated" of the
	// contract — a `kubectl annotate`, a GitOps sync, an operator restart — and
	// it is the only thing standing between a deleted object and its return.
	touchParent(t, ns, appName, &platformv1alpha1.ManagedApp{})
	touchParent(t, ns, stackName, &platformv1alpha1.PaymentStack{})
	touched := time.Now()

	// Step 5: and all six are back. The budget is shared across the six waits for
	// the reason owned_objects_test.go subtracts its elapsed time: the claim is
	// that one reconcile pass restores everything the parent owns, so six full
	// budgets in sequence would be a much weaker claim than the one being made.
	t.Run("AreRestoredWhenTheParentIsReconciled", func(t *testing.T) {
		for _, c := range cases {
			t.Run(c.gvk.Kind, func(t *testing.T) {
				parent := parents[c.parent]
				waitFor(t, restorationTimeout-time.Since(touched),
					fmt.Sprintf("%s %s to be applied back after its %s was touched",
						c.gvk.Kind, c.name(parent), c.parent),
					func(ctx context.Context) (bool, error) {
						return unwatchedObjectExists(ctx, c, ns, parent)
					})
			})
		}
	})

	t.Logf("all six unwatched objects were restored within %s of the %s budget",
		time.Since(touched).Round(time.Second), restorationTimeout)
}

// unwatchedObject builds the client-side handle for one entry of the table: the
// GVK, the namespace and the name its builder in internal/controller composes.
//
// Unstructured for every kind, the dashboard ConfigMap included. The ConfigMap
// is a typed kind this package could name, but the six are one table and reading
// them through one code path is what keeps the table honest — a per-kind branch
// would be six chances for a name to be right in one place and wrong in another.
func unwatchedObject(k unwatchedKind, ns, parent string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(k.gvk)
	obj.SetNamespace(ns)
	obj.SetName(k.name(parent))
	return obj
}

// unwatchedObjectExists reports whether the object is in the cluster.
//
// NotFound is the answer "no" rather than an error, because both halves of this
// file ask this same question and only differ in the answer they want. Anything
// else *is* an error and stops a poll: a kind the cluster does not serve — the
// vendored CRD missing, say — would otherwise read as a permanent, silent "no"
// and turn the absence assertions green against a cluster where bosun could
// never have written anything in the first place.
func unwatchedObjectExists(ctx context.Context, k unwatchedKind, ns, parent string) (bool, error) {
	obj := unwatchedObject(k, ns, parent)
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}

// touchParent writes a fresh annotation onto a CR, waking the controller that
// watches it.
//
// A merge patch rather than a read-modify-write Update: a patch cannot lose a
// conflict against the operator's own writes, so this cannot fail for a reason
// that has nothing to do with what the scenario is testing. obj carries only the
// kind — client.Patch needs a typed object to route the request, and the body is
// the patch, not the object.
func touchParent(t *testing.T, ns, name string, obj client.Object) {
	t.Helper()

	obj.SetNamespace(ns)
	obj.SetName(name)

	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`,
		touchAnnotation, time.Now().UTC().Format(time.RFC3339Nano))
	if err := k8sClient.Patch(t.Context(), obj, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		t.Fatalf("touch %T %s/%s: %v", obj, ns, name, err)
	}
}
