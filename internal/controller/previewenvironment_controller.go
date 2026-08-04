// This file is the cluster-facing half of the PreviewEnvironment reconciler,
// beside managedapp_controller.go and paymentstack_controller.go: what the child
// should look like and what the status should say lives in
// previewenvironment_objects.go, and everything that talks to an API server lives
// here.
//
// The shape is the other two reconcilers', stage for stage — fetch, the deleting
// exit, the finalizer, converge, one status write — with exactly one addition,
// and it is the whole point of the milestone: a preview environment expires. That
// adds a second exit before the finalizer and the only RequeueAfter in this
// operator (ADR-0008 rejected timed requeues for polling; this one polls nothing,
// it is a deadline).
//
// One clock reading per pass, taken in Reconcile and nowhere else. Everything the
// pass decides — whether the environment expired, what the Ready message quotes as
// its deadline, how long until the next wake-up — is judged against that single
// instant, so a pass cannot conclude that an environment is both alive and expired
// because two helpers looked at the wall clock a microsecond apart.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// previewEnvironmentFinalizer is what makes deleting a preview environment wait
// for bosun to take its stack apart, rather than letting the garbage collector
// reap the child while the environment is already gone.
//
// It is a third distinct string, not a shared one, for the reason the other two
// are distinct: a finalizer is removed by whoever put it on, and these three
// controllers hold different objects. The domain prefix is required — the API
// server validates a finalizer as a qualified name — and the value is effectively
// immutable: renaming it strands the old string on every existing environment,
// where nothing will ever remove it.
const previewEnvironmentFinalizer = "platform.bosun.dev/previewenvironment-teardown"

// PreviewEnvironmentReconciler converges a PreviewEnvironment into the one
// PaymentStack its template describes, and deletes the environment once its TTL
// has elapsed.
//
// No Scheme field, for the reason the other two reconcilers have none:
// client.Client already exposes Scheme(). No RBAC markers either — the manager
// still runs out-of-cluster under the developer's own kubeconfig (ADR-0006), so
// there is no in-cluster identity for a Role to grant.
type PreviewEnvironmentReconciler struct {
	client.Client

	// Recorder publishes the events this controller emits. Required, and required
	// to be non-nil: a nil recorder panics on the first state change rather than
	// silently dropping the operator's only user-facing narration.
	//
	// The events.k8s.io recorder, for the reason the sibling reconcilers carry
	// it. This is the one controller with three exits rather than two, so it is
	// the only one that names all three actions.
	Recorder events.EventRecorder

	// Now reads the wall clock. Required, and required to be non-nil for the same
	// reason Recorder is: nothing here can decide whether an environment expired
	// without it, so a nil field is a panic on the first pass rather than a
	// controller that quietly never collects anything.
	//
	// It is a field rather than a direct call to time.Now because this is the one
	// reconciler whose output depends on the wall clock, and the only alternative
	// way to test "the TTL elapsed" is to sleep for it — which would make the suite
	// slow where it is deterministic and flaky where it is exact (the boundary case
	// is "exactly at the deadline"). cmd/main.go passes time.Now.
	Now func() time.Time
}

// Reconcile drives one PreviewEnvironment towards its desired state, records what
// it observed, and collects the environment once its time is up.
//
// Three exits, in an order that is load-bearing throughout:
//
//  1. Terminating — tear the stack down and write no status at all (ADR-0019).
//  2. Expired — delete the environment itself and narrate it with an event.
//  3. Converging — finalizer, child, one status write, and a requeue timed to
//     land when the TTL runs out.
//
// The expiry check sits *after* the deleting exit because an environment that is
// already Terminating has been deleted by somebody; deleting it again would
// narrate an expiry that is not what is happening. It sits *before*
// ensureFinalizer because the finalizer is persisted before the apply that follows
// it: an environment with no finalizer stored is one whose pass never reached
// ensureChildStack, so it owns nothing and deleting it orphans nothing. (The
// finalizer write does not end the pass — the same pass falls through and applies
// the child, which is what TestPreviewEnvironmentReconcileCreatesItsStack pins.)
//
// The requeue is the only one in this operator, and it is not a poll. Child state
// arrives through the Owns() watch, as everywhere else (ADR-0008); what a watch
// cannot deliver is "the clock reached a number", so the deadline — and only the
// deadline — is a RequeueAfter.
func (r *PreviewEnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var env platformv1alpha1.PreviewEnvironment
	if err := r.Get(ctx, req.NamespacedName, &env); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Order is load-bearing: an environment that is already Terminating must not
	// fall through to ensureChildStack, or the stack would be applied straight back
	// and the API server would accept it.
	if !env.DeletionTimestamp.IsZero() {
		done, err := r.tearDownStack(ctx, &env)
		switch {
		case err != nil:
			// The one funnel for every error teardown can return, the finalizer removal
			// included, so a wedged pass emits exactly one event. This exit writes no
			// status and therefore no condition, which makes the event the only thing an
			// operator holding kubectl can read.
			//
			// Newlines are flattened for uniformity with the two sibling funnels: no
			// error this teardown builds is an errors.Join today, but every one of them
			// wraps an error from below, and a multi-line message breaks the Events table
			// in `kubectl describe`.
			//
			// Truncated for that same uniformity, and because the error it wraps comes
			// from the API server: an admission rejection or an apply conflict is text
			// bosun neither writes nor bounds, and a note over the limit is rejected
			// once and dropped, silent to this reconciler and to every test. err is
			// returned intact.
			r.Recorder.Eventf(&env, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionTearingDown,
				"%s", truncateEventNote(strings.ReplaceAll(err.Error(), "\n", "; ")))
		case done:
			log.Info("PreviewEnvironment teardown complete")
		default:
			// The only narration a waiting pass produces. It removed nothing, so it emits
			// no event (ADR-0017), and it writes no status (ADR-0019). It is bounded by
			// the child: the stack's own Delete event wakes at most one more pass.
			log.Info("PreviewEnvironment teardown waiting for its PaymentStack to finish terminating")
		}
		return ctrl.Result{}, err
	}

	// One clock reading, one subtraction, and every later decision in this pass
	// branches on the result rather than looking again.
	now := r.Now()
	remaining := expiresAt(&env).Sub(now)

	// Exactly at the deadline counts as expired: the TTL is a length of time the
	// environment is entitled to, so the instant it runs out is the first instant
	// it is no longer entitled to. TestTheExpiryBoundary pins this.
	if remaining <= 0 {
		// The environment deletes *itself*, rather than deleting its stack directly.
		// Its own finalizer then runs the teardown above on the next pass, so expiry
		// reuses the one teardown path this controller already has instead of adding
		// a second one that would have to be kept in step with it. It is also what an
		// operator would have done by hand, which is why `kubectl delete` and a TTL
		// running out leave the cluster in the same state.
		if err := r.Delete(ctx, &env); client.IgnoreNotFound(err) != nil {
			// NotFound is success — somebody deleted it between the Get above and here,
			// and the outcome this branch wants is already the case. Everything else is
			// reported and retried; the retry is what re-runs the expiry, since the
			// error path below returns no requeue.
			err = fmt.Errorf("delete expired PreviewEnvironment %s: %w", req.NamespacedName, err)
			r.Recorder.Eventf(&env, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionExpiring,
				"%s", err.Error())
			return ctrl.Result{}, err
		}

		// Emitted at least once per environment and at most twice. The delete either
		// removed the object outright or set its deletionTimestamp, so a pass that
		// reads the result takes an earlier exit than this one — but the Get at the top
		// reads the informer cache, so a wake landing before that cache sees the
		// deletionTimestamp re-enters this branch and narrates the expiry a second
		// time. The re-issued Delete is harmless, and the bound is the cache: once it
		// has caught up there is no third pass to be had.
		log.Info("PreviewEnvironment expired", "ttlMinutes", *env.Spec.TTLMinutes)
		r.Recorder.Eventf(&env, nil, corev1.EventTypeNormal, reasonExpired, actionExpiring,
			"TTL of %d minutes elapsed at %s; deleting the environment",
			*env.Spec.TTLMinutes, expiresAt(&env).UTC().Format(time.RFC3339))
		return ctrl.Result{}, nil
	}

	// IgnoreNotFound at the call site rather than inside the helper, with the early
	// return that goes with it (ADR-0020): an environment deleted between the Get
	// above and this write is gone for good, and falling through would apply a stack
	// owned by a UID that no longer exists — an object nothing but a hand deletion
	// would ever collect.
	if err := r.ensureFinalizer(ctx, &env); err != nil {
		err = client.IgnoreNotFound(err)
		if err != nil {
			r.Recorder.Eventf(&env, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionConverging,
				"%s", err.Error())
		}
		return ctrl.Result{}, err
	}

	stackConditions, ensureErr := r.ensureChildStack(ctx, &env)
	if ensureErr != nil {
		// Not flattened, unlike the teardown funnel above: this controller applies one
		// child, so ensureChildStack returns one wrapped error and never an
		// errors.Join. The pass continues, so the status still reports what was
		// observed.
		//
		// Truncated all the same. One error is not a short error: a rejected apply
		// of a PaymentStack reports every field it conflicted on, and that list
		// grows with the stack's app list, which the CRD caps at ten and nothing
		// caps in bytes. ensureErr is still returned and logged in full.
		r.Recorder.Eventf(&env, nil, corev1.EventTypeWarning, reasonReconcileFailed, actionConverging,
			"%s", truncateEventNote(ensureErr.Error()))
	}

	// ObservedGeneration and the conditions move together, so a reader never sees
	// conditions attributed to a generation the status does not name.
	statusChanged := env.Status.ObservedGeneration != env.Generation
	env.Status.ObservedGeneration = env.Generation

	var ready metav1.Condition
	var readyChanged bool
	for _, condition := range derivePreviewEnvironmentConditions(&env, stackConditions, ensureErr) {
		changed := meta.SetStatusCondition(&env.Status.Conditions, condition)
		statusChanged = statusChanged || changed
		if condition.Type == platformv1alpha1.ConditionReady {
			ready, readyChanged = condition, changed
		}
	}

	// Skipping the write when nothing changed is a correctness guard, not an
	// optimisation: every status write bumps the resourceVersion, which wakes this
	// controller's own For() watch, which reconciles again. It matters more here
	// than in the other two controllers, because this one also wakes itself on a
	// timer — which is exactly why the Ready message quotes an absolute deadline
	// instead of a countdown (see derivePreviewEnvironmentConditions).
	var statusErr error
	if statusChanged {
		if err := r.Status().Update(ctx, &env); err != nil {
			statusErr = fmt.Errorf("update status of PreviewEnvironment %s: %w", req.NamespacedName, err)
		} else {
			log.Info("PreviewEnvironment status updated",
				"observedGeneration", env.Status.ObservedGeneration,
				"ready", ready.Status,
				"reason", ready.Reason)

			// Announced only after the API server stored it, and only on the transition
			// — a success-path event has to be bounded by something other than the
			// workqueue (ADR-0017), and an environment becoming ready is bounded by the
			// environment.
			if readyChanged && ready.Status == metav1.ConditionTrue {
				r.Recorder.Eventf(&env, nil, corev1.EventTypeNormal, reasonAvailable, actionConverging,
					"%s", ready.Message)
			}
		}
	}

	// Every error path in this function returns a zero Result, this one included.
	// controller-runtime drops a Result returned beside a non-nil error and logs a
	// warning, so a requeue asked for here would not happen; what does happen is the
	// rate-limited retry the error itself earns, and that retry re-reads the clock.
	if err := errors.Join(ensureErr, statusErr); err != nil {
		return ctrl.Result{}, err
	}

	// The one converging exit, and the only place a RequeueAfter is returned. Its
	// value is always the TTL that is left — never a fixed interval — so a pass
	// costs one wake-up per environment per lifetime rather than one per tick, and
	// the environment is collected within a scheduling delay of its deadline. The
	// value was computed before the applies above, so it is a few milliseconds
	// pessimistic; waking marginally early costs one extra pass, where waking late
	// would keep an expired environment alive.
	return ctrl.Result{RequeueAfter: remaining}, nil
}

// ensureFinalizer puts previewEnvironmentFinalizer on the environment if it is
// not there already, so that a later delete — a hand deletion or the expiry exit
// above — waits for teardown instead of racing it.
//
// The ContainsFinalizer guard is a correctness guard, not an optimisation, for the
// same reason the status write is conditional: an Update on every pass bumps the
// resourceVersion and feeds the For() watch its own writes. The write is a plain
// Update rather than an apply because metadata.finalizers is a list of strings
// with no merge key, so an apply would claim the whole list and evict another
// controller's finalizer (ADR-0018).
func (r *PreviewEnvironmentReconciler) ensureFinalizer(ctx context.Context, env *platformv1alpha1.PreviewEnvironment) error {
	if controllerutil.ContainsFinalizer(env, previewEnvironmentFinalizer) {
		return nil
	}

	controllerutil.AddFinalizer(env, previewEnvironmentFinalizer)
	if err := r.Update(ctx, env); err != nil {
		return fmt.Errorf("add finalizer to PreviewEnvironment %s: %w",
			client.ObjectKeyFromObject(env), err)
	}
	return nil
}

// controlledByEnvironment reports whether obj's controller reference names this
// environment, and it is deliberately the only place that question is answered.
// Both halves of the child's lifecycle ask it — ensureChildStack refuses to apply
// over an object it answers false for, and tearDownStack refuses to delete one —
// so the set bosun collects is exactly the set bosun created, and the two cannot
// drift into disagreeing about what "ours" means.
//
// The UID is the identity, not the name, for ADR-0028's reason: a name is reusable
// the moment an environment is deleted, so a reference matched by name would let a
// new environment adopt — and then collect — the stack its predecessor left
// behind.
func controlledByEnvironment(obj metav1.Object, env *platformv1alpha1.PreviewEnvironment) bool {
	ref := metav1.GetControllerOf(obj)
	return ref != nil && ref.UID == env.UID
}

// ensureChildStack applies the one child a preview environment owns and returns
// what that child says about itself.
//
// The read that precedes the apply is not the read-before-write the comment below
// rejects: it decides whether this environment may write to that name at all, not
// what to write. previewStackName makes a collision with another writer's stack
// improbable, and nothing more — ArgoCD delivers PaymentStacks of its own, and a
// human can name one anything. An apply under ForceOwnership over somebody else's
// stack would replace its spec and stamp bosun's controller reference onto it,
// after which teardown would collect it as its own. So an object at that name that
// this environment does not already control stops the pass with a plain error: no
// new event reason and no new condition (ADR-0010), because the ensureErr funnel in
// Reconcile already turns it into a Warning and a Ready=False.
//
// The child is applied on every pass, unconditionally, for the reason the other
// two controllers give: a server-side apply whose fields already match is a PATCH
// the API server resolves to a no-op, and reading first to decide would be
// re-implementing the comparison the API server owns, field manager by field
// manager. The write goes out under previewEnvironmentFieldManager with
// ForceOwnership, on ADR-0013's reasoning — re-asserting a field bosun claims *is*
// the drift correction this controller exists to perform.
//
// It goes out unstructured because bosun generates no apply configurations for its
// own API types (ADR-0022), exactly as the PaymentStack controller's own
// ManagedApp children do. The conversion is inlined rather than wrapped in a
// helper: there is one call site, and the helper would be one line long.
// DefaultUnstructuredConverter is also what keeps ADR-0022's three unstructured
// traps out of this file — it writes integers as int64, produces no nested
// map[string]string that runtime.DeepCopyJSON would panic on, renders the owner
// reference's types.UID as a string, and omits the zero Status, so bosun claims
// nothing desiredPaymentStack did not spell out.
//
// The conditions are read back off the *same* object the apply was handed: the
// client unmarshals the API server's whole response — status included — into it,
// so this is the live child. Reading a freshly built one would report every
// environment as having a child that says nothing, for ever. A nil result is that
// same "said nothing", which derivePreviewEnvironmentConditions reads as not
// ready.
func (r *PreviewEnvironmentReconciler) ensureChildStack(
	ctx context.Context,
	env *platformv1alpha1.PreviewEnvironment,
) ([]metav1.Condition, error) {
	name := previewStackName(env)

	// Served from the Owns() informer's cache, so it costs no round trip. A cache a
	// revision stale can only be wrong in the safe direction here: it may withhold an
	// apply for one pass, which the child's own watch event then retries.
	var existing platformv1alpha1.PaymentStack
	switch err := r.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: name}, &existing); {
	case apierrors.IsNotFound(err):
		// Nothing at that name: the apply below creates it, and creating is the one
		// case where there is no owner to check.
	case err != nil:
		return nil, fmt.Errorf("get the PaymentStack of PreviewEnvironment %s: %w",
			client.ObjectKeyFromObject(env), err)
	case !controlledByEnvironment(&existing, env):
		return nil, fmt.Errorf(
			"PaymentStack %s/%s already exists and is not controlled by PreviewEnvironment %s; refusing to adopt it",
			env.Namespace, name, env.Name)
	}

	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(desiredPaymentStack(env))
	if err != nil {
		return nil, fmt.Errorf("convert the PaymentStack of PreviewEnvironment %s to unstructured: %w",
			client.ObjectKeyFromObject(env), err)
	}
	child := &unstructured.Unstructured{Object: content}

	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(child),
		client.FieldOwner(previewEnvironmentFieldManager), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("ensure PaymentStack %s/%s: %w", env.Namespace, child.GetName(), err)
	}

	return unstructuredConditions(child), nil
}

// tearDownStack removes the stack the environment owns and reports whether the
// teardown finished. done is true only when nothing this environment owns is left
// in etcd *and* the finalizer is off (or the environment is already gone); done
// false with a nil error is a pass that is waiting, and the caller returns with
// the finalizer still on and asks for no requeue.
//
// One child, so there is no ordering problem to solve and none of ADR-0026's
// two-phase machinery: this is ADR-0016's single-pass teardown with a wait in it.
// The wait is the difference, and it is forced by the child rather than chosen: a
// PaymentStack carries bosun's own finalizer, so its DELETE only *starts* a
// teardown, and taking this environment's finalizer off in the same pass would
// make `kubectl delete previewenvironment` return while its stack, its
// ManagedApps, its Cluster and its Topics were all still terminating.
//
// Nothing is stored between passes. Every decision is made from what the API
// server says right now — there is no phase on the status to write (which ADR-0019
// forbids while terminating anyway) and no in-process state to lose on a restart —
// and NotFound is success throughout, which is what makes a re-entered teardown
// converge instead of wedging. The next pass needs no timer either: the Owns()
// watch delivers the child's own Delete event.
func (r *PreviewEnvironmentReconciler) tearDownStack(
	ctx context.Context,
	env *platformv1alpha1.PreviewEnvironment,
) (bool, error) {
	log := logf.FromContext(ctx)

	// The child's namespace is the environment's own and its name is derived by
	// previewStackName (see desiredPaymentStack), so a Get answers both of this
	// pass's questions at once: is the stack still there, and has the DELETE already
	// been issued for it. This read is served from the Owns() informer's cache, so it
	// costs no round trip.
	var stack platformv1alpha1.PaymentStack
	err := r.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: previewStackName(env)}, &stack)

	switch {
	case apierrors.IsNotFound(err):
		// Nothing owned: either the stack was never created, or an earlier pass's
		// DELETE has already run to completion. Fall through to the finalizer.
	case err != nil:
		// A child that could not be read is not a child known to be absent, so the
		// error stops this pass rather than being counted as progress — the same
		// distinction phase one of the PaymentStack teardown makes about its List.
		return false, fmt.Errorf("get the PaymentStack of PreviewEnvironment %s: %w",
			client.ObjectKeyFromObject(env), err)

	case !controlledByEnvironment(&stack, env):
		// Same name, different object: an environment deleted before its first
		// converge pass, or a PaymentStack somebody wrote by hand. The UID is the
		// identity here exactly as it is in the orphan reap next door (ADR-0028) —
		// this teardown must not delete an object it never created, and the controller
		// reference specifically, because reaping something bosun merely co-owns would
		// be deleting another operator's object. Fall through to the finalizer:
		// nothing here is ours to remove.
		//
		// ensureChildStack enforces the same predicate on the way in, which is what
		// makes this case rare rather than routine: an object bosun refused to apply
		// over never acquired the reference that would bring it here.

	case !stack.DeletionTimestamp.IsZero():
		// The DELETE has already been issued and the child is working through its own
		// teardown. A second one would be accepted and would narrate a removal on
		// every pass of the wait (ADR-0017), so this pass says nothing and waits; the
		// child's Delete event wakes the next one.
		return false, nil

	default:
		deleteErr := r.Delete(ctx, &stack)
		if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
			return false, fmt.Errorf("delete PaymentStack %s/%s: %w", env.Namespace, stack.Name, deleteErr)
		}
		if deleteErr == nil {
			// Narrated only on the pass that actually removed something, so the passes
			// spent waiting are as quiet as a converged reconcile. The child holds its
			// own finalizer, so this DELETE only *started* its teardown: the
			// environment's finalizer stays on, which is the whole point of having one.
			log.Info("Child deleted", "kind", "PaymentStack", "name", stack.Name)
			r.Recorder.Eventf(env, nil, corev1.EventTypeNormal, reasonDeleted, actionTearingDown,
				"Deleted PaymentStack %s", stack.Name)
			return false, nil
		}

		// NotFound, and here it is authoritative in a way the Get above was not: the
		// DELETE went to the API server, not to a cache that may be a revision stale.
		// The child is out of etcd, this pass removed nothing and has nothing to
		// announce, and the finalizer can come off below. (This is where the
		// PaymentStack teardown's phase one deliberately differs: it waits instead,
		// because it counted its living children *before* issuing any DELETE.)
	}

	controllerutil.RemoveFinalizer(env, previewEnvironmentFinalizer)
	if err := r.Update(ctx, env); err != nil {
		// NotFound is success, for the same reason it is on the delete above: the API
		// server only drops a deleting object once its *last* finalizer is off, so an
		// environment that is no longer there is proof bosun's is already gone —
		// removed by an earlier pass this one lagged behind. Classified on the raw
		// error, before any wrapping.
		if apierrors.IsNotFound(err) {
			return true, nil
		}

		// Every other rejection stays an error, Conflict included: a 409 says the
		// environment is still in etcd, so the next pass re-reads it and converges from
		// whatever it finds.
		return false, fmt.Errorf("remove finalizer from PreviewEnvironment %s: %w",
			client.ObjectKeyFromObject(env), err)
	}

	return true, nil
}

// SetupWithManager registers the controller with mgr.
//
// One Owns(), for the one child, and both kinds are bosun's own Go types — so
// unlike the PaymentStack controller's third-party children this watch costs
// nothing at start-up and requires no CRD beyond the two `make dev-install`
// already applies (ADR-0022's RESTMapper problem does not arise for a typed
// kind).
//
// That watch carries every wake-up this controller needs except one. A child
// whose status moves, and a child whose deletion completes, both arrive here; what
// does not is the passage of time, which is why Reconcile returns a RequeueAfter
// timed to the TTL and to nothing else.
func (r *PreviewEnvironmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.PreviewEnvironment{}).
		Owns(&platformv1alpha1.PaymentStack{}).
		Complete(r)
}
