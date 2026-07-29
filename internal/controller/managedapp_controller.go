package controller

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// reasonCreated is an event reason only: no condition ever carries it, because
// "was created once" is history, and a condition reports current state. The
// other two event reasons are the condition reasons in managedapp_objects.go —
// Available and ReconcileFailed say the same thing in both vocabularies.
const reasonCreated = "Created"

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
	Recorder record.EventRecorder
}

// Reconcile drives one ManagedApp towards its desired state and records what it
// observed. It has exactly one status write and one exit so that the object's
// status can never be half-applied, and it never asks for a timed requeue: the
// Owns() watches below fire when an owned object's status changes, which is the
// same signal a poll would be waiting for, without the traffic.
func (r *ManagedAppReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var app platformv1alpha1.ManagedApp
	if err := r.Get(ctx, req.NamespacedName, &app); err != nil {
		// A deleted ManagedApp needs no cleanup, and therefore no finalizer: the
		// owner references on the Deployment and Service make the API server's
		// garbage collector remove them.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	dep, ensureErr := r.ensureOwnedObjects(ctx, &app)
	if ensureErr != nil {
		r.Recorder.Event(&app, corev1.EventTypeWarning, reasonReconcileFailed, ensureErr.Error())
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
	// optimisation: every Status().Update bumps the resourceVersion, which wakes
	// this controller's own watch, which reconciles again — a loop fed by
	// nothing but itself.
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
				r.Recorder.Event(&app, corev1.EventTypeNormal, reasonAvailable, ready.Message)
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

// ensureOwnedObjects converges the Deployment and the Service, and returns the
// live Deployment so the caller derives status from what the API server
// recorded rather than from what was requested.
//
// Both objects are applied on every single pass, unconditionally. That is not a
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
	// Both objects take the CR's name and namespace: one ManagedApp owns exactly
	// one Deployment and one Service, so a derived name would only add a mapping
	// to maintain and a collision to explain.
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

	return dep, nil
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
		r.Recorder.Eventf(app, corev1.EventTypeNormal, reasonCreated, "Created %s %s", kind, name)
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
