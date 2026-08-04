package controller

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prometheus/common/model"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"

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
//
// It must also not name the objects it failed on, which is why the prefix is
// asserted here rather than left as prose. A ManagedApp owns six objects since
// M6 — the Deployment, the Service, a ServiceMonitor, a PrometheusRule, a
// dashboard ConfigMap and an OpenTelemetryCollector — so the message this
// milestone inherited ("failed to ensure the Deployment and Service") was a
// statement `kubectl describe` would print while the real failure was one of
// the other four. The wrapped error underneath names the object; the prefix
// names the job.
func TestDeriveConditionsReportsTheEnsureError(t *testing.T) {
	errEnsure := errors.New("connection refused")

	got := deriveConditions(sampleApp(), nil, errEnsure)

	ready := conditionByType(t, got, platformv1alpha1.ConditionReady)
	if !strings.Contains(ready.Message, errEnsure.Error()) {
		t.Errorf("Ready message = %q, want it to contain %q", ready.Message, errEnsure.Error())
	}
	if !strings.HasPrefix(ready.Message, "failed to ensure the app's owned objects") {
		t.Errorf("Ready message = %q, want it to open by naming the whole owned set: "+
			"a message naming two of the six objects is false for the other four", ready.Message)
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

// The Deployment selector is immutable after creation and the Service has to
// select the same pods, so all four label sets must come out identical. The
// golden-document tests pin the literal values; this one pins that they agree.
func TestSelectorLabelsAreSharedByEveryOwnedObject(t *testing.T) {
	app := sampleAppWithUID()
	want := map[string]string{
		"app.kubernetes.io/name":       app.Name,
		"app.kubernetes.io/managed-by": "bosun",
	}

	if got := selectorLabels(app); !reflect.DeepEqual(got, want) {
		t.Fatalf("selectorLabels() = %v, want %v", got, want)
	}

	dep := desiredDeployment(app)
	if dep.Spec == nil || dep.Spec.Selector == nil || dep.Spec.Template == nil {
		t.Fatalf("the applied Deployment claims no selector or no pod template, want both labelled %v", want)
	}
	if got := dep.Spec.Selector.MatchLabels; !reflect.DeepEqual(got, want) {
		t.Errorf("deployment selector = %v, want %v", got, want)
	}
	if got := dep.Spec.Template.Labels; !reflect.DeepEqual(got, want) {
		t.Errorf("pod template labels = %v, want %v", got, want)
	}

	svc := desiredService(app)
	if svc.Spec == nil {
		t.Fatalf("the applied Service claims no spec, want a selector of %v", want)
	}
	if got := svc.Spec.Selector; !reflect.DeepEqual(got, want) {
		t.Errorf("service selector = %v, want %v", got, want)
	}
}

// sampleAppUID is the value an owner reference is actually resolved by: the
// garbage collector matches on UID, not on name, so a wrong or empty one leaves
// the owned objects unreapable. sampleApp leaves UID unset because the M1
// setters never read it; the apply builders do.
const sampleAppUID = "e0a6b0f2-4a2c-4d61-9a0e-6b1f9c2d3e4f"

func sampleAppWithUID() *platformv1alpha1.ManagedApp {
	app := sampleApp()
	app.UID = sampleAppUID

	return app
}

// checkAppliedFields compares the marshalled apply configuration against want as
// two whole documents. Whole, not a subset, on purpose: under server-side apply
// every field present in the request is a field bosun claims and the API server
// records in managedFields, so an accidentally added field — an empty struct, a
// zero value a builder call dragged in — is a silent ownership land-grab over a
// field a human, a mesh injector or a defaulter was meant to keep. The omissions
// are the contract as much as the values are, and only an equality check on the
// full document can fail on them.
//
// Both sides are compared as decoded JSON rather than as strings so that want
// can be written readably; key order and whitespace are not part of the claim.
func checkAppliedFields(t *testing.T, applyConfiguration any, want string) {
	t.Helper()

	got, err := json.Marshal(applyConfiguration)
	if err != nil {
		t.Fatalf("marshalling the apply configuration failed: %v", err)
	}

	var gotDocument, wantDocument any
	if err := json.Unmarshal(got, &gotDocument); err != nil {
		t.Fatalf("re-decoding the marshalled apply configuration failed: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &wantDocument); err != nil {
		t.Fatalf("decoding the want document failed: %v", err)
	}

	if !reflect.DeepEqual(gotDocument, wantDocument) {
		t.Errorf("applied fields =\n%s\nwant\n%s", got, want)
	}
}

func TestDesiredDeploymentClaimsExactlyItsOwnFields(t *testing.T) {
	want := `{
		"kind": "Deployment",
		"apiVersion": "apps/v1",
		"metadata": {
			"name": "checkout",
			"namespace": "default",
			"labels": {
				"app.kubernetes.io/name": "checkout",
				"app.kubernetes.io/managed-by": "bosun"
			},
			"ownerReferences": [{
				"apiVersion": "platform.bosun.dev/v1alpha1",
				"kind": "ManagedApp",
				"name": "checkout",
				"uid": "` + sampleAppUID + `",
				"controller": true,
				"blockOwnerDeletion": true
			}]
		},
		"spec": {
			"replicas": 3,
			"selector": {
				"matchLabels": {
					"app.kubernetes.io/name": "checkout",
					"app.kubernetes.io/managed-by": "bosun"
				}
			},
			"template": {
				"metadata": {
					"labels": {
						"app.kubernetes.io/name": "checkout",
						"app.kubernetes.io/managed-by": "bosun"
					},
					"annotations": {
						"sidecar.opentelemetry.io/inject": "checkout"
					}
				},
				"spec": {
					"containers": [{
						"name": "app",
						"image": "nginx:1.27",
						"ports": [{
							"containerPort": 9090,
							"protocol": "TCP"
						}]
					}]
				}
			}
		}
	}`

	checkAppliedFields(t, desiredDeployment(sampleAppWithUID()), want)
}

func TestDesiredServiceClaimsExactlyItsOwnFields(t *testing.T) {
	// No spec.type and no clusterIP: unclaimed means the API server assigns them
	// and keeps them, which is the whole reason the M1 setter had to tiptoe around
	// ClusterIP by hand.
	want := `{
		"kind": "Service",
		"apiVersion": "v1",
		"metadata": {
			"name": "checkout",
			"namespace": "default",
			"labels": {
				"app.kubernetes.io/name": "checkout",
				"app.kubernetes.io/managed-by": "bosun"
			},
			"ownerReferences": [{
				"apiVersion": "platform.bosun.dev/v1alpha1",
				"kind": "ManagedApp",
				"name": "checkout",
				"uid": "` + sampleAppUID + `",
				"controller": true,
				"blockOwnerDeletion": true
			}]
		},
		"spec": {
			"selector": {
				"app.kubernetes.io/name": "checkout",
				"app.kubernetes.io/managed-by": "bosun"
			},
			"ports": [{
				"port": 9090,
				"targetPort": 9090,
				"protocol": "TCP"
			}]
		}
	}`

	checkAppliedFields(t, desiredService(sampleAppWithUID()), want)
}

func TestDesiredDeploymentReplicas(t *testing.T) {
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
			app := sampleAppWithUID()
			app.Spec.Replicas = tc.replicas

			got := desiredDeployment(app)

			if got.Spec == nil || got.Spec.Replicas == nil {
				t.Fatalf("spec.replicas is unset, want %d claimed explicitly", tc.want)
			}
			if *got.Spec.Replicas != tc.want {
				t.Errorf("spec.replicas = %d, want %d", *got.Spec.Replicas, tc.want)
			}
		})
	}
}

// The container port, the Service port and the Service targetPort are one
// number wearing three hats: a Service whose targetPort misses the container's
// port publishes an endpoint that refuses connections, and nothing in the
// cluster reports it as an error.
func TestDesiredObjectsAgreeOnThePort(t *testing.T) {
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
			app := sampleAppWithUID()
			app.Spec.Port = tc.port

			dep, err := deploymentFromApplyResult(desiredDeployment(app))
			if err != nil {
				t.Fatalf("deploymentFromApplyResult() failed: %v", err)
			}
			if len(dep.Spec.Template.Spec.Containers) != 1 {
				t.Fatalf("container count = %d, want 1", len(dep.Spec.Template.Spec.Containers))
			}
			container := dep.Spec.Template.Spec.Containers[0]
			if len(container.Ports) != 1 {
				t.Fatalf("container port count = %d, want 1", len(container.Ports))
			}
			if got := container.Ports[0].ContainerPort; got != tc.want {
				t.Errorf("containerPort = %d, want %d", got, tc.want)
			}

			svc := desiredService(app)
			if svc.Spec == nil || len(svc.Spec.Ports) != 1 {
				t.Fatalf("service port count = %d, want 1", len(svc.Spec.Ports))
			}
			port := svc.Spec.Ports[0]
			if port.Port == nil || *port.Port != tc.want {
				t.Errorf("service port = %v, want %d", port.Port, tc.want)
			}
			if port.TargetPort == nil || *port.TargetPort != intstr.FromInt32(tc.want) {
				t.Errorf("service targetPort = %v, want %d", port.TargetPort, tc.want)
			}
		})
	}
}

// Parity with what controllerutil.SetControllerReference wrote in M1, field for
// field: controller=true is what makes the Deployment's Owns() watch map back to
// this ManagedApp, and blockOwnerDeletion=true is what stops the CR disappearing
// before its Deployment and Service have been reaped.
func TestOwnerReferenceIdentifiesTheManagedAppAsController(t *testing.T) {
	app := sampleAppWithUID()

	got := ownerReference(app)

	if got.APIVersion == nil || *got.APIVersion != "platform.bosun.dev/v1alpha1" {
		t.Errorf("apiVersion = %v, want %q", got.APIVersion, "platform.bosun.dev/v1alpha1")
	}
	if got.Kind == nil || *got.Kind != "ManagedApp" {
		t.Errorf("kind = %v, want %q", got.Kind, "ManagedApp")
	}
	if got.Name == nil || *got.Name != app.Name {
		t.Errorf("name = %v, want %q", got.Name, app.Name)
	}
	if got.UID == nil || *got.UID != app.UID {
		t.Errorf("uid = %v, want %q", got.UID, app.UID)
	}
	if got.Controller == nil || !*got.Controller {
		t.Errorf("controller = %v, want true", got.Controller)
	}
	if got.BlockOwnerDeletion == nil || !*got.BlockOwnerDeletion {
		t.Errorf("blockOwnerDeletion = %v, want true", got.BlockOwnerDeletion)
	}
}

// typedClient.Apply unmarshals the API server's whole response — status
// included — back into the apply configuration it was handed, and
// deriveConditions reads that response off a real *appsv1.Deployment. The
// fields asserted below are exactly the ones it reads.
func TestDeploymentFromApplyResultCarriesTheServerResponse(t *testing.T) {
	app := sampleAppWithUID()

	// What the API server adds on the way back: a generation on metadata and a
	// whole status, neither of which bosun ever sends.
	applied := desiredDeployment(app).
		WithGeneration(4).
		WithStatus(appsv1ac.DeploymentStatus().
			WithObservedGeneration(3).
			WithReplicas(4).
			WithUpdatedReplicas(1).
			WithAvailableReplicas(2))

	got, err := deploymentFromApplyResult(applied)
	if err != nil {
		t.Fatalf("deploymentFromApplyResult() failed: %v", err)
	}

	if got.Name != app.Name || got.Namespace != app.Namespace {
		t.Errorf("object key = %s/%s, want %s/%s", got.Namespace, got.Name, app.Namespace, app.Name)
	}
	if got.Generation != 4 {
		t.Errorf("metadata.generation = %d, want 4", got.Generation)
	}
	if got.Spec.Replicas == nil || *got.Spec.Replicas != 3 {
		t.Errorf("spec.replicas = %v, want 3", got.Spec.Replicas)
	}
	wantStatus := appsv1.DeploymentStatus{
		ObservedGeneration: 3,
		Replicas:           4,
		UpdatedReplicas:    1,
		AvailableReplicas:  2,
	}
	if !reflect.DeepEqual(got.Status, wantStatus) {
		t.Errorf("status = %+v, want %+v", got.Status, wantStatus)
	}
}

// liveService builds a Service as the API server stores one, carrying whatever
// port list the case under test needs. Only spec.ports and the fields the prune
// must leave alone are populated: clusterIP is there precisely because it is the
// field a patch that overreached would blank.
func liveService(ports ...corev1.ServicePort) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "10.96.0.42",
			Selector:  selectorLabels(sampleApp()),
			Ports:     ports,
		},
	}
}

// The prune exists to make bosun's claim on spec.ports exclusive, so it must
// fire on exactly the drift server-side apply cannot undo — a port whose
// list-map key (port, protocol) is not bosun's — and must stay quiet on drift
// SSA corrects by itself. A prune that fired on every reconcile would issue a
// second write per pass forever; one that never fired would let the two-port
// Service that wedges validation come back.
func TestServicePortsNeedPrune(t *testing.T) {
	tests := []struct {
		name  string
		ports []corev1.ServicePort
		want  bool
	}{
		{
			name:  "exactly the port bosun publishes",
			ports: []corev1.ServicePort{{Port: 9090, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(9090)}},
			want:  false,
		},
		{
			// targetPort is not part of the list-map key, so bosun's own apply
			// already owns it and corrects it in the same pass. Pruning here would
			// mean an extra write on drift that needs none.
			name:  "the right key with a drifted targetPort",
			ports: []corev1.ServicePort{{Port: 9090, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(31000)}},
			want:  false,
		},
		{
			// The defect this whole mechanism exists for: `kubectl edit svc` moved
			// the number, so bosun's key no longer exists and its next apply adds
			// its port back alongside the edited one.
			name:  "a port number nobody else can be talked out of",
			ports: []corev1.ServicePort{{Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(9090)}},
			want:  true,
		},
		{
			name:  "the right number under the wrong protocol",
			ports: []corev1.ServicePort{{Port: 9090, Protocol: corev1.ProtocolUDP, TargetPort: intstr.FromInt32(9090)}},
			want:  true,
		},
		{
			name: "bosun's port plus a foreign one",
			ports: []corev1.ServicePort{
				{Name: "http", Port: 9090, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(9090)},
				{Name: "metrics", Port: 9100, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(9100)},
			},
			want: true,
		},
		{
			name:  "an empty port list",
			ports: []corev1.ServicePort{},
			want:  true,
		},
		{
			name:  "no port list at all",
			ports: nil,
			want:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := sampleApp()

			if got := servicePortsNeedPrune(liveService(tc.ports...), app); got != tc.want {
				t.Errorf("servicePortsNeedPrune() = %v, want %v for live ports %+v", got, tc.want, tc.ports)
			}
		})
	}
}

// The port the prune writes and the port the apply writes are the same number in
// two requests, so they are pinned to the same source: a prune that disagreed
// with the apply would hand the list back and forth on every reconcile.
func TestServicePortsPrunePatchClaimsTheDesiredPort(t *testing.T) {
	tests := []struct {
		name string
		port *int32
		want float64 // encoding/json decodes every number into a float64
	}{
		{name: "unset falls back to the CRD default", port: nil, want: 8080},
		{name: "explicit port is used as given", port: int32Ptr(3000), want: 3000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := sampleApp()
			app.Spec.Port = tc.port

			got, err := servicePortsPrunePatch(app)
			if err != nil {
				t.Fatalf("servicePortsPrunePatch() failed: %v", err)
			}

			// Compared as a decoded document, not as bytes: the patch is JSON, and
			// neither key order nor whitespace is part of what the API server reads.
			var gotDocument any
			if err := json.Unmarshal(got, &gotDocument); err != nil {
				t.Fatalf("the patch is not valid JSON (%v): %s", err, got)
			}

			want := map[string]any{
				"spec": map[string]any{
					"ports": []any{
						map[string]any{"$patch": "replace"},
						map[string]any{
							"port":       tc.want,
							"protocol":   "TCP",
							"targetPort": tc.want,
						},
					},
				},
			}
			if !reflect.DeepEqual(gotDocument, want) {
				t.Errorf("prune patch =\n%s\nwant\n%+v", got, want)
			}
		})
	}
}

// The directive is the mechanism, not decoration: without `$patch: replace` a
// strategic merge of a list-map merges bosun's entry *alongside* the foreign
// ones instead of displacing them, which is precisely the two-port Service that
// wedges the API server's validation. This test replays a real merge to prove
// the patch replaces.
func TestServicePortsPrunePatchReplacesTheWholeList(t *testing.T) {
	app := sampleApp()
	live := liveService(
		corev1.ServicePort{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(9090)},
		corev1.ServicePort{Name: "metrics", Port: 9100, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(9100)},
	)

	original, err := json.Marshal(live)
	if err != nil {
		t.Fatalf("marshalling the live Service failed: %v", err)
	}
	patch, err := servicePortsPrunePatch(app)
	if err != nil {
		t.Fatalf("servicePortsPrunePatch() failed: %v", err)
	}

	merged, err := strategicpatch.StrategicMergePatch(original, patch, corev1.Service{})
	if err != nil {
		t.Fatalf("applying the prune patch failed: %v", err)
	}
	got := &corev1.Service{}
	if err := json.Unmarshal(merged, got); err != nil {
		t.Fatalf("decoding the patched Service failed: %v", err)
	}

	// Unnamed on purpose: with the list claimed exclusively a name is not needed
	// for validity, and staying unnamed makes the claim self-enforcing — the API
	// server rejects any foreign apply that adds a second (necessarily named)
	// port at the source.
	want := []corev1.ServicePort{{Port: 9090, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(9090)}}
	if !reflect.DeepEqual(got.Spec.Ports, want) {
		t.Errorf("spec.ports after the prune = %+v, want exactly %+v — the foreign ports were merged rather than displaced, "+
			"so the patch no longer carries a working $patch: replace directive", got.Spec.Ports, want)
	}

	// The claim is on the port list alone. A patch that reached wider would blank
	// clusterIP, which is immutable and would be rejected outright.
	if got.Spec.ClusterIP != live.Spec.ClusterIP {
		t.Errorf("spec.clusterIP after the prune = %q, want it untouched at %q", got.Spec.ClusterIP, live.Spec.ClusterIP)
	}
	if !reflect.DeepEqual(got.Spec.Selector, live.Spec.Selector) {
		t.Errorf("spec.selector after the prune = %v, want it untouched at %v", got.Spec.Selector, live.Spec.Selector)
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

// TestDesiredDeploymentAnnotatesThePodTemplateForOTelInjection is a narrower
// check than the golden document above, pinning the claim by name rather than
// by whole-document shape: the value is app.Name, never "true", since a
// namespace here holds one collector per ManagedApp.
func TestDesiredDeploymentAnnotatesThePodTemplateForOTelInjection(t *testing.T) {
	app := sampleAppWithUID()

	got := desiredDeployment(app).Spec.Template.Annotations
	want := map[string]string{"sidecar.opentelemetry.io/inject": "checkout"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pod template annotations = %v, want %v", got, want)
	}
}

func TestDesiredServiceMonitorClaimsExactlyItsOwnFields(t *testing.T) {
	// targetPort, not port: bosun's Service port is deliberately unnamed
	// (ADR-0013), so a ServiceMonitor naming a port would never match it.
	want := `{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind": "ServiceMonitor",
		"metadata": {
			"name": "checkout",
			"namespace": "default",
			"labels": {
				"app.kubernetes.io/name": "checkout",
				"app.kubernetes.io/managed-by": "bosun"
			},
			"ownerReferences": [{
				"apiVersion": "platform.bosun.dev/v1alpha1",
				"kind": "ManagedApp",
				"name": "checkout",
				"uid": "` + sampleAppUID + `",
				"controller": true,
				"blockOwnerDeletion": true
			}]
		},
		"spec": {
			"selector": {
				"matchLabels": {
					"app.kubernetes.io/name": "checkout",
					"app.kubernetes.io/managed-by": "bosun"
				}
			},
			"endpoints": [{
				"targetPort": 9090,
				"path": "/metrics",
				"interval": "30s"
			}]
		}
	}`

	checkAppliedFields(t, desiredServiceMonitor(sampleAppWithUID()), want)
}

// The alert expressions are pinned verbatim: they encode the milestone's
// numeric SLO decision (99.5% objective, 14.4x/3x burn multipliers), and a
// paraphrase that reads the same to a human could silently change the number
// Prometheus evaluates.
func TestDesiredPrometheusRuleAlertsAreVerbatim(t *testing.T) {
	app := sampleAppWithUID()

	rule := desiredPrometheusRule(app)
	groups, found, err := unstructured.NestedSlice(rule.Object, "spec", "groups")
	if !found || err != nil || len(groups) != 1 {
		t.Fatalf("spec.groups = %v (found=%v, err=%v), want exactly one group", groups, found, err)
	}
	group, ok := groups[0].(map[string]any)
	if !ok {
		t.Fatalf("spec.groups[0] is a %T, want an object", groups[0])
	}
	if got, want := group["name"], "bosun-managedapp-checkout-slo"; got != want {
		t.Errorf("spec.groups[0].name = %v, want %q", got, want)
	}

	rules, ok := group["rules"].([]any)
	if !ok || len(rules) != 2 {
		t.Fatalf("spec.groups[0].rules = %v, want exactly two rules", group["rules"])
	}

	// wantLabels is the whole label map rather than the severity alone: these keys
	// are Prometheus label names, not Kubernetes ones, and a key re-added here
	// gets the object rejected by the admission webhook on a real cluster (see
	// desiredPrometheusRule's doc comment). A field-by-field check would pass
	// while an extra key rode along; a whole-map comparison fails.
	tests := []struct {
		alert      string
		wantExpr   string
		wantFor    string
		wantLabels map[string]any
	}{
		{
			alert:      "BosunManagedAppErrorBudgetFastBurn",
			wantExpr:   `(1 - avg_over_time(up{namespace="default", service="checkout"}[1h])) > (14.4*0.005) and (1 - avg_over_time(up{namespace="default", service="checkout"}[5m])) > (14.4*0.005)`,
			wantFor:    "2m",
			wantLabels: map[string]any{"severity": "page"},
		},
		{
			alert:      "BosunManagedAppErrorBudgetSlowBurn",
			wantExpr:   `(1 - avg_over_time(up{namespace="default", service="checkout"}[1d])) > (3*0.005) and (1 - avg_over_time(up{namespace="default", service="checkout"}[2h])) > (3*0.005)`,
			wantFor:    "15m",
			wantLabels: map[string]any{"severity": "ticket"},
		},
	}

	for i, tc := range tests {
		ruleEntry, ok := rules[i].(map[string]any)
		if !ok {
			t.Fatalf("rules[%d] is a %T, want an object", i, rules[i])
		}
		if got := ruleEntry["alert"]; got != tc.alert {
			t.Errorf("rules[%d].alert = %v, want %q", i, got, tc.alert)
		}
		if got := ruleEntry["expr"]; got != tc.wantExpr {
			t.Errorf("rules[%d].expr =\n%v\nwant\n%v", i, got, tc.wantExpr)
		}
		if got := ruleEntry["for"]; got != tc.wantFor {
			t.Errorf("rules[%d].for = %v, want %q", i, got, tc.wantFor)
		}
		labels, ok := ruleEntry["labels"].(map[string]any)
		if !ok {
			t.Fatalf("rules[%d].labels is a %T, want an object", i, ruleEntry["labels"])
		}
		if !reflect.DeepEqual(labels, tc.wantLabels) {
			t.Errorf("rules[%d].labels = %v, want %v", i, labels, tc.wantLabels)
		}
		annotations, ok := ruleEntry["annotations"].(map[string]any)
		if !ok {
			t.Fatalf("rules[%d].annotations is a %T, want an object", i, ruleEntry["annotations"])
		}
		for _, key := range []string{"summary", "description", "runbook_url"} {
			if s, ok := annotations[key].(string); !ok || s == "" {
				t.Errorf("rules[%d].annotations[%q] = %v, want a non-empty string", i, key, annotations[key])
			}
		}
	}

	ownerRefs, found, err := unstructured.NestedSlice(rule.Object, "metadata", "ownerReferences")
	if !found || err != nil || len(ownerRefs) != 1 {
		t.Fatalf("metadata.ownerReferences = %v (found=%v, err=%v), want exactly one", ownerRefs, found, err)
	}
	owner, ok := ownerRefs[0].(map[string]any)
	if !ok {
		t.Fatalf("ownerReferences[0] is a %T, want an object", ownerRefs[0])
	}
	if got := owner["uid"]; got != sampleAppUID {
		t.Errorf("ownerReferences[0].uid = %v, want %q", got, sampleAppUID)
	}
	if got, ok := owner["controller"].(bool); !ok || !got {
		t.Errorf("ownerReferences[0].controller = %v, want true", owner["controller"])
	}
	if got, ok := owner["blockOwnerDeletion"].(bool); !ok || !got {
		t.Errorf("ownerReferences[0].blockOwnerDeletion = %v, want true", owner["blockOwnerDeletion"])
	}
}

// A rule's labels are merged into the label set of the time series the alert
// fires with, so their keys are Prometheus label names, not Kubernetes label
// keys — and prometheus-operator's prometheusrulevalidate admission webhook
// enforces exactly that on the real cluster hack/demo.sh stands up, rejecting
// the whole PrometheusRule when one key is illegal. envtest cannot catch this:
// the vendored CRD under config/crd/vendor/ carries no webhook, so the object
// stores happily there and fails only in front of a human.
//
// LegacyValidation is named explicitly and is the whole point of the test.
// prometheus/common's package default is NameValidationScheme = UTF8Validation
// (model/metric.go), under which `app.kubernetes.io/name` is a *valid* label
// name and model.LabelName(k).IsValid() — the obvious call — would pass
// everything and assert nothing. LegacyValidation is the [a-zA-Z_][a-zA-Z0-9_]*
// rule the deployed webhook applies. The global scheme is deliberately not
// mutated: that would change validation for every other test in the package.
//
// The walk is generic rather than a lookup of the two alerts by name so that a
// third alert added to desiredPrometheusRule later is covered without anyone
// remembering to edit this test.
func TestDesiredPrometheusRuleLabelNamesArePrometheusLegal(t *testing.T) {
	rule := desiredPrometheusRule(sampleAppWithUID())

	groups, found, err := unstructured.NestedSlice(rule.Object, "spec", "groups")
	if !found || err != nil || len(groups) == 0 {
		t.Fatalf("spec.groups = %v (found=%v, err=%v), want at least one group", groups, found, err)
	}

	checked := 0
	for g, rawGroup := range groups {
		group, ok := rawGroup.(map[string]any)
		if !ok {
			t.Fatalf("spec.groups[%d] is a %T, want an object", g, rawGroup)
		}
		rules, ok := group["rules"].([]any)
		if !ok || len(rules) == 0 {
			t.Fatalf("spec.groups[%d].rules = %v, want at least one rule", g, group["rules"])
		}
		for r, rawRule := range rules {
			ruleEntry, ok := rawRule.(map[string]any)
			if !ok {
				t.Fatalf("spec.groups[%d].rules[%d] is a %T, want an object", g, r, rawRule)
			}
			labels, ok := ruleEntry["labels"].(map[string]any)
			if !ok {
				t.Fatalf("spec.groups[%d].rules[%d].labels is a %T, want an object", g, r, ruleEntry["labels"])
			}
			for key := range labels {
				checked++
				if !model.LegacyValidation.IsValidLabelName(key) {
					t.Errorf("spec.groups[%d].rules[%d].labels has key %q, want a legal Prometheus label name ([a-zA-Z_][a-zA-Z0-9_]*): the admission webhook rejects the whole PrometheusRule",
						g, r, key)
				}
			}
		}
	}

	// Without this the test would pass on a builder that emitted no labels at
	// all — an empty walk reports success just as loudly as a clean one.
	if checked == 0 {
		t.Error("no rule labels were checked, want at least one: the walk found nothing to validate")
	}
}

func TestDesiredOTelCollectorClaimsExactlyItsOwnFields(t *testing.T) {
	// processors is absent entirely: the batch processor was explicitly
	// deferred, and a full-document comparison is what catches its return.
	want := `{
		"apiVersion": "opentelemetry.io/v1beta1",
		"kind": "OpenTelemetryCollector",
		"metadata": {
			"name": "checkout",
			"namespace": "default",
			"labels": {
				"app.kubernetes.io/name": "checkout",
				"app.kubernetes.io/managed-by": "bosun"
			},
			"ownerReferences": [{
				"apiVersion": "platform.bosun.dev/v1alpha1",
				"kind": "ManagedApp",
				"name": "checkout",
				"uid": "` + sampleAppUID + `",
				"controller": true,
				"blockOwnerDeletion": true
			}]
		},
		"spec": {
			"mode": "sidecar",
			"config": {
				"receivers": {
					"otlp": {
						"protocols": {
							"grpc": {"endpoint": "localhost:4317"},
							"http": {"endpoint": "localhost:4318"}
						}
					}
				},
				"exporters": {
					"debug": {"verbosity": "basic"}
				},
				"service": {
					"pipelines": {
						"traces":  {"receivers": ["otlp"], "exporters": ["debug"]},
						"metrics": {"receivers": ["otlp"], "exporters": ["debug"]},
						"logs":    {"receivers": ["otlp"], "exporters": ["debug"]}
					}
				}
			}
		}
	}`

	checkAppliedFields(t, desiredOTelCollector(sampleAppWithUID()), want)
}

func TestDashboardConfigMapName(t *testing.T) {
	app := sampleApp()
	if got, want := dashboardConfigMapName(app), "checkout-dashboard"; got != want {
		t.Errorf("dashboardConfigMapName() = %q, want %q", got, want)
	}
}

// dashboardUID must be deterministic (the same app always yields the same
// uid, so a reconcile never churns it), fit Grafana's 40-character cap, and
// contain no dot — the one character a ManagedApp name may legally carry
// (containerName's comment explains why) that a Grafana uid may not.
func TestDashboardUID(t *testing.T) {
	dotted := sampleApp()
	dotted.Name = "checkout.eu"

	first := dashboardUID(dotted)
	second := dashboardUID(dotted)
	if first != second {
		t.Errorf("dashboardUID() is not deterministic: %q then %q", first, second)
	}
	if len(first) > 40 {
		t.Errorf("dashboardUID() = %q, length %d exceeds Grafana's 40-character cap", first, len(first))
	}
	if strings.Contains(first, ".") {
		t.Errorf("dashboardUID() = %q, want no \".\" even though the app name %q has one", first, dotted.Name)
	}

	other := sampleApp()
	other.Name = "checkout-eu"
	if dashboardUID(dotted) == dashboardUID(other) {
		t.Errorf("dashboardUID() collided for distinct app names %q and %q", dotted.Name, other.Name)
	}
}

func TestDesiredDashboardConfigMap(t *testing.T) {
	app := sampleAppWithUID()

	cm, err := desiredDashboardConfigMap(app)
	if err != nil {
		t.Fatalf("desiredDashboardConfigMap() failed: %v", err)
	}

	if cm.Name == nil || *cm.Name != "checkout-dashboard" {
		t.Errorf("name = %v, want %q", cm.Name, "checkout-dashboard")
	}
	wantLabels := map[string]string{
		"app.kubernetes.io/name":       "checkout",
		"app.kubernetes.io/managed-by": "bosun",
		"grafana_dashboard":            "1",
	}
	if !reflect.DeepEqual(cm.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", cm.Labels, wantLabels)
	}
	if len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].UID == nil || *cm.OwnerReferences[0].UID != app.UID {
		t.Errorf("ownerReferences = %v, want exactly one owning %q", cm.OwnerReferences, app.UID)
	}
	if cm.OwnerReferences[0].Controller == nil || !*cm.OwnerReferences[0].Controller {
		t.Errorf("ownerReferences[0].controller = %v, want true", cm.OwnerReferences[0].Controller)
	}
	if cm.OwnerReferences[0].BlockOwnerDeletion == nil || !*cm.OwnerReferences[0].BlockOwnerDeletion {
		t.Errorf("ownerReferences[0].blockOwnerDeletion = %v, want true", cm.OwnerReferences[0].BlockOwnerDeletion)
	}
	rendered, ok := cm.Data["checkout.json"]
	if !ok {
		t.Fatalf("data has no %q key; got keys %v", "checkout.json", cm.Data)
	}
	if !json.Valid([]byte(rendered)) {
		t.Errorf("data[%q] is not valid JSON: %s", "checkout.json", rendered)
	}
}

// TestRenderDashboardCarriesTheAppsIdentity checks that the app's identity
// lands in the title and the uid, and that the output is valid JSON a real
// Grafana would accept as a dashboard. It does not exercise the
// injection-proof claim in renderDashboard's own comment, which rests on the
// API server's DNS-1123 validation of app.Name and app.Namespace rather than
// on anything this package does.
func TestRenderDashboardCarriesTheAppsIdentity(t *testing.T) {
	app := sampleApp()

	raw, err := renderDashboard(app)
	if err != nil {
		t.Fatalf("renderDashboard() failed: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("renderDashboard() output is not valid JSON (%v): %s", err, raw)
	}

	if got, want := doc["uid"], dashboardUID(app); got != want {
		t.Errorf("uid = %v, want %q", got, want)
	}
	title, ok := doc["title"].(string)
	if !ok || !strings.Contains(title, app.Name) || !strings.Contains(title, app.Namespace) {
		t.Errorf("title = %v, want it to name both %q and %q", doc["title"], app.Namespace, app.Name)
	}
}

// TestRenderDashboardPatchesTemplateVariablesByName pins down which value each
// hidden constant variable carries, keyed by the variable's own name rather
// than by its position in templating.list. Every panel's PromQL references
// $namespace and $app textually, so transposing the two would leave a
// dashboard that still renders, still parses and still passes every other
// assertion here while querying nothing — a failure only a by-name check sees.
func TestRenderDashboardPatchesTemplateVariablesByName(t *testing.T) {
	app := sampleApp()

	raw, err := renderDashboard(app)
	if err != nil {
		t.Fatalf("renderDashboard() failed: %v", err)
	}

	var doc struct {
		Templating struct {
			List []struct {
				Name    string `json:"name"`
				Query   string `json:"query"`
				Current struct {
					Value string `json:"value"`
					Text  string `json:"text"`
				} `json:"current"`
			} `json:"list"`
		} `json:"templating"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("renderDashboard() output is not valid JSON (%v): %s", err, raw)
	}

	want := map[string]string{
		"namespace": app.Namespace,
		"app":       app.Name,
	}
	seen := map[string]bool{}
	for _, variable := range doc.Templating.List {
		wantValue, expected := want[variable.Name]
		if !expected {
			continue
		}
		seen[variable.Name] = true

		if variable.Query != wantValue {
			t.Errorf("templating variable %q: query = %q, want %q", variable.Name, variable.Query, wantValue)
		}
		if variable.Current.Value != wantValue {
			t.Errorf("templating variable %q: current.value = %q, want %q", variable.Name, variable.Current.Value, wantValue)
		}
		if variable.Current.Text != wantValue {
			t.Errorf("templating variable %q: current.text = %q, want %q", variable.Name, variable.Current.Text, wantValue)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("rendered dashboard has no templating variable named %q", name)
		}
	}
}

// The API server drops an event whose note exceeds its limit, and it drops it
// silently: the broadcaster retries the create twelve times and gives up on its
// own goroutine, so the reconciler never learns. Every property below is
// therefore about what leaves this function, not about what the caller does
// with it.
//
// The passthrough case is the load-bearing one. hack/preview-e2e.sh matches
// real event messages on a live cluster and the envtest suites compare exact
// strings, so a note that already fits has to come back byte-identical — a
// marker appended "just in case" would be a silent contract change at all
// twenty emission sites.
func TestTruncateEventNoteKeepsEveryNoteWithinTheAPIServersLimit(t *testing.T) {
	// A note whose byte count lands one byte inside the budget's last rune, so
	// the naive cut would split it. Two-byte runes for the 1008-byte case and
	// three-byte runes for the 1007-byte one make the walk-back land on a
	// different byte in each, which a single width could not distinguish.
	budget := maxEventNoteBytes - len(eventNoteTruncationMarker)
	splitTwoByteRune := strings.Repeat("a", budget-1) + strings.Repeat("é", 100)
	splitThreeByteRune := strings.Repeat("a", budget-2) + strings.Repeat("€", 100)

	tests := []struct {
		name string
		note string
		// want is checked exactly when it is non-empty; the far-over cases only
		// assert the invariants every case shares.
		want string
	}{
		{
			name: "an empty note",
			note: "",
			want: "",
		},
		{
			name: "one byte under the limit",
			note: strings.Repeat("a", maxEventNoteBytes-1),
			want: strings.Repeat("a", maxEventNoteBytes-1),
		},
		{
			// Exactly at the limit is accepted by the API server: its check is
			// "longer than", not "as long as".
			name: "exactly at the limit",
			note: strings.Repeat("a", maxEventNoteBytes),
			want: strings.Repeat("a", maxEventNoteBytes),
		},
		{
			name: "one byte over the limit",
			note: strings.Repeat("a", maxEventNoteBytes+1),
			want: strings.Repeat("a", budget) + eventNoteTruncationMarker,
		},
		{
			// The case that motivated the helper: ten joined child-delete errors
			// off a full PaymentStack, flattened into one note.
			name: "far over the limit",
			note: strings.Repeat("a", 100*maxEventNoteBytes),
			want: strings.Repeat("a", budget) + eventNoteTruncationMarker,
		},
		{
			name: "the cut lands inside a two-byte rune",
			note: splitTwoByteRune,
			want: strings.Repeat("a", budget-1) + eventNoteTruncationMarker,
		},
		{
			name: "the cut lands inside a three-byte rune",
			note: splitThreeByteRune,
			want: strings.Repeat("a", budget-2) + eventNoteTruncationMarker,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateEventNote(tc.note)

			if len(got) > maxEventNoteBytes {
				t.Errorf("len(truncateEventNote(...)) = %d bytes, want at most %d", len(got), maxEventNoteBytes)
			}
			// A note cut mid-rune reaches `kubectl describe` as a replacement
			// character, which is a worse outcome than the truncation itself.
			if !utf8.ValidString(got) {
				t.Errorf("truncateEventNote(...) is not valid UTF-8: %q", got[max(0, len(got)-16):])
			}
			if got != tc.want {
				t.Errorf("truncateEventNote(...) = %q..%q, want %q..%q",
					got[:min(16, len(got))], got[max(0, len(got)-16):],
					tc.want[:min(16, len(tc.want))], tc.want[max(0, len(tc.want)-16):])
			}
		})
	}
}
