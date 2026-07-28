// Package controller reconciles ManagedApp objects into the Deployment and
// Service that run the application. This file holds the pure half of that work:
// what the owned objects should look like, and what the CR's status should say
// about them. Nothing here talks to an API server, so all of it is testable
// without a control plane.
package controller

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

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

// setOwnedObjectLabels stamps the same labels onto the owned object's *own*
// metadata, because a label selector matches metadata.labels and nothing else:
// without them `kubectl get deploy,svc -l app.kubernetes.io/managed-by=bosun`
// returns nothing and the operator's fleet cannot be enumerated.
//
// Key by key, never a wholesale assignment of the map. Argo, Helm and kubectl
// all stamp labels onto objects they touch, and replacing the map would delete
// theirs on every reconcile — a write-fight with whoever put them there, and the
// end of the "no write on an unchanged reconcile" guarantee.
func setOwnedObjectLabels(app *platformv1alpha1.ManagedApp, obj metav1.Object) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	for key, value := range selectorLabels(app) {
		labels[key] = value
	}
	obj.SetLabels(labels)
}

// desiredPort returns the port the container listens on and the Service
// publishes, falling back to the CRD's default when the pointer is nil.
func desiredPort(app *platformv1alpha1.ManagedApp) int32 {
	if app.Spec.Port == nil {
		return defaultPort
	}
	return *app.Spec.Port
}

// setDeploymentSpec writes the fields bosun asserts onto dep and touches nothing
// else. Those fields are exactly: the two identifying labels on metadata, the
// selector and the pod template labels, spec.replicas, and the first container's
// name, image and ports. It is written for use inside a
// controllerutil.CreateOrUpdate mutate function, so dep is either a bare object
// being created or the live one read from the cluster; in the second case every
// field the API server defaulted and bosun does not assert must survive, or
// CreateOrUpdate would issue a write on every reconcile.
func setDeploymentSpec(app *platformv1alpha1.ManagedApp, dep *appsv1.Deployment) {
	setOwnedObjectLabels(app, dep)

	replicas := defaultReplicas
	if app.Spec.Replicas != nil {
		// Not `if *app.Spec.Replicas > 0`: zero is a legal desired state — scale
		// to nothing without deleting the configuration.
		replicas = *app.Spec.Replicas
	}
	dep.Spec.Replicas = &replicas

	// Two calls, not one shared map: the selector and the pod template labels
	// must compare equal but must not be the same map, or a later edit to one
	// would silently rewrite the other.
	dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: selectorLabels(app)}
	dep.Spec.Template.Labels = selectorLabels(app)

	// Mutate the container in place rather than replacing the slice: on an update
	// the live container carries fields the API server defaulted
	// (imagePullPolicy, terminationMessagePath, …), and overwriting them with
	// zero values makes every reconcile a write. Truncating to one element is the
	// one structural claim bosun makes about the list — a ManagedApp is one
	// container — but within that container only name, image and ports are
	// asserted. Anything else a third party writes there (command, args, env,
	// resources, volume mounts) is left as found, and survives every reconcile.
	// Reverting those needs per-field ownership, which is what server-side apply
	// gives us in M2; a hand-rolled list of fields to zero would be the wrong
	// mechanism and would be deleted again next milestone.
	if len(dep.Spec.Template.Spec.Containers) == 0 {
		dep.Spec.Template.Spec.Containers = []corev1.Container{{}}
	}
	dep.Spec.Template.Spec.Containers = dep.Spec.Template.Spec.Containers[:1]

	container := &dep.Spec.Template.Spec.Containers[0]
	container.Name = containerName
	container.Image = app.Spec.Image
	container.Ports = []corev1.ContainerPort{{
		ContainerPort: desiredPort(app),
		// Spelled out because the API server defaults it to TCP: leaving it empty
		// would make the object we build differ from the one we read back.
		Protocol: corev1.ProtocolTCP,
	}}
}

// setServiceSpec writes the fields bosun asserts onto svc, field by field: the
// two identifying labels on metadata, the selector, and the first port's port,
// targetPort and protocol.
//
// Assigning a whole corev1.ServiceSpec instead would wipe ClusterIP — which the
// API server assigns and treats as immutable — and every update would then be
// rejected as a change to an immutable field, on every reconcile, forever. For
// the same reason .spec.type is left alone: the server defaults it to ClusterIP.
func setServiceSpec(app *platformv1alpha1.ManagedApp, svc *corev1.Service) {
	setOwnedObjectLabels(app, svc)

	svc.Spec.Selector = selectorLabels(app)

	if len(svc.Spec.Ports) == 0 {
		svc.Spec.Ports = []corev1.ServicePort{{}}
	}
	svc.Spec.Ports = svc.Spec.Ports[:1]

	port := &svc.Spec.Ports[0]
	port.Port = desiredPort(app)
	port.TargetPort = intstr.FromInt32(desiredPort(app))
	port.Protocol = corev1.ProtocolTCP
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
