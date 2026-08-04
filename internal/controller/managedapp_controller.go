package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// fieldManager is the name the API server records every field bosun applies
// under, in the owned object's metadata.managedFields. It is effectively
// immutable: renaming it strands the existing entries, and the fields they own
// stay owned by a manager that no longer applies anything — so the next apply
// under the new name conflicts with the old name's ghost on every field.
//
// It is passed per call site rather than baked into a wrapped client in
// cmd/main.go, for the same reason this reconciler has no Scheme field: the
// reconciler stays self-contained, and envtest keeps constructing it with a
// plain client. There is no default to fall back on either — the API server
// rejects an apply that names no field manager.
const fieldManager = "bosun-managedapp-controller"

// managedAppFinalizer is what makes a delete wait for bosun. The API server
// refuses to remove an object while any finalizer remains on it, so the CR sits
// in Terminating until tearDown takes this string off — which means the CR
// disappearing is itself the statement that bosun's cleanup completed.
//
// Owner references would eventually collect the same two objects without it,
// but only eventually and only invisibly: the garbage collector runs on its own
// schedule, reports nothing, and there is no moment at which an operator can say
// the app is gone. It is also the seam every later ordered teardown hangs off.
//
// The domain prefix is required, not decorative: the API server validates a
// finalizer as a qualified name, and an unqualified one is rejected outright.
// Renaming it later strands the old string on every existing CR, where nothing
// will ever remove it — treat it as immutable, exactly like fieldManager.
const managedAppFinalizer = "platform.bosun.dev/managedapp-teardown"

// reasonCreated is an event reason only: no condition ever carries it, because
// "was created once" is history, and a condition reports current state. Two of
// the other three event reasons are the condition reasons in
// managedapp_objects.go — Available and ReconcileFailed say the same thing in
// both vocabularies.
//
// ReconcileFailed is also emitted on the two exits that write no status at all,
// and therefore no condition: the deleting exit and the one where the finalizer
// cannot be stored. That is not a contradiction of the pairing above but the
// point of it — the event is the same statement in the vocabulary that still
// works when there is no object left to carry a condition. It stays one reason
// rather than a teardown-specific second one, because the message already names
// the write that failed, and splitting it would split an operator's
// `--field-selector reason=` with no condition counterpart to justify the split.
const reasonCreated = "Created"

// reasonDeleted is reasonCreated's bookend, and the only record of a teardown
// that outlives the CR: the log line goes to the manager's stderr, but the event
// is an object in the namespace that an operator can still find afterwards.
//
// Emitting it does not contradict the refusal to emit an Updated event further
// down. That refusal rests on unboundedness — drift correction can fight another
// writer forever, so an event per round is a stream with no end. Teardown fires
// at most once per owned object in a CR's whole lifetime.
//
// The unboundedness rule carves out failure paths generally, which is why the
// Warning this controller emits for a rejected write is not held to it. An event
// on a *success* path is unbounded because a successful pass resets the rate
// limiter, so it repeats at whatever cadence the foreign writer sets. A failing
// pass returns an error, so it repeats at the workqueue's exponential backoff
// instead — controller-runtime's default limiter settles at roughly one attempt
// every sixteen minutes — and client-go's EventCorrelator collapses the repeats
// into a single Event object with a rising count, which `kubectl describe` shows
// as one line. Read the rule as "success-path events must be bounded by
// something other than the workqueue", not as "at most twice per CR".
const reasonDeleted = "Deleted"

// ManagedAppReconciler converges a ManagedApp into the Deployment and Service
// that run it.
//
// There is no Scheme field: client.Client already exposes Scheme(), and a
// second copy could only ever disagree with the one the client actually encodes
// and decodes with. This is a deliberate departure from kubebuilder's scaffold.
//
// RBAC markers are absent for the same reason config/rbac is (ADR-0001): M1
// runs the manager out-of-cluster under the developer's own kubeconfig, so
// nothing reads a Role, and controller-gen is not invoked with `rbac:roleName`.
// The markers arrive with the manifests that consume them.
type ManagedAppReconciler struct {
	client.Client

	// Recorder publishes the three events this controller emits. It is required:
	// a nil recorder panics on the first state change rather than silently
	// dropping the operator's only user-facing narration.
	//
	// It is the events.k8s.io recorder, not the deprecated record.EventRecorder:
	// the manager's own recorder provider drives both broadcasters off one lazy
	// recorder, so this side of the migration costs no start-up wiring. The
	// interface has a single method — Eventf, with an action and a related object
	// — which is why every site below passes a format string even when the note
	// is already formatted, and nil for the related object (a child named there
	// would add a field to the stream ADR-0017 pins).
	Recorder events.EventRecorder
}

// Reconcile drives one ManagedApp towards its desired state and records what it
// observed — or, once the object is being deleted, tears down what bosun owns
// and lets it go.
//
// There are two exits, and which one runs is decided before anything else
// happens. The converging exit makes exactly one status write, so the object's
// status can never be half-applied. The deleting exit makes none at all, on
// purpose: a status written to an object the API server is about to remove is a
// write no reader will ever see, and it would race the removal for nothing.
//
// Three write idioms meet here as a result. Owned objects are server-side
// applied; the CR's status is a Status().Update; the finalizer is a plain Update
// — the only write bosun ever makes to a ManagedApp's own metadata, and the only
// one that can move the CR's resourceVersion outside a status change.
//
// It never asks for a timed requeue: the Owns() watches below fire when an owned
// object's status changes, which is the same signal a poll would be waiting for,
// without the traffic.
func (r *ManagedAppReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var app platformv1alpha1.ManagedApp
	if err := r.Get(ctx, req.NamespacedName, &app); err != nil {
		// A ManagedApp the API server no longer holds needs nothing, because
		// teardown has already run: the finalizer below is what let it reach this
		// state, so by the time a Get returns NotFound the Deployment and the
		// Service are gone and bosun said so. The owner references on both objects
		// still make the API server's garbage collector remove them, which is the
		// backstop if the finalizer is ever stripped by hand — but they are no
		// longer the mechanism this controller relies on.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Order is load-bearing. Teardown has to be tested before anything converges,
	// or a CR that is already Terminating gets its Deployment and Service applied
	// straight back — the API server would accept both, and the objects would
	// outlive the pass that was supposed to remove them.
	if !app.DeletionTimestamp.IsZero() {
		err := r.tearDown(ctx, &app)
		if err != nil {
			// The one funnel for every error tearDown can return, the
			// finalizer-removal failure included, so a wedged teardown emits exactly
			// one event per pass. The deleting exit writes no status and therefore no
			// condition, which makes this event the only thing an operator holding
			// kubectl can read: the CR sits in Terminating with nothing on it saying
			// why, and the manager's stderr is not theirs to read.
			//
			// Newlines are flattened because tearDown's error can be an errors.Join
			// of both child deletes, and Error() joins with "\n" — which breaks the
			// Events table in `kubectl describe`, in precisely the two-children-
			// rejected case this event exists to report.
			//
			// And truncated, because a joined error is also how a note outgrows the
			// API server's limit — a limit enforced by rejecting the event once, on
			// the broadcaster's goroutine, with no retry and no error this
			// reconciler or any test can see. The full error is still what this
			// pass returns and logs.
			r.Recorder.Eventf(&app, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionTearingDown,
				"%s", truncateEventNote(strings.ReplaceAll(err.Error(), "\n", "; ")))
		}
		return ctrl.Result{}, err
	}
	// A CR that was deleted between the Get above and the finalizer write is gone
	// for good — with no finalizer on it yet, the API server removed it outright —
	// so there is nothing left to hold and nothing to report. The early return is
	// the load-bearing half: swallowing the error inside ensureFinalizer would let
	// this pass fall through and apply a Deployment and a Service owned by a UID
	// that no longer exists, which nothing but a hand deletion would ever collect.
	if err := r.ensureFinalizer(ctx, &app); err != nil {
		// Every other rejection is a pass that converged nothing and will be retried,
		// which is the same fact the deletion branch above announces — and it is
		// announced here for the same reason: this exit returns before the status
		// block, so no condition is written either. A vanished CR stays silent, since
		// it is not a failure to report.
		err = client.IgnoreNotFound(err)
		if err != nil {
			// Never an errors.Join, so no flattening: ensureFinalizer makes one write
			// and returns one wrapped error or nothing, so its Error() is a single
			// line already.
			r.Recorder.Eventf(&app, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionConverging,
				"%s", err.Error())
		}
		return ctrl.Result{}, err
	}

	dep, ensureErr := r.ensureOwnedObjects(ctx, &app)
	if ensureErr != nil {
		// Flattened and truncated for the same reasons tearDown's funnel above is:
		// this error can be an errors.Join over the four observability applies, so
		// Error() joins with "\n", which breaks the Events table in `kubectl
		// describe` — in precisely the several-objects-rejected case this event
		// exists to report — and six joined apply conflicts run well past the note
		// limit the API server enforces by dropping the event. ensureErr itself is
		// returned whole.
		r.Recorder.Eventf(&app, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionConverging,
			"%s", truncateEventNote(strings.ReplaceAll(ensureErr.Error(), "\n", "; ")))
	}

	// ObservedGeneration and the conditions move together, so a reader never
	// sees conditions attributed to a generation the status does not name.
	statusChanged := app.Status.ObservedGeneration != app.Generation
	app.Status.ObservedGeneration = app.Generation

	// meta.SetStatusCondition reports whether it changed anything; trusting it
	// beats diffing by hand, because it also owns LastTransitionTime and only
	// advances that when the status genuinely flips.
	var ready metav1.Condition
	var readyChanged bool
	for _, condition := range deriveConditions(&app, dep, ensureErr) {
		changed := meta.SetStatusCondition(&app.Status.Conditions, condition)
		statusChanged = statusChanged || changed
		if condition.Type == platformv1alpha1.ConditionReady {
			ready, readyChanged = condition, changed
		}
	}

	// Skipping the write when nothing changed is a correctness guard, not an
	// optimisation. A Status().Update whose object is byte-identical to the
	// stored one is collapsed by the API server, so it does not bump the
	// resourceVersion and wakes nobody — but any that does land bumps it, which
	// wakes this controller's own watch, which reconciles again. The guard is
	// what keeps that off the table for a status a mutating webhook or a stale
	// cache read could make differ, and it saves a request per pass regardless.
	var statusErr error
	if statusChanged {
		if err := r.Status().Update(ctx, &app); err != nil {
			statusErr = fmt.Errorf("update status of ManagedApp %s: %w", req.NamespacedName, err)
		} else {
			log.Info("ManagedApp status updated",
				"observedGeneration", app.Status.ObservedGeneration,
				"ready", ready.Status,
				"reason", ready.Reason)

			// Announced only after the API server has stored it, so the event
			// cannot claim an availability no reader can go and verify.
			if readyChanged && ready.Status == metav1.ConditionTrue {
				r.Recorder.Eventf(&app, nil, corev1.EventTypeNormal, reasonAvailable, actionConverging,
					"%s", ready.Message)
			}
		}
	}

	// Returning the error is the entire retry policy: controller-runtime's rate
	// limiter requeues with exponential backoff and counts the failure in
	// controller_runtime_reconcile_errors_total. errors.Join because both halves
	// can fail in one pass, and dropping either would hide it from the metric
	// and from the logs controller-runtime writes for a returned error.
	return ctrl.Result{}, errors.Join(ensureErr, statusErr)
}

// ensureFinalizer puts managedAppFinalizer on the ManagedApp if it is not there
// already, so that a later delete waits for tearDown instead of racing it.
//
// The ContainsFinalizer guard is a correctness guard, not an optimisation, for
// the same reason the status write further down is conditional — though not
// quite the obvious one. An unguarded Update sending back a byte-identical
// object is collapsed by the API server: no etcd write, the same resourceVersion
// returned, no watch event. What the guard buys is one fewer write request per
// pass for every ManagedApp in the cluster, forever, plus immunity to the cases
// where the write *does* land — a mutating webhook rewriting some other field,
// or a stale cache read — because those bump the resourceVersion, which wakes
// the For() watch, which reconciles again. In the steady state this function
// reads one in-memory slice and writes nothing. See ADR-0018.
//
// The write is a plain Update rather than an apply because metadata.finalizers
// is a list of strings with no merge key: server-side apply would have bosun
// claim the whole list, and a second controller's finalizer would then be
// something bosun's next apply removes. Update against the object the cache just
// handed us keeps the list additive, and a stale resourceVersion is a conflict
// the rate limiter retries rather than a finalizer silently dropped.
func (r *ManagedAppReconciler) ensureFinalizer(ctx context.Context, app *platformv1alpha1.ManagedApp) error {
	if controllerutil.ContainsFinalizer(app, managedAppFinalizer) {
		return nil
	}

	controllerutil.AddFinalizer(app, managedAppFinalizer)
	if err := r.Update(ctx, app); err != nil {
		return fmt.Errorf("add finalizer to ManagedApp %s: %w", client.ObjectKeyFromObject(app), err)
	}
	return nil
}

// tearDown removes every object bosun owns for this ManagedApp, then takes
// bosun's finalizer off so the API server can finish deleting the CR.
//
// One pass, with nothing to wait for. No owned kind carries a finalizer of
// its own and bosun never requests foreground propagation, so an accepted DELETE
// means the object is already out of etcd — there is no interval to poll
// through. A two-pass "delete, then wait until they are gone" protocol was
// rejected for exactly that reason: with no RequeueAfter anywhere in this
// controller, the only thing that could wake the second pass is the owned
// object's own Delete watch event, and a single missed event would wedge the CR
// in Terminating behind a finalizer nothing would ever remove again.
//
// NotFound is success, and that is what makes this safe to run twice: a pass
// that deleted both objects and then failed to update the CR leaves the next
// pass — or the next process, after a restart — with nothing to delete and a
// finalizer still to remove, which is precisely the path below.
func (r *ManagedAppReconciler) tearDown(ctx context.Context, app *platformv1alpha1.ManagedApp) error {
	log := logf.FromContext(ctx)
	key := client.ObjectKeyFromObject(app)

	// Every owned object but the dashboard ConfigMap takes the CR's own name and
	// namespace (see ensureOwnedObjects), so a stub carrying nothing but the
	// ObjectMeta is a complete DELETE request. Reading them first would only tell
	// us whether the request is a no-op, which is what NotFound already says.
	objectMeta := metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}

	deleteOwned := func(kind string, obj client.Object) error {
		err := r.Delete(ctx, obj)

		// A kind this cluster does not serve is success, exactly as NotFound is.
		// Three of the six objects below are CRD-backed (ADR-0022), and on a
		// cluster with neither prometheus-operator nor the OpenTelemetry Operator
		// installed — `make dev-install` and hack/preview-e2e.sh both install
		// bosun's three CRDs and nothing else — their DELETE comes back as a
		// *meta.NoKindMatchError. That is not an APIStatus, so apierrors.IsNotFound
		// says nothing about it, and treating it as a real error would return
		// before RemoveFinalizer below and wedge every ManagedApp in Terminating
		// for ever — cascading into the PaymentStack and PreviewEnvironment that
		// wait on it. A kind the API server does not serve cannot be holding an
		// object, which is the same statement NotFound makes. Precedent and
		// wording: paymentstack_controller.go's phase two (ADR-0026).
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete %s %s: %w", kind, key, err)
		}

		// Narrated only on the pass that actually removed something, so a repeat
		// pass stays as quiet as a converged reconcile does.
		log.Info("Owned object deleted", "kind", kind, "name", app.Name)
		r.Recorder.Eventf(app, nil, corev1.EventTypeNormal, reasonDeleted, actionTearingDown,
			"Deleted %s %s", kind, app.Name)
		return nil
	}

	// The three CRD-backed objects have no Go type in this module (ADR-0022), so
	// their stubs carry the GroupVersionKind explicitly — that plus the namespace
	// and the name is a complete DELETE request, the shape
	// paymentstack_controller.go's phase two already uses.
	ownedStub := func(gvk schema.GroupVersionKind) *unstructured.Unstructured {
		stub := &unstructured.Unstructured{}
		stub.SetGroupVersionKind(gvk)
		stub.SetNamespace(app.Namespace)
		stub.SetName(app.Name)
		return stub
	}

	// errors.Join over every call rather than returning on the first failure: all
	// six arguments are evaluated before the join, so a Deployment that will not
	// delete cannot stop the Service from being tried, nor hide its error.
	if err := errors.Join(
		deleteOwned("Deployment", &appsv1.Deployment{ObjectMeta: objectMeta}),
		deleteOwned("Service", &corev1.Service{ObjectMeta: objectMeta}),
		deleteOwned(serviceMonitorGVK.Kind, ownedStub(serviceMonitorGVK)),
		deleteOwned(prometheusRuleGVK.Kind, ownedStub(prometheusRuleGVK)),
		deleteOwned(otelCollectorGVK.Kind, ownedStub(otelCollectorGVK)),
		// The one owned object that does not take the CR's own name, hence its own
		// ObjectMeta: see dashboardConfigMapSuffix.
		deleteOwned("ConfigMap", &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      dashboardConfigMapName(app),
			Namespace: app.Namespace,
		}}),
	); err != nil {
		// The finalizer stays on, which is the whole point of having one: the CR
		// remains visible in Terminating and the rate limiter requeues. Removing
		// it here would let the CR vanish while an object bosun promised to remove
		// is still running, leaving only the garbage collector — asynchronous and
		// silent — to finish the job the finalizer exists to make observable.
		return err
	}

	controllerutil.RemoveFinalizer(app, managedAppFinalizer)
	if err := r.Update(ctx, app); err != nil {
		// NotFound is success here, for the same reason it is on the deletes above.
		// The API server only drops a deleting object once its *last* finalizer is
		// off, so a CR that is no longer there is proof bosun's finalizer is already
		// gone — removed by an earlier pass whose cache this one lagged behind. The
		// two deletes in this very pass returned success-or-NotFound, so nothing is
		// owed, and an error would be counted against a teardown that completed.
		//
		// Classified on the raw error, before any wrapping, and returned before the
		// log line: this pass changed nothing, and only the pass that changes
		// something narrates.
		if apierrors.IsNotFound(err) {
			return nil
		}

		// Every other rejection stays an error, Conflict included. A 409 says the CR
		// is still in etcd, so the next pass re-reads it and converges from whatever
		// it finds — with a fresh resourceVersion, or with the finalizer already off
		// and a foreign one still holding the CR, in which case RemoveFinalizer is a
		// no-op and the write is harmless.
		return fmt.Errorf("remove finalizer from ManagedApp %s: %w", key, err)
	}

	log.Info("ManagedApp teardown complete")
	return nil
}

// ensureOwnedObjects converges the six objects a ManagedApp owns — the
// Deployment and the Service that run it, plus the ServiceMonitor,
// PrometheusRule, dashboard ConfigMap and OpenTelemetryCollector that observe it
// — and returns the live Deployment so the caller derives status from what the
// API server recorded rather than from what was requested.
//
// The four observability objects carry no status conditions of their own, so
// nothing about them is aggregated into the CR's status: they either applied or
// they joined the returned error, which the existing Ready=False /
// ReconcileFailed pair already reports.
//
// Every object is applied on every single pass, unconditionally. That is not a
// missing optimisation: a server-side apply whose fields already match is a
// PATCH the API server resolves to a no-op, leaving the resourceVersion where it
// was and waking nobody's watch. Reading first and diffing by hand would be
// re-implementing CreateOrUpdate on top of the mechanism that replaced it, and
// would get the diff subtly wrong — the API server owns that comparison,
// field-manager entry by field-manager entry.
//
// The Service's port list is the one exception, and it is diffed here precisely
// because the API server's comparison cannot reach it: see pruneServicePorts.
// That diff stays conditional so the steady state keeps writing nothing at all.
//
// ForceOwnership on both applies, always. It is how M1's objects are adopted:
// CreateOrUpdate left an `Update` manager entry owning exactly the fields bosun
// asserts, and an apply that touches them 409s without it. It is also the right
// steady-state policy, because reasserting a field bosun claims *is* the drift
// correction this controller exists to perform.
//
// The returned Deployment is nil only when the Deployment itself could not be
// written, which is exactly deriveConditions' precondition. A Service failure
// still returns the live Deployment alongside the error: that Deployment really
// is in the cluster, and reporting nil would be a lie told to a caller that may
// one day look at it.
func (r *ManagedAppReconciler) ensureOwnedObjects(
	ctx context.Context,
	app *platformv1alpha1.ManagedApp,
) (*appsv1.Deployment, error) {
	log := logf.FromContext(ctx)

	// Every object but the dashboard ConfigMap takes the CR's name and namespace:
	// one ManagedApp owns exactly one of each kind, so a derived name would only
	// add a mapping to maintain and a collision to explain. The ConfigMap is the
	// exception, and dashboardConfigMapSuffix says why.
	key := client.ObjectKey{Name: app.Name, Namespace: app.Namespace}

	depAC := desiredDeployment(app)
	depBefore, depBeforeKnown := r.cachedResourceVersion(ctx, key, &appsv1.Deployment{})
	if err := r.Apply(ctx, depAC, client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("ensure Deployment %s/%s: %w", app.Namespace, app.Name, err)
	}

	// depAC, *after* the apply: the typed client unmarshals the API server's whole
	// response — resourceVersion, generation and status included — back into the
	// configuration it was handed. Converting a freshly built one instead would
	// hand deriveConditions an all-zero status and it would report a healthy app
	// as unavailable, silently.
	dep, err := deploymentFromApplyResult(depAC)
	if err != nil {
		return nil, fmt.Errorf("ensure Deployment %s/%s: %w", app.Namespace, app.Name, err)
	}
	r.recordOwnedObjectChange(ctx, app, "Deployment", key.Name, depBefore, depBeforeKnown, dep.ResourceVersion)

	svcAC := desiredService(app)
	liveSvc := &corev1.Service{}
	svcBefore, svcBeforeKnown := r.cachedResourceVersion(ctx, key, liveSvc)

	// A non-empty resourceVersion is the "the Service is already there" test, and
	// deliberately not svcBeforeKnown: that bool says the answer is trustworthy,
	// not that an object was found, and a Get that failed and one that found
	// nothing both leave liveSvc the zero Service — which servicePortsNeedPrune
	// must not be handed. Nothing to prune in either case anyway: on the create
	// path the apply below writes the port list from scratch, and an unreadable
	// cache is no evidence of foreign ports to displace.
	//
	// svcBefore is captured *before* the prune on purpose. The prune moves the
	// resourceVersion, so reading it afterwards would make the pair around the
	// apply compare two of our own writes, and a reconcile that only pruned would
	// narrate two changes where the operator made one.
	if svcBefore != "" && servicePortsNeedPrune(liveSvc, app) {
		if err := r.pruneServicePorts(ctx, liveSvc, app); err != nil {
			return dep, fmt.Errorf("prune Service ports %s/%s: %w", app.Namespace, app.Name, err)
		}
	}

	if err := r.Apply(ctx, svcAC, client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
		return dep, fmt.Errorf("ensure Service %s/%s: %w", app.Namespace, app.Name, err)
	}
	// Read straight off the applied configuration rather than round-tripping it
	// into a typed Service: nothing downstream reads the Service, so the
	// resourceVersion is the only part of the response that matters here. Every
	// field of an apply configuration is a pointer, hence the check — the cost of
	// getting it wrong is a stray log line, not a panic in the manager.
	svcAfter := ""
	if svcAC.ResourceVersion != nil {
		svcAfter = *svcAC.ResourceVersion
	}
	r.recordOwnedObjectChange(ctx, app, "Service", key.Name, svcBefore, svcBeforeKnown, svcAfter)

	// The four observability objects, from here down. Their errors are joined
	// rather than returned one by one, on ensureStackChildren's reasoning: a
	// ServiceMonitor the API server rejects must not hide a PrometheusRule it
	// rejected too, and the objects that did apply are still applied. The
	// Deployment and the Service keep their early returns above, because a
	// Deployment that could not be written is deriveConditions' one precondition
	// and there is nothing to observe about an app that is not running.
	var errs []error

	// applyUnstructured converges one of the three CRD-backed objects. Unlike the
	// two applies above it reads nothing first, and so announces nothing: a
	// creation is narrated by comparing the resourceVersion before the apply with
	// the one after, and here there is no before to compare.
	//
	// That silence is the design, not an omission. An unstructured Get is never
	// served from the manager's cache — controller-runtime builds the manager's
	// client with CacheOptions{Unstructured: false} — so a pre-read here would be
	// three live API GETs on every reconcile of every ManagedApp, forever, bought
	// for a log line and one event per object. recordOwnedObjectChange below
	// declines that same cost for a stronger payoff (exactly narrating the two
	// objects whose informers already exist), and these three are not watched at
	// all. So they take the shape paymentstack_controller.go's applyChild already
	// uses for unstructured children: applied unannounced, and narrated on delete
	// only — a DELETE needs no pre-read to know it removed something.
	applyUnstructured := func(obj *unstructured.Unstructured) error {
		kind, name := obj.GetKind(), obj.GetName()

		if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj),
			client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
			// A kind this cluster does not serve is not a failure to converge, for
			// the reason tearDown's deleteOwned gives at length: bosun installs
			// neither prometheus-operator nor the OpenTelemetry Operator, and
			// without this branch every ManagedApp on such a cluster would sit
			// Ready=False for ever over an object nobody asked the cluster to
			// support. Logged rather than silent, because "your alerts are not
			// being collected" is something an operator has to be able to find out
			// — and at Info on every pass rather than once, since this controller
			// keeps no state between passes and the fix (install the operator) is
			// observable from the line stopping.
			if meta.IsNoMatchError(err) {
				log.Info("Owned object skipped: its CRD is not installed on this cluster",
					"kind", kind, "name", name)
				return nil
			}
			return fmt.Errorf("ensure %s %s/%s: %w", kind, app.Namespace, name, err)
		}

		return nil
	}

	errs = append(errs,
		applyUnstructured(desiredServiceMonitor(app)),
		applyUnstructured(desiredPrometheusRule(app)),
		applyUnstructured(desiredOTelCollector(app)))

	// The dashboard ConfigMap is core v1, so it takes the typed apply path
	// (ADR-0013) like the Service, and gets no missing-CRD tolerance: its kind is
	// served by every cluster that serves a ManagedApp at all, so a NoMatch here
	// would be a fact about the cluster nobody should tolerate. It is also the
	// one owned object whose build can fail before any request is made — the
	// embedded dashboard is patched, not copied — and that failure is joined like
	// any other rather than aborting the pass.
	//
	// It gets no pre-read either, and for a second reason on top of
	// applyUnstructured's. ConfigMap is a typed kind nothing here Owns(), so a
	// cache Get would not merely miss a cache — it would lazily *build* one,
	// starting a LIST and WATCH over every ConfigMap in the cluster, and holding
	// them all decoded in memory, to answer a question about one. Owns() on the
	// kind is not the fix: it is the same cluster-wide watch plus a trigger.
	// A label-selected ByObject cache would be, at the price of a manager-global
	// read restriction that is invisible at every call site — and unreachable
	// from a suite that drives this reconciler with an uncached client, so the
	// restriction would be a production-only behaviour no test could pin.
	cmAC, err := desiredDashboardConfigMap(app)
	if err != nil {
		errs = append(errs, err)
	} else {
		cmKey := client.ObjectKey{Name: dashboardConfigMapName(app), Namespace: app.Namespace}
		if err := r.Apply(ctx, cmAC, client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
			errs = append(errs, fmt.Errorf("ensure ConfigMap %s/%s: %w", app.Namespace, cmKey.Name, err))
		}
	}

	return dep, errors.Join(errs...)
}

// pruneServicePorts replaces the live Service's whole port list with the single
// port bosun publishes, as a strategic-merge patch issued immediately before the
// apply. servicePortsNeedPrune explains why server-side apply cannot do this
// itself, and servicePortsPrunePatch what the body says.
//
// Conditional at the call site, and that is a design constraint rather than an
// optimisation. An unconditional prune would cost two extra PATCH round trips
// per reconcile forever, and it would stake this controller's proven
// steady-state "mutates nothing" property on an unverified assumption: that a
// strategic merge which changes no field also leaves managedFields alone. If it
// did not, the resourceVersion would move, the Owns() watch would fire, and the
// reconciler would spend its life reconciling its own writes.
//
// The patch goes out under bosun's own field manager, which leaves a *second*
// managedFields entry behind: structured-merge-diff keys managers by name and
// operation, so this Update-operation entry is a different owner from the
// Apply-operation one, and bosun's own next apply treats it as a foreign one.
// ForceOwnership resolves that in the same pass, and the entry is then permanent
// — emptied of the fields the apply took back, but never unregistered by us.
// Accepted deliberately: patching under a distinct manager name would avoid the
// duplicate, at the price of a second cluster-global, effectively immutable
// identity (see fieldManager) bought for tidiness alone.
//
// The exclusive claim covers the *Service* port list and nothing else. A
// container port changed by another manager is not corrected — both entries
// persist — because the symmetry with Services is false. ServicePort.Name is
// optional only while a Service has exactly one port, so a second port wedges
// every later reconcile on "spec.ports[N].name: Required value"; ContainerPort's
// name is unconditionally optional, so a stray container port leaves a valid
// Deployment that keeps reconciling green, and nothing resolves through it —
// bosun targets the port by number (intstr.FromInt32), never by name. Re-open
// the question for the first consumer that resolves a container port: a named
// targetPort, a probe or a metrics scraper addressing a port by name, or an HPA
// reading one.
func (r *ManagedAppReconciler) pruneServicePorts(
	ctx context.Context,
	svc *corev1.Service,
	app *platformv1alpha1.ManagedApp,
) error {
	body, err := servicePortsPrunePatch(app)
	if err != nil {
		return err
	}

	// A RawPatch rather than client.StrategicMergeFrom over a modified copy: the
	// `$patch: replace` directive is a JSON key with no field on corev1.Service to
	// hold it, so a patch computed from typed objects cannot express it at all.
	return r.Patch(ctx, svc, client.RawPatch(types.StrategicMergePatchType, body), client.FieldOwner(fieldManager))
}

// cachedResourceVersion reports the resourceVersion the manager's cache holds
// for key, and whether that answer is knowledge. It is an in-memory informer
// lookup, not an API call: the reconciler's client reads through the cache the
// Owns() watches already populate.
//
// Which is the invariant every caller has to hold: call this only for a kind
// SetupWithManager Owns(). "Cached" is a property of those kinds and of no
// others — the name is a claim about the caller, not a promise the client can
// keep. For an unstructured object the client falls straight through to a live
// API GET, since the manager's client is built with
// CacheOptions{Unstructured: false}; for any other typed kind it silently starts
// a new informer, LISTing and WATCHing that kind cluster-wide for as long as the
// process runs. Both costs are paid on every reconcile, and neither is visible
// at the call site.
//
// The bool is false on a non-NotFound Get error and on nothing else. NotFound
// returns ("", true) — "successfully determined that it is not there" is the
// ordinary create path, and it is knowledge rather than ignorance. The
// distinction has to survive the return, because "" alone cannot carry it: an
// empty string is exactly what a brand-new object reads as, so a caller handed
// one for an unreadable cache would narrate a creation that never happened, on
// every pass, for as long as the failure lasted.
//
// The error itself is still dropped, and that part is deliberate: the value
// feeds nothing but the decision to log, so an unreadable cache costs a log
// line, never a write and never a returned error that would requeue a reconcile
// which in fact converged.
func (r *ManagedAppReconciler) cachedResourceVersion(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
) (string, bool) {
	if err := r.Get(ctx, key, obj); err != nil {
		return "", apierrors.IsNotFound(err)
	}
	return obj.GetResourceVersion(), true
}

// recordOwnedObjectChange narrates a write that actually happened, and stays
// silent otherwise. A steady-state reconcile must log nothing at all, so that
// log volume is proportional to change rather than to watch traffic — an
// operator's only way to tell a healthy controller from one trading writes with
// another field manager is that the healthy one is quiet.
//
// It narrates the two watched objects and nothing else. The four observability
// objects are silent on create, by the same accounting the deferred-fix note
// below applies to the duplicate log line: their `before` would have to be
// bought with an uncached read on every pass forever, and a creation announced
// once is not worth that. Their *deletes* are still narrated in full — a DELETE
// reports whether it removed something without being asked twice.
//
// Server-side apply returns no OperationResult, so the signal is the pair of
// resourceVersions around the apply: an empty `before` means the object was not
// there and has just been created, a differing `after` means the apply changed
// something, and equality means the API server resolved the request to a no-op.
//
// That reading only holds while `before` is knowledge, which is what
// beforeKnown carries: a cache read that failed for any reason other than
// NotFound yields "" as well, and "" is indistinguishable from "brand new". So
// an unknown `before` narrates nothing at all. Silence is the honest report —
// the write happened either way, and the alternative is a Created event on
// every pass for the whole life of the failure, which is not noise but a false
// statement about the cluster, kept in `kubectl describe` long after the cache
// recovered.
//
// `before` comes from a cache that lags our own write, and on a live cluster
// that lag is not occasional: every real write was narrated twice, three times
// out of three, as two "Owned object converged" lines 37–64 ms apart carrying
// different reconcileIDs with a single generation bump between them. The apply
// wakes the Owns() watch, the next reconcile arrives before the informer has
// caught up, and it reads the pre-write resourceVersion. An operator calibrating
// "are two field managers trading writes?" on this line must know it doubles.
//
// Accepted, and duplicate *log lines* are the whole of the cost: the event
// recorder aggregates duplicate events, the following reconcile reads a
// caught-up cache and goes quiet, and no cluster state depends on the answer.
// The exact fix is deliberately deferred — an in-process
// lastAppliedRV map[client.ObjectKey]string, consulted alongside the cache,
// removes the duplicate precisely, and buys mutable per-object state whose
// lifetime nobody owns: entries for deleted ManagedApps leak until the process
// restarts, and a leader-election handover starts from an empty map. Trigger to
// revisit: a duplicate Created *event* — not log line — observed on a live
// cluster. Do not "fix" it with an uncached read either: an APIReader pre-read
// would buy exactness for two extra API GETs on every reconcile, forever, plus
// the reconciler wiring to carry it.
//
// There is deliberately no Updated event to match the update log line: drift
// correction can fight another writer indefinitely, and an event per round of
// that fight is an unbounded stream. The log line carries the same fact without
// landing in `kubectl describe` forever.
//
// That is a claim about *success* paths only, and the ReconcileFailed warnings
// elsewhere in this file are not exceptions to it. This one is unbounded
// precisely because each round succeeds: the rate limiter forgets the key, so
// the next round comes as fast as the other writer writes. A failure path is
// bounded by the workqueue's exponential backoff and collapsed further by the
// recorder's EventCorrelator, so the same shape costs one Event object with a
// rising count rather than a stream.
func (r *ManagedAppReconciler) recordOwnedObjectChange(
	ctx context.Context,
	app *platformv1alpha1.ManagedApp,
	kind, name, before string,
	beforeKnown bool,
	after string,
) {
	if !beforeKnown {
		return
	}

	switch {
	case before == "":
		logf.FromContext(ctx).Info("Owned object converged", "kind", kind, "name", name, "operation", "created")
		r.Recorder.Eventf(app, nil, corev1.EventTypeNormal, reasonCreated, actionConverging,
			"Created %s %s", kind, name)
	case before != after:
		logf.FromContext(ctx).Info("Owned object converged", "kind", kind, "name", name, "operation", "updated")
	}
}

// SetupWithManager registers the controller with mgr.
//
// Owns() is what makes the loop level-triggered rather than polled: it watches
// the owned kinds, maps each event back to the owner reference, and enqueues
// the ManagedApp. That is the signal a RequeueAfter would otherwise be guessing
// at. The controller is left unnamed on purpose — with no Named() the builder
// derives strings.ToLower(gvk.Kind), which is the name we would have typed.
func (r *ManagedAppReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.ManagedApp{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Complete(r)
}
