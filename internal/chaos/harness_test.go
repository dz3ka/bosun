//go:build chaos

// The vocabulary the scenarios are written in: what a scenario is allowed to
// wait for, what it may read back, and how it stages a competing writer.
//
// Two rules shape everything here. Nothing sleeps for a fixed duration — every
// assertion is a poll against a deadline, because the subject is an operator
// reacting to a watch event and a bare read would be racing it rather than
// testing it. And every wait goes through waitFor, because that is the one
// place the manager's liveness is checked (D4): the race detector aborts the
// manager on the first race, and a scenario that noticed only at its own
// timeout would report a stall rather than the race that caused it.
package chaos

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// Every budget this suite spends, in one place. A race-instrumented manager is
// slower than the one `make build` produces, and a kind node pulling an image
// is slower again, so these will drift upwards; the point of collecting them
// here is that the fix is raising one named constant rather than hunting
// literals through eight scenarios.
//
// pollInterval is much coarser than the envtest suite's 50ms
// (managedapp_envtest_test.go): every poll here is a request to a real API
// server over a container network, and the reconcile it is waiting on takes
// longer than the interval either way.
const (
	pollInterval = 500 * time.Millisecond

	// managerReadyTimeout covers process start, client-go's discovery and the
	// informer cache's first sync against a cluster that may be busy starting.
	managerReadyTimeout = 90 * time.Second

	// portReleaseTimeout bounds the wait for a killed manager's listeners to be
	// reclaimed by the kernel, which is a matter of milliseconds when it works
	// at all.
	portReleaseTimeout = 30 * time.Second

	// convergenceTimeout is the budget for the operator to react to a write and
	// for the cluster to reflect it — the ordinary case, where nothing has to be
	// pulled or scheduled.
	convergenceTimeout = 120 * time.Second

	// appReadyTimeout is longer because it contains the two things no operator
	// controls: the scheduler placing a pod and the kubelet pulling an image.
	appReadyTimeout = 180 * time.Second

	// childCRRecoveryTimeout is the budget for a deleted child *custom resource*
	// — a PaymentStack's ManagedApp, a PreviewEnvironment's PaymentStack — to be
	// reconciled back into place and for the cluster to catch up with what it
	// declares.
	//
	// It matches appReadyTimeout rather than convergenceTimeout because a child CR
	// carries children of its own: recreating it recreates a Deployment, which has
	// to be scheduled and pulled again before anything reports Ready, so this
	// budget contains a whole appReadyTimeout's worth of work plus the two
	// reconciles either side of it. Distinct from appReadyTimeout by name because
	// what it bounds is a recovery and not a first convergence, and the two will
	// not stay equal — the deletes below cascade through bosun's own finalizers,
	// which the first convergence never waits on.
	childCRRecoveryTimeout = 180 * time.Second

	// quietWindow is the one duration in this suite that is waited out rather
	// than polled, because the claim it serves is a negative one: an unwatched
	// object that was deleted is still gone. A negative has no event to poll for,
	// so the only honest form is "leave the cluster alone for long enough that a
	// reconcile would have happened by now, then look once".
	//
	// Ten seconds is several passes' worth of a controller that reacts to a watch
	// event in milliseconds — hack/preview-e2e.sh:431 sleeps exactly this long for
	// exactly this reason. It is short because it is not measuring patience: the
	// operator has no periodic resync at all (ADR-0055; the single RequeueAfter in
	// the repository is a TTL, previewenvironment_controller.go), so a restoration
	// during this window would not be a slow reconcile arriving late, it would be
	// a watch nobody thinks exists.
	//
	// The same window bounds one positive claim, over the two stack children that
	// *are* watched (unwatched_kinds_test.go): a delete event enqueues the owner
	// at once, so several passes' worth of budget is the same figure read the
	// other way round.
	quietWindow = 10 * time.Second

	// restorationTimeout is the budget for an unwatched object to be applied back
	// into place once something has provoked a reconcile of its parent. Shorter
	// than convergenceTimeout on purpose: nothing has to be scheduled, pulled or
	// rolled out, so this is one reconcile pass and four API writes.
	restorationTimeout = 30 * time.Second

	// quiescenceTimeout is the budget for a parent CR to stop being written to at
	// all — a later state than Ready, and the one waitQuiescent waits for. What it
	// has to contain is the tail of the self-wake chain a convergence ends with:
	// a few reconcile passes that each read the cluster and write nothing, which
	// is fast, plus the one write per pass that still changes something, which is
	// what makes the chain a chain. Generous against that, because overrunning it
	// fails a scenario that was about to be ready to start.
	quiescenceTimeout = 60 * time.Second

	// quiescentPolls is how many consecutive polls must read the same
	// resourceVersion before waitQuiescent calls a parent quiet. One would be
	// satisfied by the gap between two writes of a chain still in progress;
	// three means pollInterval*3 of a cluster nobody is writing to, against
	// controllers that react to their own previous write in milliseconds.
	quiescentPolls = 3
)

// workloadImage is what every ManagedApp in this suite runs. Three properties
// are load-bearing, and no other image this repository names has all three:
// managedapp_objects.go renders neither a readiness nor a liveness probe, so a
// container that merely stays up goes Ready; pause does exactly that and
// nothing else, so a pod is Ready as fast as the kubelet can start it; and
// registry.k8s.io serves it without a Docker Hub rate limit, which a suite that
// creates a fresh cluster per run would otherwise meet.
const workloadImage = "registry.k8s.io/pause:3.10"

// conditionReasonAvailable is restated here rather than imported for the reason
// the envtest suites restate it: the controller's constant is unexported, and
// what a client matches on is the string the API server stores, so asserting
// the constant would be asserting a variable name.
const (
	conditionReasonAvailable     = "Available"
	conditionReasonChildNotReady = "ChildNotReady"
)

// newScenarioNamespace gives each scenario a namespace of its own, named after
// the test so a `kubectl get ns` during a run says which scenario is in flight.
//
// One namespace per scenario rather than one for the suite, because several
// scenarios assert that an object is *absent* — that an unwatched kind was
// never reconciled back into place, say — and a neighbouring scenario's objects
// would falsify exactly that kind of claim. One cluster and one manager are
// still shared: the manager's cache is cluster-wide (cmd/main.go sets no
// DefaultNamespaces), so it needs no restart to see a new namespace.
func newScenarioNamespace(t *testing.T) string {
	t.Helper()

	name := scenarioNamespaceName(t.Name())
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := k8sClient.Create(t.Context(), ns); err != nil {
		t.Fatalf("create namespace %s: %v", name, err)
	}

	t.Cleanup(func() {
		// Best effort, and not waited on: the delete has to travel through every
		// finalizer bosun put in this namespace, and the cluster is destroyed
		// minutes later anyway. What it buys is that a scenario which left an
		// object behind cannot be seen by the next one. Deliberately not
		// t.Context(), which is already cancelled by the time cleanups run.
		if err := k8sClient.Delete(context.Background(), ns); err != nil && !apierrors.IsNotFound(err) {
			t.Logf("delete namespace %s: %v", name, err)
		}
	})

	return name
}

// scenarioNamespaceName turns a Go test name into a DNS-1123 label. Subtest
// names arrive with slashes in them and Go test names are camel-cased, neither
// of which a namespace name may contain.
func scenarioNamespaceName(testName string) string {
	var b strings.Builder
	b.WriteString("chaos-")
	for _, r := range strings.ToLower(testName) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}

	name := b.String()
	if len(name) > 63 {
		name = name[:63]
	}
	return strings.Trim(name, "-")
}

// waitFor polls cond until it holds, and fails the scenario if the deadline
// passes first — or, before that, if the manager died while it was waiting.
//
// The liveness check is folded in here rather than offered as an assertion a
// scenario calls, because every scenario already waits and none of them would
// have to remember this one. It is what makes GORACE=halt_on_error=1 useful:
// the detector aborts the manager, the very next poll sees it gone, and the
// scenario that provoked the race is the scenario that fails. hack/preview-
// e2e.sh's manager_is_ready pairs a readiness poll with a liveness check for
// the same reason at a smaller scale.
//
// cond returning an error stops the poll immediately: an error is a fact about
// the cluster that will not change by asking again. A condition that is merely
// not true yet — an object that does not exist, a status not written — returns
// (false, nil).
func waitFor(t *testing.T, timeout time.Duration, what string, cond func(context.Context) (bool, error)) {
	t.Helper()

	err := wait.PollUntilContextTimeout(t.Context(), pollInterval, timeout, true,
		func(ctx context.Context) (bool, error) {
			if err := managerHealth(); err != nil {
				return false, err
			}
			return cond(ctx)
		})

	switch {
	case err == nil:
		return
	case wait.Interrupted(err):
		t.Fatalf("timed out after %s waiting for %s", timeout, what)
	default:
		t.Fatalf("waiting for %s: %v", what, err)
	}
}

// waitAppReady waits for a ManagedApp to have actually converged, which on a
// real cluster means all three of: Ready=True, with the reason the controller
// gives when the Deployment's available replicas have caught up, and a status
// describing the generation the API server currently stores.
//
// The observedGeneration half is what makes this a claim about *this* spec.
// Without it a wait right after an update would be satisfied by the Ready=True
// the previous generation left behind, and the scenario would assert against a
// convergence that had not started yet.
func waitAppReady(t *testing.T, ns, name string, timeout time.Duration) {
	t.Helper()

	waitFor(t, timeout, fmt.Sprintf("ManagedApp %s/%s to become Ready", ns, name),
		func(ctx context.Context) (bool, error) {
			var app platformv1alpha1.ManagedApp
			if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &app); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}

			if app.Status.ObservedGeneration != app.Generation {
				return false, nil
			}
			ready := meta.FindStatusCondition(app.Status.Conditions, platformv1alpha1.ConditionReady)
			return ready != nil &&
				ready.Status == metav1.ConditionTrue &&
				ready.Reason == conditionReasonAvailable, nil
		})
}

// waitQuiescent waits until nothing is writing to a CR any more: its
// metadata.resourceVersion has to read the same across quiescentPolls
// consecutive polls before this returns.
//
// resourceVersion and not Ready, because the two answer different questions and
// only this one is about the operator being *finished*. Ready is status content,
// and the write that puts it there is itself an update event: both reconcilers
// register For() with no predicate (SetupWithManager), so the status write that
// a wait for Ready observes has already enqueued one more pass of the same
// controller, and PaymentStack Owns(ManagedApp) means a child app's last write
// enqueues the stack too. A wait for Ready therefore returns with reconciles
// pending by construction — each of which re-applies every object its parent
// owns. resourceVersion moves on any write from any writer, so holding still is
// the observable form of "nobody has anything left to do".
//
// This terminates because both controllers guard the status write on a computed
// change (managedapp_controller.go, paymentstack_controller.go): a pass that
// finds nothing to change writes nothing, wakes nobody, and the chain stops.
// With no periodic resync anywhere (ADR-0055) there is nothing else to bump it.
//
// obj carries the kind and is reused as the read buffer, the way touchParent
// takes one. Any read error stops the poll rather than counting as "not yet":
// every caller has already waited for this object to exist, so a NotFound here
// is a fact about the scenario and not a state it is passing through.
func waitQuiescent(t *testing.T, ns, name string, obj client.Object, timeout time.Duration) {
	t.Helper()

	var last string
	stable := 0

	waitFor(t, timeout, fmt.Sprintf("%T %s/%s to stop being written to", obj, ns, name),
		func(ctx context.Context) (bool, error) {
			if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj); err != nil {
				return false, err
			}

			if rv := obj.GetResourceVersion(); rv != last {
				last, stable = rv, 0
				return false, nil
			}
			stable++
			return stable >= quiescentPolls, nil
		})
}

// uidOf reads obj back from the API server, refreshing it in place, and returns
// its UID.
//
// The UID and not the name, because it is what the garbage collector resolves
// an owner reference by: a reference carrying the right name and a stale UID —
// a CR deleted and recreated under the same name, which is a thing several
// scenarios here do on purpose — points at nothing. An empty UID is a failure
// rather than a value to return, since every assertion built on one would then
// compare two empty strings and pass.
func uidOf(t *testing.T, obj client.Object) types.UID {
	t.Helper()

	if err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatalf("read %T %s/%s back: %v", obj, obj.GetNamespace(), obj.GetName(), err)
	}
	uid := obj.GetUID()
	if uid == "" {
		t.Fatalf("read no UID back from %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
	}
	return uid
}

// stackOffender returns the message a PaymentStack's Ready condition carries
// while some child of it has not converged, and the empty string when the stack
// is not blaming a child at all — it is Ready, or it failed for a reason of its
// own, or it has no status yet.
//
// The message and not the reason: ChildNotReady is deliberately one reason for
// every child kind (paymentstack_objects.go), and *which* child is blocking the
// stack is a question only the message answers. A scenario that killed the
// operator part-way through a stack's convergence uses this to say which part
// it stopped in.
func stackOffender(t *testing.T, ns, name string) string {
	t.Helper()

	var stack platformv1alpha1.PaymentStack
	if err := k8sClient.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: name}, &stack); err != nil {
		t.Fatalf("read PaymentStack %s/%s back: %v", ns, name, err)
	}

	ready := meta.FindStatusCondition(stack.Status.Conditions, platformv1alpha1.ConditionReady)
	if ready == nil || ready.Reason != conditionReasonChildNotReady {
		return ""
	}
	return ready.Message
}

// mutateAsForeignManager writes obj under somebody else's field manager,
// forcing ownership of every field it names.
//
// That is what a service-mesh injector, an Argo sync or a hand-run `kubectl
// apply --server-side` looks like to the API server, and it is the only way to
// produce the co-ownership bosun then has to resolve: an Apply-operation
// managedFields entry, which conflicts differently from the Update-operation
// entry a plain write leaves behind. It goes through the same
// ApplyConfigurationFromUnstructured call the controller uses, so the
// competing write is the same shape of request as the one it competes with.
func mutateAsForeignManager(t *testing.T, obj *unstructured.Unstructured, fieldManager string) {
	t.Helper()

	if err := k8sClient.Apply(t.Context(), client.ApplyConfigurationFromUnstructured(obj),
		client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
		t.Fatalf("apply %s %s/%s as field manager %q: %v",
			obj.GetKind(), obj.GetNamespace(), obj.GetName(), fieldManager, err)
	}
}

// parentKind says which CR an unwatched object hangs off, because that is what
// decides how a scenario provokes a reconcile of it: a ManagedApp's objects
// move when the ManagedApp does, a stack's when the PaymentStack does.
type parentKind string

const (
	parentManagedApp   parentKind = "ManagedApp"
	parentPaymentStack parentKind = "PaymentStack"
)

// unwatchedKind is an object a bosun controller writes but does not Owns()
// (ADR-0055). Nothing wakes the operator when one of these changes or
// disappears, so the cluster only catches up when something *else* triggers a
// reconcile of the parent — which is a claim about absence, and absence is what
// these scenarios assert.
//
// name is a function because the naming rules differ: three of the ManagedApp's
// objects take the CR's own name, the dashboard ConfigMap derives one, and a
// PaymentStack's children go through childName's doubled dash.
type unwatchedKind struct {
	gvk    schema.GroupVersionKind
	name   func(parent string) string
	parent parentKind
}

// The unwatched objects whose names follow from the parent's alone — all four
// of them a ManagedApp's, since a PaymentStack no longer has an unwatched child:
// SetupWithManager (paymentstack_controller.go) Owns() the CNPG Cluster and the
// Redpanda Topic behind a RESTMapper capability probe, so both wake the stack
// wherever their CRDs are served. unwatched_kinds_test.go carries the two of
// them and asserts the opposite claim about them.
//
// The GroupVersionKinds are restated rather than imported for the reason the
// event reasons are: internal/controller's are unexported, and what a scenario
// asks the API server for is a group, a version and a kind.
var unwatchedKinds = []unwatchedKind{
	{
		gvk:    schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"},
		name:   sameName,
		parent: parentManagedApp,
	},
	{
		gvk:    schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "PrometheusRule"},
		name:   sameName,
		parent: parentManagedApp,
	},
	{
		gvk:    schema.GroupVersionKind{Group: "opentelemetry.io", Version: "v1beta1", Kind: "OpenTelemetryCollector"},
		name:   sameName,
		parent: parentManagedApp,
	},
	{
		gvk:    schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
		name:   func(parent string) string { return parent + "-dashboard" },
		parent: parentManagedApp,
	},
}

// sameName is the naming rule of every owned object that takes its parent's
// name unchanged.
func sameName(parent string) string { return parent }
