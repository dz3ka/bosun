// Package controller reconciles ManagedApp objects into the Deployment and
// Service that run the application. This file holds the pure half of that work:
// what the owned objects should look like, and what the CR's status should say
// about them. Nothing here talks to an API server, so all of it is testable
// without a control plane.
package controller

import (
	"encoding/json"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// Reasons for the conditions this package derives. They are unexported because
// nothing outside the controller matches on a reason yet; promote them to the
// API package on the day a client does, since that is the day they become
// API surface rather than this file's vocabulary.
const (
	reasonAvailable         = "Available"
	reasonRolloutInProgress = "RolloutInProgress"
	reasonReconcileFailed   = "ReconcileFailed"
)

const (
	// The CRD defaults both of these server-side, so a ManagedApp read from the
	// API server always has them set. They are restated here for the objects a
	// test or a cache miss hands us with the pointers still nil, and must track
	// the +kubebuilder:default markers in api/v1alpha1/managedapp_types.go.
	defaultReplicas int32 = 1
	defaultPort     int32 = 8080

	// containerName is a constant rather than the CR's name: container names must
	// be DNS-1123 *labels*, while a ManagedApp's name is a DNS-1123 *subdomain*
	// and may legally contain dots. Naming the container after the CR would make
	// "checkout.eu" a rejected pod spec.
	containerName = "app"

	// managedByLabelValue marks every object bosun owns. It is part of the
	// Deployment's selector, which is immutable after creation — changing this
	// string orphans every existing Deployment.
	managedByLabelValue = "bosun"
)

// selectorLabels returns the labels identifying the objects owned by app. The
// same set goes on the Deployment's selector, its pod template and the Service's
// selector, so it must stay stable for the life of the object: a Deployment's
// .spec.selector cannot be changed after creation.
//
// Each call returns a fresh map, so the caller can hand different copies to
// fields that must not alias one another.
func selectorLabels(app *platformv1alpha1.ManagedApp) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       app.Name,
		"app.kubernetes.io/managed-by": managedByLabelValue,
	}
}

// desiredPort returns the port the container listens on and the Service
// publishes, falling back to the CRD's default when the pointer is nil.
func desiredPort(app *platformv1alpha1.ManagedApp) int32 {
	if app.Spec.Port == nil {
		return defaultPort
	}
	return *app.Spec.Port
}

// desiredDeployment builds the server-side apply request for the Deployment: not
// a whole object, but the exact set of fields bosun claims ownership of. Under
// SSA every field present here is recorded against bosun's field manager and
// force-owned on the next apply, and every field *absent* here is left to
// whoever else set it — the API server's defaulters, a human, a mesh injector.
// Omission is therefore a correctness property, not tidiness: an accidental zero
// value (an empty resources block, a spelled-out strategy) is a field bosun
// takes over forever, silently.
//
// The claim is identical to setDeploymentSpec's on scalars — the two identifying
// labels, replicas, the selector, and the container's name, image and port — and
// deliberately *narrower* on list membership and pod-template labels:
//
//   - containers and containers[].ports are listType=map, keyed by name and by
//     (containerPort, protocol). Bosun claims the entries it names and no
//     others, so a sidecar injected by a mesh now survives a reconcile, where
//     setDeploymentSpec truncated the container slice to one element.
//   - the pod template's labels merge key by key instead of being assigned
//     wholesale, so labels a third party stamps on the template survive too.
//
// Narrowing the claim is the point of the milestone, not a side effect: bosun
// asserts what it configures and stops asserting the shape of everything around
// it.
//
// containers[].ports is therefore claimed entry by entry and never exclusively,
// unlike the Service's port list, which pruneServicePorts does claim whole. The
// consequence is deliberate and worth stating plainly: a container port changed
// by another manager is *not* corrected — bosun's entry comes back beside the
// foreign one and both persist. The asymmetry is the API's own validation, not a
// judgement call. ServicePort.Name is optional only while a Service defines a
// single port (k8s.io/api@v0.36.0/core/v1/types.go:6235), so a second Service
// port wedges every later reconcile on "spec.ports[N].name: Required value";
// ContainerPort.Name is unconditionally +optional (types.go:2353-2357), so a
// stray extra containerPort leaves a valid Deployment that keeps reconciling
// green. Nothing bosun writes resolves through it either — the Service targets
// the port by number (intstr.FromInt32), never by name. Re-open the question for
// the first consumer that resolves a container port: a named targetPort, a probe
// or metrics scraper addressing a port by name, or an HPA reading one.
//
// protocol on the container port is spelled out rather than left to server
// defaulting because it is half the list-map key, so it is what makes the entry
// bosun writes the entry bosun later matches on. Note what that reasoning does
// *not* claim: omitting it was measured NOT to churn the resourceVersion, so the
// steady-state no-write property is not the thing standing guard here. What
// catches a dropped protocol is the golden whole-document test — confirmed by
// mutating the field and watching that test, and only that test, fail.
func desiredDeployment(app *platformv1alpha1.ManagedApp) *appsv1ac.DeploymentApplyConfiguration {
	replicas := defaultReplicas
	if app.Spec.Replicas != nil {
		// Not `if *app.Spec.Replicas > 0`: zero is a legal desired state — scale
		// to nothing without deleting the configuration.
		replicas = *app.Spec.Replicas
	}

	// The generated constructor sets name, namespace, kind and apiVersion.
	// Server-side apply rejects a request without the last two: the request body
	// is the object's identity, and there is no typed struct behind it to infer
	// them from.
	return appsv1ac.Deployment(app.Name, app.Namespace).
		WithLabels(selectorLabels(app)).
		WithOwnerReferences(ownerReference(app)).
		WithSpec(appsv1ac.DeploymentSpec().
			WithReplicas(replicas).
			WithSelector(metav1ac.LabelSelector().
				WithMatchLabels(selectorLabels(app))).
			WithTemplate(corev1ac.PodTemplateSpec().
				WithLabels(selectorLabels(app)).
				WithSpec(corev1ac.PodSpec().
					WithContainers(corev1ac.Container().
						WithName(containerName).
						WithImage(app.Spec.Image).
						WithPorts(corev1ac.ContainerPort().
							WithContainerPort(desiredPort(app)).
							WithProtocol(corev1.ProtocolTCP))))))
}

// desiredService builds the server-side apply request for the Service, claiming
// the two identifying labels, the selector, and one named-by-key port.
//
// Nothing here mentions spec.type or clusterIP, and that is what makes the
// ClusterIP problem disappear rather than be worked around: a field bosun never
// claims is a field the API server assigns and keeps, so there is no immutable
// field to accidentally blank. setServiceSpec had to reach past those fields by
// hand; this request simply does not describe them.
//
// spec.ports is listType=map keyed by (port, protocol), and protocol is spelled
// out because it is half of that key. The list is the one place bosun does *not*
// stop at claiming its own entry: a second port added by someone else does not
// survive, because pruneServicePorts asserts the whole list immediately before
// this apply. That is not a failure to narrow the claim but the API's own
// validation forcing the issue — a two-port Service requires a name on every
// port, so a shared list wedges every later reconcile. See pruneServicePorts for
// why server-side apply cannot evict the foreign entry on its own.
func desiredService(app *platformv1alpha1.ManagedApp) *corev1ac.ServiceApplyConfiguration {
	return corev1ac.Service(app.Name, app.Namespace).
		WithLabels(selectorLabels(app)).
		WithOwnerReferences(ownerReference(app)).
		WithSpec(corev1ac.ServiceSpec().
			WithSelector(selectorLabels(app)).
			WithPorts(corev1ac.ServicePort().
				WithPort(desiredPort(app)).
				WithTargetPort(intstr.FromInt32(desiredPort(app))).
				WithProtocol(corev1.ProtocolTCP)))
}

// servicePortsNeedPrune reports whether the live Service's port list holds
// anything other than the single entry desiredService applies — which is the one
// piece of drift server-side apply cannot undo on its own.
//
// spec.ports is listType=map keyed by (port, protocol), and an applier owns only
// the keys it names. So when someone with an Update-operation manager — a
// `kubectl edit svc` — moves the port *number*, bosun's key stops existing:
// structured-merge-diff prunes only entries in the applier's own previous set
// (merge/update.go prune) and then adds back anything an Update manager owns
// (addBackDanglingItems). Bosun's next apply therefore *adds its port back*
// beside the edited one, and a multi-port Service requires a name on every port
// — so from that moment every reconcile fails validation with
// "spec.ports[0].name: Required value". Force-ownership cannot rescue this
// either: replaying the live list verbatim modifies nothing, so there is no
// conflict for force to resolve.
//
// Hence the exclusive claim: when this returns true the caller replaces the list
// wholesale with servicePortsPrunePatch before applying.
//
// Only the list-map key is compared. targetPort is a non-key field bosun owns
// and the apply corrects in the same pass, so including it would fire an extra
// write on drift that needs none.
//
// The rest of the entry is a known, documented gap rather than the same argument:
// name, nodePort and appProtocol are fields desiredService never sets, so bosun
// never owns them and the apply cannot remove them. A foreign name on this port
// therefore does not trigger a prune and is permanent — which disarms the
// self-enforcing unnamed claim servicePortsPrunePatch describes below — and a
// prune against a type: NodePort Service reallocates the node port. Both are M2
// non-claims recorded in the README; re-open when bosun claims Service.type or
// names its port.
//
// live must be non-nil: a Service that does not exist yet has no foreign ports
// to displace, and the apply creates it with exactly this list.
func servicePortsNeedPrune(live *corev1.Service, app *platformv1alpha1.ManagedApp) bool {
	if len(live.Spec.Ports) != 1 {
		return true
	}

	port := live.Spec.Ports[0]

	// Protocol is compared literally rather than treating "" as TCP: the API
	// server defaults it, so an unset protocol on a live object means the entry
	// did not come from the API server and its identity is not knowable here.
	return port.Port != desiredPort(app) || port.Protocol != corev1.ProtocolTCP
}

// servicePortsPrunePatch builds the strategic-merge patch that replaces the live
// Service's port list with the single port bosun publishes, discarding whatever
// else is in it.
//
// The `$patch: replace` element is the entire mechanism. Without it a strategic
// merge of a list-map merges bosun's entry alongside the existing ones — exactly
// the two-port Service servicePortsNeedPrune exists to detect. It is issued as a
// plain patch rather than through the apply request because server-side apply
// has no way to express "this list is mine and nothing else belongs in it".
//
// The entry is deliberately unnamed. With the list claimed exclusively a name
// buys no validity, and leaving it out makes the claim self-enforcing: a Service
// with two ports needs a name on both, so the API server rejects a foreign apply
// that tries to add a second one at the source instead of after the fact.
//
// The body is marshalled from Go values rather than formatted as a string so the
// port number cannot produce malformed JSON, and mirrors desiredService field
// for field — the prune and the apply must never disagree on the number, or the
// two requests would hand the list back and forth on every reconcile.
func servicePortsPrunePatch(app *platformv1alpha1.ManagedApp) ([]byte, error) {
	port := desiredPort(app)

	patch := map[string]any{
		"spec": map[string]any{
			"ports": []any{
				map[string]any{"$patch": "replace"},
				map[string]any{
					"port":       port,
					"protocol":   corev1.ProtocolTCP,
					"targetPort": port,
				},
			},
		},
	}

	raw, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("marshal the Service port prune patch for %s/%s: %w", app.Namespace, app.Name, err)
	}

	return raw, nil
}

// ownerReference names app as the controlling owner of the objects it is stamped
// onto, field for field as controllerutil.SetControllerReference wrote it in M1.
// Controller marks this as *the* owner reference, which is what
// controller-runtime's Owns() watch maps a Deployment event back through;
// BlockOwnerDeletion keeps the CR alive until its owned objects have been
// reaped.
//
// The GroupVersionKind is built at the call site instead of taken from a scheme,
// which is what keeps this file cluster-free: the alternative,
// SetControllerReference, needs a *runtime.Scheme and returns an error, and
// neither buys anything for a single kind this package already imports.
func ownerReference(app *platformv1alpha1.ManagedApp) *metav1ac.OwnerReferenceApplyConfiguration {
	gvk := platformv1alpha1.SchemeGroupVersion.WithKind("ManagedApp")

	return metav1ac.OwnerReference().
		WithAPIVersion(gvk.GroupVersion().String()).
		WithKind(gvk.Kind).
		WithName(app.Name).
		// The garbage collector resolves an owner by UID, not by name: an owner
		// reference carrying the wrong one points at nothing and its objects are
		// never reaped.
		WithUID(app.UID).
		WithController(true).
		WithBlockOwnerDeletion(true)
}

// deploymentFromApplyResult converts the apply configuration the API server
// filled in on the way back — typedClient.Apply unmarshals the whole response
// object, status and all, into the configuration it was handed — into the typed
// Deployment that deriveConditions reads.
//
// A JSON round-trip rather than a field-by-field copier on purpose: the two
// types are generated from the same OpenAPI schema with the same JSON tags, so
// the marshaller already knows every field. A hand-written copier would have to
// be extended every time a status field starts mattering, and would silently
// drop the one nobody remembered.
func deploymentFromApplyResult(ac *appsv1ac.DeploymentApplyConfiguration) (*appsv1.Deployment, error) {
	raw, err := json.Marshal(ac)
	if err != nil {
		return nil, fmt.Errorf("marshal the applied Deployment: %w", err)
	}

	dep := &appsv1.Deployment{}
	if err := json.Unmarshal(raw, dep); err != nil {
		return nil, fmt.Errorf("unmarshal the applied Deployment: %w", err)
	}

	return dep, nil
}

// deriveConditions maps the observed Deployment onto the Ready and Progressing
// conditions of app. A non-nil ensureErr means the reconcile could not put the
// owned objects in place, and dep may then be nil; when ensureErr is nil, dep
// must be the Deployment that was ensured.
//
// The two conditions read different fields of the same status because they
// answer different questions.
//
// Ready is availability and nothing else — how many replicas are serving
// traffic, whatever pod template they run. It deliberately ignores whether a
// rollout is outstanding, including the case where the Deployment has not even
// observed the new spec yet: the old ReplicaSet keeps serving across a spec
// edit, so a Ready that dipped False there would flap on every routine GitOps
// sync and trip `kubectl wait --for=condition=Ready` on a workload that never
// stopped working.
//
// Progressing adds the two replica counts that describe the rollout itself,
// which is what `kubectl rollout status` compares:
//
//   - updatedReplicas < desired — not every new-template pod exists yet;
//   - replicas > updatedReplicas — old-template pods have not been retired yet.
//
// Both are needed. updatedReplicas counts pods that *exist* with the current
// template, not pods that work, so at one replica — where maxSurge 25% rounds up
// to one and maxUnavailable rounds down to zero — the new pod is created
// immediately and updatedReplicas reaches the desired count within milliseconds
// even when that pod can never start. A wedged rollout then sits at
// replicas=2, updatedReplicas=1, availableReplicas=1 against desired=1, and only
// the second check sees it. The first check is just as necessary: during a
// scale-down every remaining pod carries the current template, so replicas and
// updatedReplicas move down together and the second check stays false.
//
// Progressing=True says only that a rollout has not finished, not that it is
// stuck: telling those apart needs the Deployment's own
// ProgressDeadlineExceeded condition, which is deliberately left to a later
// milestone.
//
// The returned conditions carry ObservedGeneration and a reason, but no
// LastTransitionTime: the caller applies them with meta.SetStatusCondition,
// which owns that field and only advances it when the status actually flips.
func deriveConditions(
	app *platformv1alpha1.ManagedApp,
	dep *appsv1.Deployment,
	ensureErr error,
) []metav1.Condition {
	ready := metav1.Condition{Type: platformv1alpha1.ConditionReady, ObservedGeneration: app.Generation}
	progressing := metav1.Condition{Type: platformv1alpha1.ConditionProgressing, ObservedGeneration: app.Generation}

	if ensureErr != nil {
		// Not progressing either: nothing is converging, because the write that
		// would start the convergence is what failed.
		message := fmt.Sprintf("failed to ensure the Deployment and Service: %v", ensureErr)
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonReconcileFailed, message
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionFalse, reasonReconcileFailed, message
		return []metav1.Condition{ready, progressing}
	}

	// The in-cluster spec, not the CR's: during a scale-down it is what the
	// rollout is actually converging to, and it is what availableReplicas is
	// reported against. Nil-guarded for objects the API server never defaulted.
	desired := defaultReplicas
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}

	// Ready, from availability alone, in every branch below.
	availability := fmt.Sprintf("%d/%d replicas available", dep.Status.AvailableReplicas, desired)
	if dep.Status.AvailableReplicas >= desired {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionTrue, reasonAvailable, availability
	} else {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonRolloutInProgress, availability
	}

	switch {
	case dep.Status.ObservedGeneration < dep.Generation:
		// The Deployment controller has not looked at this spec yet, so its
		// replica counts still describe the previous one — which is why the
		// message says that rather than quoting counts of the wrong generation.
		progressing.Status, progressing.Reason = metav1.ConditionTrue, reasonRolloutInProgress
		progressing.Message = fmt.Sprintf("Deployment %s/%s has not observed generation %d yet (last observed %d)",
			dep.Namespace, dep.Name, dep.Generation, dep.Status.ObservedGeneration)
	case dep.Status.AvailableReplicas < desired:
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionTrue, reasonRolloutInProgress, availability
	case dep.Status.UpdatedReplicas < desired || dep.Status.Replicas > dep.Status.UpdatedReplicas:
		// Every replica is serving, but the rollout is not done: either the new
		// pods do not all exist yet, or the old ones are still running alongside
		// them. Ready stays True on purpose — a pod really is serving traffic.
		progressing.Status, progressing.Reason = metav1.ConditionTrue, reasonRolloutInProgress
		progressing.Message = fmt.Sprintf(
			"%d/%d replicas updated to the current pod template, %d running in total (%s)",
			dep.Status.UpdatedReplicas, desired, dep.Status.Replicas, availability)
	default:
		// Includes desired 0: an app scaled to nothing is in its desired state,
		// not perpetually progressing towards it.
		progressing.Status, progressing.Reason, progressing.Message = metav1.ConditionFalse, reasonAvailable, availability
	}

	return []metav1.Condition{ready, progressing}
}
