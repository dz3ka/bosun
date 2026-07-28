package controller

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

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
	key := metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}

	dep := &appsv1.Deployment{ObjectMeta: key}
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		setDeploymentSpec(app, dep)
		// Inside the mutate function, not around it: on a create the object does
		// not exist yet, and on an update CreateOrUpdate compares before and
		// after, so an owner reference added outside would never be persisted.
		return controllerutil.SetControllerReference(app, dep, r.Scheme())
	})
	if err != nil {
		return nil, fmt.Errorf("ensure Deployment %s/%s: %w", app.Namespace, app.Name, err)
	}
	r.recordOwnedObjectChange(ctx, app, "Deployment", dep.Name, op)

	svc := &corev1.Service{ObjectMeta: key}
	op, err = controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		setServiceSpec(app, svc)
		return controllerutil.SetControllerReference(app, svc, r.Scheme())
	})
	if err != nil {
		return dep, fmt.Errorf("ensure Service %s/%s: %w", app.Namespace, app.Name, err)
	}
	r.recordOwnedObjectChange(ctx, app, "Service", svc.Name, op)

	return dep, nil
}

// recordOwnedObjectChange narrates a write that actually happened, and stays
// silent otherwise. A steady-state reconcile must log nothing at all, so that
// log volume is proportional to change rather than to watch traffic.
//
// There is deliberately no Updated event to match the update log line: drift
// correction can fight another writer indefinitely, and an event per round of
// that fight is an unbounded stream. The log line carries the same fact without
// landing in `kubectl describe` forever.
func (r *ManagedAppReconciler) recordOwnedObjectChange(
	ctx context.Context,
	app *platformv1alpha1.ManagedApp,
	kind, name string,
	op controllerutil.OperationResult,
) {
	if op == controllerutil.OperationResultNone {
		return
	}

	logf.FromContext(ctx).Info("Owned object converged", "kind", kind, "name", name, "operation", string(op))

	if op == controllerutil.OperationResultCreated {
		r.Recorder.Eventf(app, corev1.EventTypeNormal, reasonCreated, "Created %s %s", kind, name)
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
