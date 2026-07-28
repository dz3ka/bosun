package controller

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// int32Ptr exists because Spec.Replicas and DeploymentSpec.Replicas are *int32:
// the pointer is what distinguishes "unset, apply the default" from an explicit
// zero, and both halves are under test here.
func int32Ptr(n int32) *int32 { return &n }

// sampleApp returns a ManagedApp shaped like one read back from the API server:
// the optional spec fields are populated, because the CRD's defaults mean the
// server populates them. Generation is deliberately not 0 or 1 so that a
// condition carrying the wrong ObservedGeneration cannot pass by coincidence.
func sampleApp() *platformv1alpha1.ManagedApp {
	return &platformv1alpha1.ManagedApp{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "checkout",
			Namespace:  "default",
			Generation: 7,
		},
		Spec: platformv1alpha1.ManagedAppSpec{
			Image:    "nginx:1.27",
			Replicas: int32Ptr(3),
			Port:     int32Ptr(9090),
		},
	}
}

// deployment builds the Deployment as the API server reports one: the pair
// (metadata.generation, status.observedGeneration) is what says whether the
// rollout has even started on the current spec, and status.availableReplicas is
// measured against the *in-cluster* spec.replicas, not against the CR's.
//
// The three replica counts are three different questions about the same pods.
// replicas is status.replicas — how many pods exist, of any template. updated is
// status.updatedReplicas — how many of those run the *current* pod template.
// available is status.availableReplicas — how many are serving traffic. A
// rolling update moves them apart in both directions: an old ReplicaSet can keep
// every replica available while none is updated, and a surging new ReplicaSet
// can have every desired replica updated while the old pods are still running.
func deployment(
	generation, observedGeneration int64,
	specReplicas *int32,
	replicas, available, updated int32,
) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "checkout",
			Namespace:  "default",
			Generation: generation,
		},
		Spec: appsv1.DeploymentSpec{Replicas: specReplicas},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: observedGeneration,
			Replicas:           replicas,
			AvailableReplicas:  available,
			UpdatedReplicas:    updated,
		},
	}
}

func conditionByType(t *testing.T, conditions []metav1.Condition, condType string) metav1.Condition {
	t.Helper()
	for _, condition := range conditions {
		if condition.Type == condType {
			return condition
		}
	}
	t.Fatalf("conditions %+v contain no %q condition, want one", conditions, condType)
	return metav1.Condition{}
}

// checkCondition asserts everything the API server or a client cares about:
// Reason is schema-required (minLength 1, pattern-constrained) and Message is
// what `kubectl describe` prints, so an empty one is a defect, not cosmetics.
func checkCondition(
	t *testing.T,
	condition metav1.Condition,
	wantStatus metav1.ConditionStatus,
	wantReason string,
	wantObservedGeneration int64,
) {
	t.Helper()
	if condition.Status != wantStatus {
		t.Errorf("%s status = %v, want %v", condition.Type, condition.Status, wantStatus)
	}
	if condition.Reason != wantReason {
		t.Errorf("%s reason = %q, want %q", condition.Type, condition.Reason, wantReason)
	}
	if condition.ObservedGeneration != wantObservedGeneration {
		t.Errorf("%s observedGeneration = %d, want %d", condition.Type, condition.ObservedGeneration, wantObservedGeneration)
	}
	if condition.Message == "" {
		t.Errorf("%s message = %q, want a diagnostic message", condition.Type, condition.Message)
	}
}

func TestDeriveConditions(t *testing.T) {
	errEnsure := errors.New("deployments.apps \"checkout\" is forbidden")

	// The reasons are per condition, not shared: Ready answers "is it serving?"
	// and Progressing answers "is a rollout outstanding?", and a rolling update
	// behind a healthy ReplicaSet is exactly the case where the two disagree.
	tests := []struct {
		name                  string
		dep                   *appsv1.Deployment
		ensureErr             error
		wantReady             metav1.ConditionStatus
		wantReadyReason       string
		wantProgressing       metav1.ConditionStatus
		wantProgressingReason string
	}{
		{
			name:                  "ensure failed before the Deployment existed",
			dep:                   nil,
			ensureErr:             errEnsure,
			wantReady:             metav1.ConditionFalse,
			wantReadyReason:       reasonReconcileFailed,
			wantProgressing:       metav1.ConditionFalse,
			wantProgressingReason: reasonReconcileFailed,
		},
		{
			name:                  "ensure error outranks a fully available Deployment",
			dep:                   deployment(4, 4, int32Ptr(3), 3, 3, 3),
			ensureErr:             errEnsure,
			wantReady:             metav1.ConditionFalse,
			wantReadyReason:       reasonReconcileFailed,
			wantProgressing:       metav1.ConditionFalse,
			wantProgressingReason: reasonReconcileFailed,
		},
		{
			// The routine GitOps sync: the spec was edited, the Deployment
			// controller has not looked at it yet, and the old ReplicaSet is still
			// serving every replica. Ready must stay True — a Ready that flaps False
			// on every edit trips `kubectl wait --for=condition=Ready` and every
			// alert built on it, for a workload that never stopped serving.
			name:                  "stale observedGeneration behind a fully available old ReplicaSet",
			dep:                   deployment(5, 4, int32Ptr(3), 3, 3, 3),
			ensureErr:             nil,
			wantReady:             metav1.ConditionTrue,
			wantReadyReason:       reasonAvailable,
			wantProgressing:       metav1.ConditionTrue,
			wantProgressingReason: reasonRolloutInProgress,
		},
		{
			name:                  "stale observedGeneration while replicas are unavailable",
			dep:                   deployment(5, 4, int32Ptr(3), 1, 1, 1),
			ensureErr:             nil,
			wantReady:             metav1.ConditionFalse,
			wantReadyReason:       reasonRolloutInProgress,
			wantProgressing:       metav1.ConditionTrue,
			wantProgressingReason: reasonRolloutInProgress,
		},
		{
			name:                  "fewer replicas available than the Deployment wants",
			dep:                   deployment(4, 4, int32Ptr(3), 1, 1, 1),
			ensureErr:             nil,
			wantReady:             metav1.ConditionFalse,
			wantReadyReason:       reasonRolloutInProgress,
			wantProgressing:       metav1.ConditionTrue,
			wantProgressingReason: reasonRolloutInProgress,
		},
		{
			// The kind acceptance run: spec.image was pointed at a tag that does not
			// exist, the new pod sits in ImagePullBackOff, and maxUnavailable 25% of
			// one replica rounds to zero — so the old pod keeps serving and
			// availableReplicas never dips. A Progressing derived from availability
			// alone reports "Available" while the new revision is wedged.
			name:                  "a new revision is outstanding behind a fully available old one",
			dep:                   deployment(5, 5, int32Ptr(1), 1, 1, 0),
			ensureErr:             nil,
			wantReady:             metav1.ConditionTrue,
			wantReadyReason:       reasonAvailable,
			wantProgressing:       metav1.ConditionTrue,
			wantProgressingReason: reasonRolloutInProgress,
		},
		{
			// The steady state the same wedged rollout actually settles into, and
			// the one updatedReplicas alone cannot see: maxSurge 25% of one replica
			// rounds *up*, so the new ReplicaSet creates its pod immediately and
			// updatedReplicas reaches the desired count within milliseconds while
			// the old pod is still running and still the only one available.
			// updatedReplicas counts pods that exist with the current template, not
			// pods that work.
			name:                  "the new pod exists but the old one has not been retired",
			dep:                   deployment(5, 5, int32Ptr(1), 2, 1, 1),
			ensureErr:             nil,
			wantReady:             metav1.ConditionTrue,
			wantReadyReason:       reasonAvailable,
			wantProgressing:       metav1.ConditionTrue,
			wantProgressingReason: reasonRolloutInProgress,
		},
		{
			name:                  "some replicas already updated, the rest still on the old template",
			dep:                   deployment(5, 5, int32Ptr(3), 3, 3, 2),
			ensureErr:             nil,
			wantReady:             metav1.ConditionTrue,
			wantReadyReason:       reasonAvailable,
			wantProgressing:       metav1.ConditionTrue,
			wantProgressingReason: reasonRolloutInProgress,
		},
		{
			name:                  "every desired replica is available and on the current template",
			dep:                   deployment(4, 4, int32Ptr(3), 3, 3, 3),
			ensureErr:             nil,
			wantReady:             metav1.ConditionTrue,
			wantReadyReason:       reasonAvailable,
			wantProgressing:       metav1.ConditionFalse,
			wantProgressingReason: reasonAvailable,
		},
		{
			name:                  "scaled to zero is ready, not perpetually progressing",
			dep:                   deployment(4, 4, int32Ptr(0), 0, 0, 0),
			ensureErr:             nil,
			wantReady:             metav1.ConditionTrue,
			wantReadyReason:       reasonAvailable,
			wantProgressing:       metav1.ConditionFalse,
			wantProgressingReason: reasonAvailable,
		},
		{
			// A scale-down is not a template change: every pod still running carries
			// the current template, so replicas and updatedReplicas move down
			// together and nothing is outstanding. This is the case that stops
			// "replicas > updatedReplicas" from reading a drain as a rollout.
			name:                  "more replicas available than desired during a scale-down",
			dep:                   deployment(5, 5, int32Ptr(1), 3, 3, 3),
			ensureErr:             nil,
			wantReady:             metav1.ConditionTrue,
			wantReadyReason:       reasonAvailable,
			wantProgressing:       metav1.ConditionFalse,
			wantProgressingReason: reasonAvailable,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := sampleApp()

			got := deriveConditions(app, tc.dep, tc.ensureErr)

			if len(got) != 2 {
				t.Fatalf("condition count = %d, want 2", len(got))
			}
			checkCondition(t, conditionByType(t, got, platformv1alpha1.ConditionReady),
				tc.wantReady, tc.wantReadyReason, app.Generation)
			checkCondition(t, conditionByType(t, got, platformv1alpha1.ConditionProgressing),
				tc.wantProgressing, tc.wantProgressingReason, app.Generation)
		})
	}
}

// A hand-built Deployment — the kind a unit test or a cache miss produces — can
// carry a nil Spec.Replicas even though the API server always defaults it to 1.
func TestDeriveConditionsTreatsNilDeploymentReplicasAsOne(t *testing.T) {
	tests := []struct {
		name      string
		available int32
		wantReady metav1.ConditionStatus
	}{
		{name: "no replica available yet", available: 0, wantReady: metav1.ConditionFalse},
		{name: "the single default replica is available", available: 1, wantReady: metav1.ConditionTrue},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := sampleApp()

			got := deriveConditions(app, deployment(4, 4, nil, tc.available, tc.available, tc.available), nil)

			ready := conditionByType(t, got, platformv1alpha1.ConditionReady)
			if ready.Status != tc.wantReady {
				t.Errorf("Ready status = %v, want %v", ready.Status, tc.wantReady)
			}
		})
	}
}

// The message is the only place the operator explains itself to `kubectl
// describe`, so the failing case must carry the underlying error's text.
func TestDeriveConditionsReportsTheEnsureError(t *testing.T) {
	errEnsure := errors.New("connection refused")

	got := deriveConditions(sampleApp(), nil, errEnsure)

	ready := conditionByType(t, got, platformv1alpha1.ConditionReady)
	if !strings.Contains(ready.Message, errEnsure.Error()) {
		t.Errorf("Ready message = %q, want it to contain %q", ready.Message, errEnsure.Error())
	}
}

// The whole point of the updatedReplicas branch is that `kubectl describe` says
// something a Ready=True app's operator would not otherwise learn, so the
// message has to name the template count and not just repeat availability.
func TestDeriveConditionsReportsTheOutstandingRollout(t *testing.T) {
	got := deriveConditions(sampleApp(), deployment(5, 5, int32Ptr(3), 3, 3, 1), nil)

	progressing := conditionByType(t, got, platformv1alpha1.ConditionProgressing)
	for _, want := range []string{"1/3 replicas updated", "3/3 replicas available"} {
		if !strings.Contains(progressing.Message, want) {
			t.Errorf("Progressing message = %q, want it to contain %q", progressing.Message, want)
		}
	}
}

func TestDesiredPort(t *testing.T) {
	tests := []struct {
		name string
		port *int32
		want int32
	}{
		{name: "unset falls back to the CRD default", port: nil, want: 8080},
		{name: "explicit port is used as given", port: int32Ptr(3000), want: 3000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := sampleApp()
			app.Spec.Port = tc.port

			if got := desiredPort(app); got != tc.want {
				t.Errorf("desiredPort() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestSetDeploymentSpecReplicas(t *testing.T) {
	tests := []struct {
		name     string
		replicas *int32
		want     int32
	}{
		{name: "unset falls back to the CRD default", replicas: nil, want: 1},
		{name: "explicit zero scales to nothing", replicas: int32Ptr(0), want: 0},
		{name: "explicit count is used as given", replicas: int32Ptr(3), want: 3},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := sampleApp()
			app.Spec.Replicas = tc.replicas
			dep := &appsv1.Deployment{}

			setDeploymentSpec(app, dep)

			if dep.Spec.Replicas == nil {
				t.Fatalf("dep.Spec.Replicas = nil, want %d", tc.want)
			}
			if *dep.Spec.Replicas != tc.want {
				t.Errorf("dep.Spec.Replicas = %d, want %d", *dep.Spec.Replicas, tc.want)
			}
		})
	}
}

func TestSetDeploymentSpecPodTemplate(t *testing.T) {
	app := sampleApp()
	dep := &appsv1.Deployment{}

	setDeploymentSpec(app, dep)

	if len(dep.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("container count = %d, want 1", len(dep.Spec.Template.Spec.Containers))
	}
	container := dep.Spec.Template.Spec.Containers[0]
	// Not the CR name: container names must be DNS-1123 labels, and a CR name
	// may legally contain dots.
	if container.Name != "app" {
		t.Errorf("container name = %q, want %q", container.Name, "app")
	}
	if container.Image != app.Spec.Image {
		t.Errorf("container image = %q, want %q", container.Image, app.Spec.Image)
	}
	if len(container.Ports) != 1 {
		t.Fatalf("container port count = %d, want 1", len(container.Ports))
	}
	if got := container.Ports[0].ContainerPort; got != desiredPort(app) {
		t.Errorf("containerPort = %d, want %d", got, desiredPort(app))
	}
}

// The Deployment counterpart of the ClusterIP guard: on an update, dep is the
// live object, and the fields the API server defaulted onto the container must
// survive — blanking them would make CreateOrUpdate write on every reconcile.
func TestSetDeploymentSpecPreservesServerDefaultedFields(t *testing.T) {
	app := sampleApp()
	dep := liveDeployment()

	setDeploymentSpec(app, dep)

	if len(dep.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("container count = %d, want 1", len(dep.Spec.Template.Spec.Containers))
	}
	container := dep.Spec.Template.Spec.Containers[0]
	if container.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("imagePullPolicy = %q, want %q", container.ImagePullPolicy, corev1.PullIfNotPresent)
	}
	if container.TerminationMessagePath != corev1.TerminationMessagePathDefault {
		t.Errorf("terminationMessagePath = %q, want %q",
			container.TerminationMessagePath, corev1.TerminationMessagePathDefault)
	}
	if dep.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		t.Errorf("restartPolicy = %q, want %q", dep.Spec.Template.Spec.RestartPolicy, corev1.RestartPolicyAlways)
	}
	// …while the fields bosun owns are brought up to date.
	if container.Image != app.Spec.Image {
		t.Errorf("container image = %q, want %q", container.Image, app.Spec.Image)
	}
	if got := container.Ports[0].ContainerPort; got != desiredPort(app) {
		t.Errorf("containerPort = %d, want %d", got, desiredPort(app))
	}
}

func TestSetServiceSpecPort(t *testing.T) {
	app := sampleApp()
	svc := &corev1.Service{}

	setServiceSpec(app, svc)

	if len(svc.Spec.Ports) != 1 {
		t.Fatalf("service port count = %d, want 1", len(svc.Spec.Ports))
	}
	port := svc.Spec.Ports[0]
	if port.Port != desiredPort(app) {
		t.Errorf("service port = %d, want %d", port.Port, desiredPort(app))
	}
	if port.TargetPort != intstr.FromInt32(desiredPort(app)) {
		t.Errorf("service targetPort = %v, want %v", port.TargetPort, intstr.FromInt32(desiredPort(app)))
	}
	// Left unset on purpose: the API server defaults it to ClusterIP, and
	// spelling it out here would be a field bosun then has to keep in sync.
	if svc.Spec.Type != "" {
		t.Errorf("service type = %q, want it left to the API server", svc.Spec.Type)
	}
}

// The regression guard for the failure mode that motivated a field-by-field
// setter: assigning a whole corev1.ServiceSpec wipes ClusterIP, and the API
// server then rejects the update as a change to an immutable field — on every
// single reconcile, forever.
func TestSetServiceSpecPreservesServerAssignedFields(t *testing.T) {
	const clusterIP = "10.96.0.42"

	app := sampleApp()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			ClusterIP:  clusterIP,
			ClusterIPs: []string{clusterIP},
			Type:       corev1.ServiceTypeClusterIP,
			Ports: []corev1.ServicePort{{
				Port:       80,
				TargetPort: intstr.FromInt32(80),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}

	setServiceSpec(app, svc)

	if svc.Spec.ClusterIP != clusterIP {
		t.Errorf("clusterIP = %q, want %q", svc.Spec.ClusterIP, clusterIP)
	}
	if !reflect.DeepEqual(svc.Spec.ClusterIPs, []string{clusterIP}) {
		t.Errorf("clusterIPs = %v, want %v", svc.Spec.ClusterIPs, []string{clusterIP})
	}
	if svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("type = %q, want %q", svc.Spec.Type, corev1.ServiceTypeClusterIP)
	}
	if len(svc.Spec.Ports) != 1 {
		t.Fatalf("service port count = %d, want 1", len(svc.Spec.Ports))
	}
	if got := svc.Spec.Ports[0].Port; got != desiredPort(app) {
		t.Errorf("service port = %d, want %d", got, desiredPort(app))
	}
}

// CreateOrUpdate diffs the object before and after the mutate function and
// writes when they differ, so a setter that is not a fixed point issues an
// Update on every reconcile.
func TestSettersAreIdempotent(t *testing.T) {
	t.Run("deployment", func(t *testing.T) {
		tests := []struct {
			name string
			dep  *appsv1.Deployment
		}{
			{name: "created from empty", dep: &appsv1.Deployment{}},
			{name: "applied to a live object", dep: liveDeployment()},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				app := sampleApp()

				setDeploymentSpec(app, tc.dep)
				once := tc.dep.DeepCopy()
				setDeploymentSpec(app, tc.dep)

				if !reflect.DeepEqual(tc.dep, once) {
					t.Errorf("second apply = %+v, want %+v", tc.dep.Spec, once.Spec)
				}
			})
		}
	})

	t.Run("service", func(t *testing.T) {
		tests := []struct {
			name string
			svc  *corev1.Service
		}{
			{name: "created from empty", svc: &corev1.Service{}},
			{name: "applied to a live object", svc: liveService()},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				app := sampleApp()

				setServiceSpec(app, tc.svc)
				once := tc.svc.DeepCopy()
				setServiceSpec(app, tc.svc)

				if !reflect.DeepEqual(tc.svc, once) {
					t.Errorf("second apply = %+v, want %+v", tc.svc.Spec, once.Spec)
				}
			})
		}
	})
}

// liveDeployment approximates what the API server hands back for a ManagedApp
// whose image and port have since changed: bosun's own fields at their previous
// values, plus the ones the server defaults on top of them.
func liveDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "default", Generation: 4},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(3),
			Selector: &metav1.LabelSelector{MatchLabels: selectorLabels(sampleApp())},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: selectorLabels(sampleApp())},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyAlways,
					DNSPolicy:     corev1.DNSClusterFirst,
					Containers: []corev1.Container{{
						Name:            "app",
						Image:           "nginx:1.26",
						ImagePullPolicy: corev1.PullIfNotPresent,
						Ports: []corev1.ContainerPort{{
							ContainerPort: 8080,
							Protocol:      corev1.ProtocolTCP,
						}},
						TerminationMessagePath:   corev1.TerminationMessagePathDefault,
						TerminationMessagePolicy: corev1.TerminationMessageReadFile,
					}},
				},
			},
		},
	}
}

func liveService() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			ClusterIP:       "10.96.0.42",
			ClusterIPs:      []string{"10.96.0.42"},
			Type:            corev1.ServiceTypeClusterIP,
			SessionAffinity: corev1.ServiceAffinityNone,
			Selector:        selectorLabels(sampleApp()),
			Ports: []corev1.ServicePort{{
				Port:       80,
				TargetPort: intstr.FromInt32(80),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
}

// The Deployment selector is immutable after creation and the Service has to
// select the same pods, so all three label sets must come out identical.
func TestSelectorLabelsAreSharedByEveryOwnedObject(t *testing.T) {
	app := sampleApp()
	want := map[string]string{
		"app.kubernetes.io/name":       app.Name,
		"app.kubernetes.io/managed-by": "bosun",
	}

	if got := selectorLabels(app); !reflect.DeepEqual(got, want) {
		t.Fatalf("selectorLabels() = %v, want %v", got, want)
	}

	dep := &appsv1.Deployment{}
	setDeploymentSpec(app, dep)
	svc := &corev1.Service{}
	setServiceSpec(app, svc)

	if dep.Spec.Selector == nil {
		t.Fatalf("dep.Spec.Selector = nil, want %v", want)
	}
	if got := dep.Spec.Selector.MatchLabels; !reflect.DeepEqual(got, want) {
		t.Errorf("deployment selector = %v, want %v", got, want)
	}
	if got := dep.Spec.Template.Labels; !reflect.DeepEqual(got, want) {
		t.Errorf("pod template labels = %v, want %v", got, want)
	}
	if got := svc.Spec.Selector; !reflect.DeepEqual(got, want) {
		t.Errorf("service selector = %v, want %v", got, want)
	}
}

// The selector labels also have to be on the owned objects' *own* metadata, or
// `kubectl get deploy,svc -l app.kubernetes.io/managed-by=bosun` returns nothing
// and the operator's fleet is unenumerable: a label selector matches
// metadata.labels, not spec.selector.
func TestSettersLabelTheOwnedObjectsThemselves(t *testing.T) {
	app := sampleApp()
	want := selectorLabels(app)

	dep := &appsv1.Deployment{}
	setDeploymentSpec(app, dep)
	svc := &corev1.Service{}
	setServiceSpec(app, svc)

	for key, value := range want {
		if got := dep.Labels[key]; got != value {
			t.Errorf("Deployment labels[%q] = %q, want %q", key, got, value)
		}
		if got := svc.Labels[key]; got != value {
			t.Errorf("Service labels[%q] = %q, want %q", key, got, value)
		}
	}
}

// Bosun asserts its two keys and nothing else about metadata.labels: Argo, Helm
// and kubectl all stamp labels onto the objects they touch, and assigning the
// map wholesale would delete theirs on every reconcile — an endless write-fight
// with whoever put them there, and the end of the idempotence guarantee.
func TestSettersPreserveForeignLabelsOnTheOwnedObjects(t *testing.T) {
	const key, value = "argocd.argoproj.io/instance", "checkout"

	app := sampleApp()
	dep := liveDeployment()
	dep.Labels = map[string]string{key: value}
	svc := liveService()
	svc.Labels = map[string]string{key: value}

	setDeploymentSpec(app, dep)
	setServiceSpec(app, svc)

	if got := dep.Labels[key]; got != value {
		t.Errorf("Deployment labels[%q] = %q, want %q (a foreign label must survive)", key, got, value)
	}
	if got := svc.Labels[key]; got != value {
		t.Errorf("Service labels[%q] = %q, want %q (a foreign label must survive)", key, got, value)
	}
	if got := dep.Labels["app.kubernetes.io/managed-by"]; got != managedByLabelValue {
		t.Errorf("Deployment labels[managed-by] = %q, want %q", got, managedByLabelValue)
	}
	if got := svc.Labels["app.kubernetes.io/managed-by"]; got != managedByLabelValue {
		t.Errorf("Service labels[managed-by] = %q, want %q", got, managedByLabelValue)
	}
}

// A caller that edits the returned map must not be able to change what the next
// call returns, or the Deployment's immutable selector could drift from the
// Service's.
func TestSelectorLabelsReturnsAFreshMap(t *testing.T) {
	app := sampleApp()

	first := selectorLabels(app)
	first["app.kubernetes.io/name"] = "tampered"

	if got := selectorLabels(app)["app.kubernetes.io/name"]; got != app.Name {
		t.Errorf("app.kubernetes.io/name = %q, want %q", got, app.Name)
	}
}
