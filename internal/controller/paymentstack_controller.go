// This file is the cluster-facing half of the PaymentStack reconciler, the same
// split managedapp_controller.go and managedapp_objects.go already use: what the
// children should look like lives in paymentstack_objects.go, and everything
// that talks to an API server lives here.
//
// The shape is deliberately the ManagedApp reconciler's, stage for stage — fetch,
// the deleting exit, the finalizer, converge, one status write — because a second
// controller that reconciles differently for no reason is a second set of
// behaviours to learn. What differs is only what the two kinds actually differ
// in: a PaymentStack owns a variable number of children, of three kinds, two of
// which this module has no Go type for.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// paymentStackFinalizer is what makes deleting a stack wait for bosun to take
// its children apart in an order it chooses, rather than letting the garbage
// collector reap five objects at once in whatever order it happens to pick.
//
// It is a distinct string from the ManagedApp controller's, not a shared one:
// the two controllers hold different objects, and a finalizer is removed by
// whoever put it on. The domain prefix is required — the API server validates a
// finalizer as a qualified name — and, like every finalizer, the value is
// effectively immutable: renaming it strands the old string on every existing
// stack, where nothing will ever remove it.
const paymentStackFinalizer = "platform.bosun.dev/paymentstack-teardown"

// PaymentStackReconciler converges a PaymentStack into the ManagedApps, the
// PostgreSQL Cluster and the Topics that make it up.
//
// No Scheme field, for the reason ManagedAppReconciler has none: client.Client
// already exposes Scheme(). No RBAC markers either — the manager still runs
// out-of-cluster under the developer's own kubeconfig (ADR-0006), so there is no
// in-cluster identity for a Role to grant.
type PaymentStackReconciler struct {
	client.Client

	// Recorder publishes the events this controller emits. Required, and required
	// to be non-nil: a nil recorder panics on the first state change rather than
	// silently dropping the operator's only user-facing narration.
	//
	// The events.k8s.io recorder, for the reason ManagedAppReconciler's field
	// carries it: Eventf is the interface's only method, so every site names an
	// action and passes nil for the related object.
	Recorder events.EventRecorder
}

// Reconcile drives one PaymentStack towards its desired state and records what
// it observed.
//
// Two exits, decided before anything converges, exactly as in the ManagedApp
// controller: the converging one makes at most one status write, and the
// deleting one makes none at all (ADR-0019).
//
// No timed requeue is ever asked for. The Owns() watches are what wake this loop
// when a child's status moves — one per child kind, the two third-party ones
// registered only where the cluster serves them, so on a cluster missing a CRD
// that kind's changes go unnoticed until bosun restarts. See SetupWithManager.
func (r *PaymentStackReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var stack platformv1alpha1.PaymentStack
	if err := r.Get(ctx, req.NamespacedName, &stack); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Order is load-bearing: a stack that is already Terminating must not fall
	// through to ensureStackChildren, or all five children would be applied
	// straight back and the API server would accept every one of them.
	if !stack.DeletionTimestamp.IsZero() {
		done, err := r.tearDownOrdered(ctx, &stack)
		switch {
		case err != nil:
			// The one funnel for every error teardown can return, the finalizer
			// removal included, so a wedged pass emits exactly one event. This exit
			// writes no status and therefore no condition, which makes the event the
			// only thing an operator holding kubectl can read: the stack sits in
			// Terminating with nothing on it saying why.
			//
			// Newlines are flattened because the error can be an errors.Join over
			// several children, and Error() joins with "\n" — which breaks the Events
			// table in `kubectl describe`, in exactly the several-children-rejected
			// case this event exists to report.
			//
			// And truncated because that same join is what can outgrow the API
			// server's note limit: a stack may carry ten apps, and ten ordinary
			// delete errors are past 1024 bytes together. The full error is what
			// this pass returns, so nothing the note drops is lost.
			r.Recorder.Eventf(&stack, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionTearingDown,
				"%s", truncateEventNote(strings.ReplaceAll(err.Error(), "\n", "; ")))
		case done:
			log.Info("PaymentStack teardown complete")
		default:
			// The only narration a waiting pass produces. It removed nothing, so it
			// emits no event (ADR-0017), and it writes no status (ADR-0019) — without
			// this line a stack waiting behind a child that is slow to terminate would
			// say nothing anywhere about what it is waiting for. It is bounded by the
			// children: each one's Delete event wakes at most one more pass.
			log.Info("PaymentStack teardown waiting for its ManagedApps to finish terminating")
		}
		return ctrl.Result{}, err
	}

	// IgnoreNotFound at the call site rather than inside the helper, with the
	// early return that goes with it (ADR-0020): a stack deleted between the Get
	// above and this write is gone for good, and falling through would apply five
	// children owned by a UID that no longer exists — objects nothing but a hand
	// deletion would ever collect.
	if err := r.ensureFinalizer(ctx, &stack); err != nil {
		err = client.IgnoreNotFound(err)
		if err != nil {
			r.Recorder.Eventf(&stack, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionConverging,
				"%s", err.Error())
		}
		return ctrl.Result{}, err
	}

	childConditions, ensureErr := r.ensureStackChildren(ctx, &stack)
	if ensureErr != nil {
		// Flattened and truncated for the same reasons tearDown's funnel flattens
		// and truncates: this error can be an errors.Join over several children, so
		// Error() joins with newlines, which breaks the Events table in `kubectl
		// describe`, and its length grows with the stack until the API server
		// refuses the event outright — a rejection that is not retried and is
		// silent to this reconciler and to every test. ensureErr itself is
		// returned untouched.
		r.Recorder.Eventf(&stack, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionConverging,
			"%s", truncateEventNote(strings.ReplaceAll(ensureErr.Error(), "\n", "; ")))
	}

	// ObservedGeneration and the conditions move together, so a reader never sees
	// conditions attributed to a generation the status does not name.
	statusChanged := stack.Status.ObservedGeneration != stack.Generation
	stack.Status.ObservedGeneration = stack.Generation

	var ready metav1.Condition
	var readyChanged bool
	for _, condition := range deriveStackConditions(&stack, childConditions, ensureErr) {
		changed := meta.SetStatusCondition(&stack.Status.Conditions, condition)
		statusChanged = statusChanged || changed
		if condition.Type == platformv1alpha1.ConditionReady {
			ready, readyChanged = condition, changed
		}
	}

	// Skipping the write when nothing changed is a correctness guard, not an
	// optimisation: every status write bumps the resourceVersion, which wakes this
	// controller's own For() watch, which reconciles again.
	var statusErr error
	if statusChanged {
		if err := r.Status().Update(ctx, &stack); err != nil {
			statusErr = fmt.Errorf("update status of PaymentStack %s: %w", req.NamespacedName, err)
		} else {
			log.Info("PaymentStack status updated",
				"observedGeneration", stack.Status.ObservedGeneration,
				"ready", ready.Status,
				"reason", ready.Reason)

			// Announced only after the API server stored it, and only on the
			// transition — a success-path event has to be bounded by something other
			// than the workqueue (ADR-0017), and a stack becoming ready is bounded by
			// the stack.
			if readyChanged && ready.Status == metav1.ConditionTrue {
				r.Recorder.Eventf(&stack, nil, corev1.EventTypeNormal, reasonAvailable, actionConverging,
					"%s", ready.Message)
			}
		}
	}

	return ctrl.Result{}, errors.Join(ensureErr, statusErr)
}

// ensureFinalizer puts paymentStackFinalizer on the stack if it is not there
// already, so that a later delete waits for teardown instead of racing it.
//
// The ContainsFinalizer guard is a correctness guard, not an optimisation, for
// the same reason the status write above is conditional: an Update on every pass
// bumps the resourceVersion and feeds the For() watch its own writes. The write
// is a plain Update rather than an apply because metadata.finalizers is a list of
// strings with no merge key, so an apply would claim the whole list and evict
// another controller's finalizer (ADR-0018).
func (r *PaymentStackReconciler) ensureFinalizer(ctx context.Context, stack *platformv1alpha1.PaymentStack) error {
	if controllerutil.ContainsFinalizer(stack, paymentStackFinalizer) {
		return nil
	}

	controllerutil.AddFinalizer(stack, paymentStackFinalizer)
	if err := r.Update(ctx, stack); err != nil {
		return fmt.Errorf("add finalizer to PaymentStack %s: %w", client.ObjectKeyFromObject(stack), err)
	}
	return nil
}

// tearDownOrdered removes what the stack owns in an order the garbage collector
// would not keep, and reports whether it finished. done is true only on the pass
// that took the finalizer off; on every other pass the caller returns with the
// finalizer still on and asks for no requeue.
//
// Two phases, and the split is what makes `kubectl delete paymentstack`
// truthful. Phase one deletes the child ManagedApps; phase two, on the first pass
// that finds none of them left, deletes the Topics, then the Cluster, then the
// finalizer. This supersedes ADR-0016's single-pass teardown for PaymentStack
// alone — ManagedApp's own teardown is unchanged, because none of what follows
// applies to a Deployment or a Service.
//
// A single pass here would be actively wrong rather than merely untidy. The
// stack's finalizer would come off while its children were still Terminating, so
// the delete returning would be a lie; and re-creating the stack under the same
// name would then apply ManagedApps whose predecessors are still Terminating,
// which the API server will not resurrect — the new stack would wedge with
// children that never appear. Owner-reference garbage collection is no backstop
// for that: the owner is already gone, so there is nothing left to cascade from.
//
// The asymmetry between the phases is the whole reason there are two. A child
// ManagedApp is bosun's own kind and carries bosun's own finalizer, so its DELETE
// only starts a teardown. A Topic and a Cluster get no finalizer from anyone
// under this milestone — no CloudNativePG and no Redpanda operator runs — so an
// accepted DELETE is already out of etcd and there is nothing left to wait for.
// That is also why phase one needs no timed requeue and phase two needs no
// wake-up at all: SetupWithManager's Owns() watch delivers each child ManagedApp's
// Delete event, and there is no interval left for a RequeueAfter to cover
// (ADR-0008). Revisit on the day an operator does run and gives one of those
// kinds a finalizer.
//
// Nothing is stored, and each phase asks the question it actually has. Phase one
// lists the ManagedApps this stack owns, because "is anything of mine still
// running?" is not a question a derived name can answer once the spec has stopped
// declaring one of them. Phase two recomputes its children's names through
// childName, which it can: spec.messaging.topics is what the stack declares and
// spec.database is required with a constant suffix, so a Cluster orphan is
// unreachable. Either way a phase is decided entirely by what the API server says
// right now — no phase field on the status to write (which ADR-0019 forbids while
// terminating anyway), and no in-process state to lose on a restart. NotFound is
// success throughout, which is what makes a re-entered teardown converge instead
// of wedging.
func (r *PaymentStackReconciler) tearDownOrdered(
	ctx context.Context,
	stack *platformv1alpha1.PaymentStack,
) (bool, error) {
	log := logf.FromContext(ctx)

	// Phase one, over what the stack actually owns rather than over what its spec
	// declares. The difference is a correctness one: a spec that shrank and a stack
	// deleted before the next converge pass would leave an app the spec no longer
	// names unseen here, so phase one would count no living child and phase two would
	// take the database out from under a workload that is still running. Owner-
	// reference garbage collection is no backstop for that either — its cascade is
	// unordered.
	//
	// The List also *is* the read-before-delete this phase needs: each item answers
	// both of its questions, whether the child is still there and whether the DELETE
	// has already been issued for it.
	owned, err := r.listOwnedManagedApps(ctx, stack)
	if err != nil {
		// A child set that could not be read is not a child set known to be empty, so
		// the error stops phase two rather than being counted as progress.
		return false, err
	}

	var appErrs []error
	living := len(owned)
	for _, child := range owned {
		// A second DELETE would be accepted and would narrate a removal on every pass
		// of the wait. The deletionTimestamp the first one set is what says the
		// request has already been made — read off the cluster, not remembered.
		if !child.DeletionTimestamp.IsZero() {
			continue
		}
		if err := r.Delete(ctx, &child); err != nil {
			// NotFound is success and narrates nothing, exactly as in the reap below:
			// the child was already out of etcd — a cached list one revision stale, or
			// a hand deletion between the List and here — so this pass removed nothing
			// and has nothing to announce.
			if apierrors.IsNotFound(err) {
				continue
			}
			appErrs = append(appErrs, fmt.Errorf("delete %s %s/%s: %w",
				managedAppKind, stack.Namespace, child.Name, err))
			continue
		}

		// Narrated only on the pass that actually removed something, so the passes
		// spent waiting are as quiet as a converged reconcile.
		log.Info("Child deleted", "kind", managedAppKind, "name", child.Name)
		r.Recorder.Eventf(stack, nil, corev1.EventTypeNormal, reasonDeleted, actionTearingDown,
			"Deleted %s %s", managedAppKind, child.Name)
	}

	// Joined rather than returned on the first failure, for ensureStackChildren's
	// reason: one child bosun cannot delete must not hide another it cannot delete
	// either.
	if err := errors.Join(appErrs...); err != nil {
		return false, err
	}
	if living > 0 {
		// The finalizer stays on, which is the whole point of having one.
		return false, nil
	}

	// Phase two, from here to the end, all in this pass.
	//
	// A stub carrying the GVK, the namespace and the name is a complete DELETE
	// request, and it is the only form available: this module has no Go type for
	// either kind (see paymentstack_objects.go).
	deleteChild := func(gvk schema.GroupVersionKind, name string) error {
		child := &unstructured.Unstructured{}
		child.SetGroupVersionKind(gvk)
		child.SetNamespace(stack.Namespace)
		child.SetName(name)

		err := r.Delete(ctx, child)

		// NotFound is success, and so is a kind this cluster does not serve: on a bare
		// kind cluster neither the CloudNativePG nor the Redpanda CRD is installed, the
		// applies fail exactly as the README documents, and the finalizer is on the
		// stack all the same — ensureFinalizer runs before them. A *meta.NoKindMatchError
		// is not an APIStatus, so apierrors.IsNotFound says nothing about it, and
		// treating it as a real error would return before RemoveFinalizer and wedge the
		// stack in Terminating for ever. A kind the API server does not serve cannot be
		// holding an object, which is the same statement NotFound makes.
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete %s %s/%s: %w", gvk.Kind, stack.Namespace, name, err)
		}

		log.Info("Child deleted", "kind", gvk.Kind, "name", name)
		r.Recorder.Eventf(stack, nil, corev1.EventTypeNormal, reasonDeleted, actionTearingDown,
			"Deleted %s %s", gvk.Kind, name)
		return nil
	}

	// Topics before the database, which is the reverse of the dependency
	// direction: what reads from a store goes before the store does. It costs
	// nothing here, where neither delete can block, and it is the order that stays
	// correct on the day an operator is installed and the deletes stop being
	// instantaneous.
	var childErrs []error
	for _, topic := range stack.Spec.Messaging.Topics {
		childErrs = append(childErrs, deleteChild(redpandaTopicGVK, childName(stack, topic.Name)))
	}
	childErrs = append(childErrs, deleteChild(cnpgClusterGVK, childName(stack, databaseChildSuffix)))
	if err := errors.Join(childErrs...); err != nil {
		return false, err
	}

	controllerutil.RemoveFinalizer(stack, paymentStackFinalizer)
	if err := r.Update(ctx, stack); err != nil {
		// NotFound is success, for the same reason it is on the deletes above: the
		// API server only drops a deleting object once its *last* finalizer is off,
		// so a stack that is no longer there is proof bosun's is already gone —
		// removed by an earlier pass this one lagged behind. Classified on the raw
		// error, before any wrapping.
		if apierrors.IsNotFound(err) {
			return true, nil
		}

		// Every other rejection stays an error, Conflict included: a 409 says the
		// stack is still in etcd, so the next pass re-reads it and converges from
		// whatever it finds.
		return false, fmt.Errorf("remove finalizer from PaymentStack %s: %w",
			client.ObjectKeyFromObject(stack), err)
	}

	return true, nil
}

// ensureStackChildren applies every child of the stack, reaps the ones the spec
// no longer declares, and returns what each surviving child says about itself,
// keyed by childConditionKey — the keys deriveStackConditions rebuilds from the
// spec.
//
// Every child is applied on every pass, unconditionally, for the reason
// ensureOwnedObjects gives: a server-side apply whose fields already match is a
// PATCH the API server resolves to a no-op, and reading first to decide would be
// re-implementing the comparison the API server owns, field manager by field
// manager.
//
// The traversal order is the spec's — apps in declaration order, then the
// database, then the topics — and it is load-bearing twice over. It is the order
// deriveStackConditions names an offender in, and it is the order the joined
// error below reports failures in; both would otherwise vary between passes that
// observed the same cluster.
//
// No child failure stops the others. errors.Join over the whole traversal means a
// Topic the API server rejects cannot hide a Cluster that was rejected too, and
// the children that did apply are still applied. The map holds an entry only for
// a child that was actually written: a child whose apply failed was not observed,
// and a missing key is exactly how deriveStackConditions reads "nothing has told
// us it works".
//
// Every write goes out under paymentStackFieldManager with ForceOwnership, on the
// same reasoning as ADR-0013: re-asserting a field bosun claims *is* the drift
// correction this controller exists to perform, and force is scoped to the fields
// the request actually names.
func (r *PaymentStackReconciler) ensureStackChildren(
	ctx context.Context,
	stack *platformv1alpha1.PaymentStack,
) (map[string][]metav1.Condition, error) {
	childConditions := make(map[string][]metav1.Condition, len(stack.Spec.Apps)+1+len(stack.Spec.Messaging.Topics))

	// A closure rather than three copies of the same six lines, the shape tearDown
	// already uses for the same job. child is read back *after* the apply on
	// purpose: the client unmarshals the API server's whole response — status
	// included — into the object it was handed, so this is the live child, not the
	// one that was requested. Reading a freshly built one instead would report
	// every child as having no conditions, for ever.
	applyChild := func(kind string, child *unstructured.Unstructured) error {
		name := child.GetName()
		if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(child),
			client.FieldOwner(paymentStackFieldManager), client.ForceOwnership); err != nil {
			return fmt.Errorf("ensure %s %s/%s: %w", kind, stack.Namespace, name, err)
		}

		childConditions[childConditionKey(kind, name)] = unstructuredConditions(child)
		return nil
	}

	var errs []error
	for _, app := range stack.Spec.Apps {
		child, err := managedAppAsUnstructured(desiredManagedApp(stack, app))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, applyChild(managedAppKind, child))
	}

	errs = append(errs, applyChild(cnpgClusterGVK.Kind, desiredCNPGCluster(stack)))

	for _, topic := range stack.Spec.Messaging.Topics {
		errs = append(errs, applyChild(redpandaTopicGVK.Kind, desiredTopic(stack, topic)))
	}

	// Last, and last on purpose: every child the spec still declares exists before
	// any child it dropped is removed. A stack that renamed an app would otherwise
	// have a window with neither the old workload nor the new one.
	errs = append(errs, r.reapOrphanedChildren(ctx, stack))

	return childConditions, errors.Join(errs...)
}

// listOwnedManagedApps returns every ManagedApp in the stack's namespace whose
// *controller* owner reference carries this stack's UID.
//
// The UID is the identity, not the name shape and not a label. A label selector
// was the obvious alternative and is wrong twice over: a foreign manager that
// stripped app.kubernetes.io/managed-by off an orphan would hide it for ever,
// because bosun's apply re-adds that label only on children it still desires; and
// a platform.bosun.dev/stack=<name> label could not even be written, since a label
// value stops at 63 characters where a stack name runs to 253.
//
// Nothing here costs an API round trip: SetupWithManager already runs an
// Owns(&ManagedApp{}) informer, so this List is served from that cache. It is also
// why only ManagedApps are listed — an unstructured List of Topics would be a live,
// unwatched read on every pass, cmd/main.go setting no Client cache options for
// unstructured objects.
func (r *PaymentStackReconciler) listOwnedManagedApps(
	ctx context.Context,
	stack *platformv1alpha1.PaymentStack,
) ([]platformv1alpha1.ManagedApp, error) {
	var apps platformv1alpha1.ManagedAppList
	if err := r.List(ctx, &apps, client.InNamespace(stack.Namespace)); err != nil {
		return nil, fmt.Errorf("list the ManagedApps of PaymentStack %s: %w",
			client.ObjectKeyFromObject(stack), err)
	}

	owned := make([]platformv1alpha1.ManagedApp, 0, len(apps.Items))
	for _, app := range apps.Items {
		// The controller reference specifically: a child with several owners has
		// exactly one controller, and reaping something bosun merely co-owns would be
		// deleting another operator's object.
		if ref := metav1.GetControllerOf(&app); ref != nil && ref.UID == stack.UID {
			owned = append(owned, app)
		}
	}
	return owned, nil
}

// reapOrphanedChildren deletes every ManagedApp this stack owns that its spec no
// longer declares.
//
// This is the one question no derived name can answer. Every *desired* child is
// still found by recomputing its name through childName, and ADR-0024's rule holds
// unchanged for all of them; what a list answers is the complement — what does the
// cluster hold that the spec no longer names? Without it the converge loop is
// add-only, and a stack whose spec shrinks leaves an unrequested workload serving
// while reporting Ready=True over the children it still declares. Owner-reference
// garbage collection is no backstop: it cascades from a deleted owner, and this
// owner is alive.
//
// Only ManagedApps are reaped. A stale Topic under this milestone is inert etcd
// data — no Redpanda operator reconciles it, no broker topic exists, it holds no
// finalizer — so what it costs is `kubectl get topics` showing an object no stack
// declares, until the stack is deleted and phase two removes it. The trigger for
// reaping those too is the first live Redpanda operator run.
//
// The error is returned rather than logged, and the caller joins it into the one
// ensureStackChildren returns: a reap bosun cannot complete has to reach the status
// as Ready=False and reach the workqueue as a retry, because the alternative is the
// lie this function exists to remove, minus the event.
func (r *PaymentStackReconciler) reapOrphanedChildren(
	ctx context.Context,
	stack *platformv1alpha1.PaymentStack,
) error {
	log := logf.FromContext(ctx)

	owned, err := r.listOwnedManagedApps(ctx, stack)
	if err != nil {
		return err
	}

	// Built here rather than as a package-level helper: MaxItems=10 bounds the app
	// list, and this is the only caller that has to ask the question in reverse.
	desired := make(map[string]struct{}, len(stack.Spec.Apps))
	for _, app := range stack.Spec.Apps {
		desired[childName(stack, app.Name)] = struct{}{}
	}

	var errs []error
	for _, child := range owned {
		if _, declared := desired[child.Name]; declared {
			continue
		}

		// An orphan carries the ManagedApp controller's own finalizer, so it stays
		// listed for as long as its teardown takes. Skipping it is what bounds the
		// narration (ADR-0017): a second DELETE would be accepted and would announce a
		// removal on every pass, for ever. The deletionTimestamp is read off the
		// cluster, not remembered.
		if !child.DeletionTimestamp.IsZero() {
			continue
		}

		if err := r.Delete(ctx, &child); err != nil {
			// NotFound is success and narrates nothing: something else removed it, and
			// the outcome this function wants is already the case.
			if apierrors.IsNotFound(err) {
				continue
			}
			errs = append(errs, fmt.Errorf("delete orphaned %s %s/%s: %w",
				managedAppKind, stack.Namespace, child.Name, err))
			continue
		}

		// "orphaned" rather than plain "Deleted": in `kubectl describe` this event sits
		// beside teardown's, and the two mean different things — one is a stack going
		// away, the other a stack that shrank.
		log.Info("Orphaned child deleted", "kind", managedAppKind, "name", child.Name)
		r.Recorder.Eventf(stack, nil, corev1.EventTypeNormal, reasonDeleted, actionConverging,
			"Deleted orphaned %s %s", managedAppKind, child.Name)
	}

	return errors.Join(errs...)
}

// managedAppAsUnstructured converts the one child bosun does have a Go type for
// into the shape all three children are applied in.
//
// The conversion exists because client.Apply takes a runtime.ApplyConfiguration,
// and no apply configuration is generated for bosun's own API types — this repo
// runs controller-gen's object and crd generators, not applyconfiguration-gen.
// Routing the ManagedApp through client.ApplyConfigurationFromUnstructured
// alongside the other two costs one conversion and adds no fourth write idiom,
// where generating apply configurations for the whole API would add a generator,
// a generated package and a drift check to keep them in step.
//
// The result carries exactly the fields desiredManagedApp set, which is what
// makes it safe as an apply body: ToUnstructured omits the zero Status and the
// zero ObjectMeta timestamps, so bosun claims nothing it did not spell out.
func managedAppAsUnstructured(app *platformv1alpha1.ManagedApp) (*unstructured.Unstructured, error) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(app)
	if err != nil {
		return nil, fmt.Errorf("convert ManagedApp %s/%s to unstructured: %w", app.Namespace, app.Name, err)
	}
	return &unstructured.Unstructured{Object: content}, nil
}

// SetupWithManager registers the controller with mgr.
//
// Three Owns(): the ManagedApp, and — where the cluster serves them — the CNPG
// Cluster and the Redpanda Topic. All three are children whose status this
// controller reads, so all three have to be able to wake it.
//
// The third-party two were once left unwatched on the argument that they never
// acquire a status. M7b's demo installs the CloudNativePG and Redpanda operators
// and disproved it on a live cluster: every child of PaymentStack payments
// converged, but the Cluster payments--db went Ready 33 seconds after the last
// ManagedApp status event, and that event was the last thing to wake this loop.
// The stack held Ready=False, reason ChildNotReady, message "Cluster payments--db
// is not ready", with a frozen lastTransitionTime, until `kubectl wait` gave up
// ten minutes later. Nothing about the derivation was wrong; the reading was
// simply never taken again.
//
// What survives from that argument is the cost of registering the watch, and it
// is why each one is probed first. Owns() on an unstructured kind resolves the
// GVK through the RESTMapper, so an unconditional watch would stop the manager
// booting on a cluster where that CRD is absent — `make dev-up && make
// dev-install && make dev-run` and hack/preview-e2e.sh install bosun's own CRDs
// and never the vendored two. A bare cluster is a supported configuration, not a
// broken one, so a missing kind skips its watch instead of failing the boot.
//
// The accepted limitation: the probe is a one-shot at start-up, so a CRD
// installed after bosun is running is not watched until bosun restarts. A stack
// on such a cluster behaves exactly as it did before this change — correct at
// every reading, and dependent on some other child to trigger the next one.
func (r *PaymentStackReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.PaymentStack{}).
		Owns(&platformv1alpha1.ManagedApp{})

	b, err := ownsIfServed(b, mgr.GetRESTMapper(), mgr.GetLogger(), cnpgClusterGVK)
	if err != nil {
		return err
	}
	b, err = ownsIfServed(b, mgr.GetRESTMapper(), mgr.GetLogger(), redpandaTopicGVK)
	if err != nil {
		return err
	}

	return b.Complete(r)
}

// ownsIfServed adds an Owns() watch on gvk to b, or reports why it could not and
// leaves b untouched.
//
// It takes the RESTMapper and the logger rather than the manager they came from
// so that the skip decision — the branch with a cluster shape behind it — can be
// exercised against a hand-seeded mapper, with no API server and no manager.
//
// The two outcomes for a failed lookup are deliberately not the same. A kind the
// cluster does not serve is a cluster in its permanent, expected configuration:
// bosun runs on kind clusters that have neither operator installed, so this is
// logged at Info, not Warn — a line an operator reads once at boot to know which
// children will not wake the loop, not a degradation anyone can act on
// (ADR-0048). Any other error means the RESTMapper could not answer at all —
// most likely an unreachable API server — which is not a missing CRD and must not
// be silently read as one.
func ownsIfServed(
	b *builder.Builder,
	mapper meta.RESTMapper,
	log logr.Logger,
	gvk schema.GroupVersionKind,
) (*builder.Builder, error) {
	if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if meta.IsNoMatchError(err) {
			log.Info("kind is not served by this cluster: skipping the watch on it, "+
				"so a change to one of these children will not trigger a reconcile until bosun is restarted "+
				"with the CRD installed", "gvk", gvk.String())
			return b, nil
		}
		return nil, fmt.Errorf("resolve %s through the RESTMapper: %w", gvk, err)
	}

	child := &unstructured.Unstructured{}
	child.SetGroupVersionKind(gvk)
	return b.Owns(child), nil
}
