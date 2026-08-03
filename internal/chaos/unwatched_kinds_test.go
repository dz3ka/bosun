//go:build chaos

// The conformance table for the four owned objects nothing watches (S6a–S6d),
// and for the two that used to be in it.
//
// PRD F11 asks for "random deletion of owned resources converges to Ready
// within 2 minutes". For the Deployment and the Service that is true, and
// owned_objects_test.go proves it. For these four it is false, and the falseness
// is a decision rather than a defect: ADR-0055 priced watching them — a
// cluster-wide ConfigMap informer, an unstructured informer per third-party
// kind, and a manager that refuses to boot where a CRD is absent — and rejected
// it. Nothing else fills the gap either: there is no periodic resync anywhere in
// this operator, and the one RequeueAfter it has (previewenvironment_controller.
// go) carries a TTL and never revisits child state. So a deleted ServiceMonitor
// stays deleted *indefinitely*, not merely for a while, until something
// unrelated reconciles its parent.
//
// # The two kinds that left the table
//
// The stack's CNPG Cluster and its Topics were entries five and six here until
// paymentstack_controller.go's SetupWithManager grew an Owns() for each: on a
// live demo the Cluster turned Ready half a minute after the last ManagedApp
// event and nothing re-triggered the stack, which sat at Ready=False/
// ChildNotReady for ever. Each watch is guarded by a RESTMapper capability probe
// and skipped where the CRD is not served, so what this file asserts about those
// two holds only where the vendored CRDs are installed before the manager starts
// — which hack/chaos-e2e.sh does, for both.
//
// This file makes both contracts executable, in three parts that only mean
// something together:
//
//   - deleted and left alone, the four stay gone (the watch really is absent);
//   - deleted in the same batch, the Cluster and the Topic are back before the
//     window is out, with neither parent touched (the watch really is there —
//     and the four above are not four objects an operator had merely stopped
//     writing, or a manager that died during the sleep);
//   - the parents are touched, and the four come back (the apply really is
//     unconditional, on every pass, so what is missing is the trigger and not
//     the convergence).
//
// The first part alone would pass against an operator that had never written
// these objects at all, which is why the other two are not optional.
//
// # One quiet window, not six
//
// All six deletes happen together and share a single ~10s window. That is
// faster than six windows, and for the negative half it is also the stronger
// control: all four of those objects hang off one ManagedApp, so a single leaked
// reconcile of it restores every one of them and fails four assertions at once,
// instead of hiding in whichever kind nothing happened to be watching.
//
// # Why the restored Cluster and Topic cannot rescue the four
//
// Their restoration *is* a stack reconcile inside the quiet window, which is the
// event the other four claim does not reach them — so the containment is argued
// here rather than assumed. It rests on ownership. Owns() maps an event to the
// object's controller owner reference and enqueues that one object, so a deleted
// Cluster or Topic wakes this namespace's PaymentStack and nothing else. A
// PaymentStack reconcile writes only children it composes from its own spec
// (ensureStackChildren: stack--api, stack--db, stack--payments) and reads only
// the ManagedApps whose controller reference carries its own UID (ADR-0028). The
// four negative objects hang off `observed`, a standalone ManagedApp the stack
// never names, does not own, and cannot list into a decision — and the ManagedApp
// controller's only wake-ups are For(ManagedApp) plus Owns(Deployment/Service)
// on that app, none of which a stack write produces. Even the loudest form of
// the chain, the stack re-applying its child ManagedApp and waking that app's
// controller, restores objects named stack--api*, which nothing here reads.
//
// # Why nothing here waits for the PaymentStack to be Ready
//
// It never will be. deriveStackConditions folds the CNPG Cluster and every Topic
// into stack readiness, and no CloudNativePG or Redpanda operator runs anywhere
// in this repository — the vendored CRDs make those objects creatable and
// nothing reconciles them, so they never acquire a status. Watching them changes
// nothing about that: an event about an object with no status is not a status. A
// PaymentStack here is permanently Ready=False/ChildNotReady. Every wait below is
// on a child object's existence, which is a fact about what bosun wrote.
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

	// The negative half: the four statically-nameable kinds from the harness's
	// table, every one of them a ManagedApp's.
	cases := unwatchedKinds
	if len(cases) != 4 {
		t.Fatalf("the unwatched-kind table has %d entries, want 4 (S6a–S6d)", len(cases))
	}

	// The positive half: the two children of the stack that SetupWithManager now
	// Owns(). They reuse unwatchedKind because every helper below needs the same
	// (gvk, name, parent) triple and nothing else; the type is named for the table
	// it was introduced for, not for a claim it carries. Both are built here
	// rather than in the harness's table for the reason the Topic always was: a
	// topic's name comes out of spec.messaging.topics, so no func(parent string)
	// string can produce it without knowing the spec, and a table entry that
	// guessed one would assert against an object nothing ever wrote.
	watched := []unwatchedKind{
		{
			gvk:    schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"},
			name:   func(parent string) string { return parent + "--" + stackDatabaseSuffix },
			parent: parentPaymentStack,
		},
		{
			gvk:    schema.GroupVersionKind{Group: "cluster.redpanda.com", Version: "v1alpha2", Kind: "Topic"},
			name:   func(parent string) string { return parent + "--" + chaosTopicName },
			parent: parentPaymentStack,
		},
	}

	// One batch for the steps both halves share — the precondition and the
	// deletes. Splitting those would put the two halves in different windows and
	// give up the control the file comment describes.
	all := append(append([]unwatchedKind{}, cases...), watched...)

	// Step 1: all six exist. A precondition and not a claim — the interesting
	// claims are what happens after they are deleted — but a hard one: an object
	// that was never written cannot be observed to stay away.
	for _, c := range all {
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
	// falsifies both halves at once: it would restore an unwatched object with no
	// watch involved, and it would restore a watched one for a reason that is not
	// the delete event the positive half attributes it to. This is that hazard's
	// whole treatment, in three steps, because Ready alone is not enough — see
	// waitQuiescent for why a wait for Ready returns with reconciles already
	// pending.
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

	// And then all three parents whose reconciles re-apply those six objects have
	// to be quiet: the standalone ManagedApp, the PaymentStack, and the stack's
	// own child ManagedApp, whose writes wake the stack.
	waitQuiescent(t, ns, appName, &platformv1alpha1.ManagedApp{}, quiescenceTimeout)
	waitQuiescent(t, ns, stackName+"--api", &platformv1alpha1.ManagedApp{}, quiescenceTimeout)
	waitQuiescent(t, ns, stackName, &platformv1alpha1.PaymentStack{}, quiescenceTimeout)

	// The identity each watched object has *before* the delete, which is what the
	// positive half compares against. unwatchedObjectExists answers presence and
	// nothing else, and presence alone cannot tell an object bosun applied back
	// from one whose delete never completed — an object held in graceful deletion
	// by a finalizer carries a deletionTimestamp and reads as present. Nothing
	// sets a finalizer on these two kinds in this cluster today (no CloudNativePG
	// or Redpanda operator runs here, per the file comment above), so this is
	// hardening rather than a fix: a UID is assigned per object and never reused,
	// so a restored object provably differs from the one that was deleted.
	deletedUIDs := make([]types.UID, len(watched))
	for i, c := range watched {
		obj := unwatchedObject(c, ns, parents[c.parent])
		if err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatalf("read %s %s/%s before deleting it: %v", c.gvk.Kind, ns, obj.GetName(), err)
		}
		deletedUIDs[i] = obj.GetUID()
	}

	// Step 2: delete all six, as close together as six requests can be.
	for _, c := range all {
		obj := unwatchedObject(c, ns, parents[c.parent])
		if err := k8sClient.Delete(t.Context(), obj); err != nil {
			t.Fatalf("delete %s %s/%s: %v", c.gvk.Kind, ns, obj.GetName(), err)
		}
	}

	// Step 3: the quiet window. Nothing touches the cluster while it runs, which
	// is the whole experiment — the operator is up, its caches are warm, and it
	// has every reason to notice except the one it does not have.
	//
	// A dead manager would make the negative assertions pass for the wrong reason,
	// and there is deliberately no liveness check here to catch that: a manager
	// that died during the window has restored no Cluster and no Topic either, so
	// the positive subtest fails on the same silence the negative one would have
	// read as success. The restoration half further down waits through waitFor and
	// would fail on liveness in turn.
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

	// The same window read the other way round: the two kinds the operator does
	// watch were deleted in the same batch and are expected *back*, with neither
	// parent touched and the four above still gone.
	//
	// Read once rather than polled, like the negative half and for the mirrored
	// reason: the claim is about the window, not about how long a poll would take.
	// A delete event enqueues the owner immediately and the pass that re-applies
	// is a handful of API writes, so anything that needs longer than ten seconds
	// here is not a watch arriving late.
	//
	// This is the only place a real API server sees these watches fire on a
	// *delete* — the envtest suite drives them with a status update, which reaches
	// the same handler by a different event.
	t.Run("WatchedStackChildrenComeBackWithinTheQuietWindow", func(t *testing.T) {
		for i, c := range watched {
			t.Run(c.gvk.Kind, func(t *testing.T) {
				parent := parents[c.parent]
				name := c.name(parent)

				// Read whole rather than through unwatchedObjectExists, because the
				// UID is half the claim: see deletedUIDs above.
				obj := unwatchedObject(c, ns, parent)
				err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(obj), obj)
				switch {
				case apierrors.IsNotFound(err):
					t.Errorf("%s %s/%s was still gone %s after it was deleted, with its %s "+
						"never touched; SetupWithManager Owns() this kind, so the delete event "+
						"should have enqueued the stack and the next pass re-applied it — either "+
						"the watch is not registered, or its capability probe skipped the kind "+
						"because hack/chaos-e2e.sh did not install the CRD before the manager",
						c.gvk.Kind, ns, name, quietWindow, c.parent)
				case err != nil:
					t.Fatalf("read %s %s/%s back: %v", c.gvk.Kind, ns, name, err)
				case obj.GetUID() == deletedUIDs[i]:
					t.Errorf("%s %s/%s is present %s after it was deleted but carries the UID "+
						"it had before (%s); a UID is never reused, so this is the object the "+
						"delete was issued against and not one bosun applied back — most likely "+
						"a finalizer is holding it in graceful deletion, which makes the watch "+
						"look like it fired when nothing was restored",
						c.gvk.Kind, ns, name, quietWindow, deletedUIDs[i])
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

	// Step 5: and all four are back. The budget is shared across the four waits for
	// the reason owned_objects_test.go subtracts its elapsed time: the claim is
	// that one reconcile pass restores everything the parent owns, so four full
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

	t.Logf("all four unwatched objects were restored within %s of the %s budget",
		time.Since(touched).Round(time.Second), restorationTimeout)
}

// unwatchedObject builds the client-side handle for one entry of the table: the
// GVK, the namespace and the name its builder in internal/controller composes.
//
// Unstructured for every kind, the dashboard ConfigMap included. The ConfigMap
// is a typed kind this package could name, but reading every entry of both
// tables through one code path is what keeps them honest — a per-kind branch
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
// NotFound is the answer "no" rather than an error, because every part of this
// file asks this same question and they differ only in the answer they want.
// Anything else *is* an error and stops a poll: a kind the cluster does not
// serve — the vendored CRD missing, say — would otherwise read as a permanent,
// silent "no" and turn the absence assertions green against a cluster where
// bosun could never have written anything in the first place.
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
