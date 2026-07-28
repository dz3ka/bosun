// These tests exercise the ManagedApp API through a real API server, because
// the behaviour under test — defaulting and validation from the kubebuilder
// markers — lives in the CRD schema the API server enforces, not in Go code.
// The external test package keeps them honest: they reach the types only the
// way a client would.
package v1alpha1_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// testNamespace is created by every control plane envtest starts, so the tests
// need no fixture of their own; per-object generated names keep them independent.
const testNamespace = "default"

// apiClient is nil unless envtest actually started. Tests read it through
// envtestClient, which turns a missing control plane into a skip rather than a
// failure, so `go test ./...` stays green without the envtest assets.
var apiClient client.Client

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

// run owns the control plane's lifetime; TestMain cannot, because os.Exit skips
// deferred calls and would leak the etcd and kube-apiserver processes.
func run(m *testing.M) int {
	// setup-envtest exports KUBEBUILDER_ASSETS (see the Makefile's test target).
	// Without it there are no binaries to start, and the API-server-backed cases
	// skip instead of failing a plain `go test ./...`.
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return m.Run()
	}

	// envtest logs through controller-runtime, which errors out if no logger is
	// set within 30s of first use; test output is the go test report, not logs.
	ctrl.SetLogger(logr.Discard())

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start envtest control plane: %v\n", err)
		return 1
	}
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop envtest control plane: %v\n", err)
		}
	}()

	scheme := runtime.NewScheme()
	if err := platformv1alpha1.AddToScheme(scheme); err != nil {
		fmt.Fprintf(os.Stderr, "add ManagedApp types to scheme: %v\n", err)
		return 1
	}
	apiClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "build client: %v\n", err)
		return 1
	}

	return m.Run()
}

func envtestClient(t *testing.T) client.Client {
	t.Helper()
	if apiClient == nil {
		t.Skip("no envtest control plane: KUBEBUILDER_ASSETS is unset; run `make test` to exercise the API server cases")
	}
	return apiClient
}

// newManagedApp builds a server-named ManagedApp so every test owns its objects
// and none depends on another's cleanup or ordering.
func newManagedApp(spec platformv1alpha1.ManagedAppSpec) *platformv1alpha1.ManagedApp {
	return &platformv1alpha1.ManagedApp{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "bosun-test-",
			Namespace:    testNamespace,
		},
		Spec: spec,
	}
}

func int32Ptr(n int32) *int32 { return &n }

// createAndRead round-trips an app through the API server and returns what the
// server stored, which is where defaulting becomes observable.
func createAndRead(ctx context.Context, t *testing.T, spec platformv1alpha1.ManagedAppSpec) platformv1alpha1.ManagedApp {
	t.Helper()
	c := envtestClient(t)

	created := newManagedApp(spec)
	if err := c.Create(ctx, created); err != nil {
		t.Fatalf("create ManagedApp: %v", err)
	}

	var stored platformv1alpha1.ManagedApp
	if err := c.Get(ctx, client.ObjectKeyFromObject(created), &stored); err != nil {
		t.Fatalf("get ManagedApp %s: %v", created.Name, err)
	}
	return stored
}

func TestManagedAppDefaultsReplicasToOneWhenOmitted(t *testing.T) {
	stored := createAndRead(t.Context(), t, platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})

	if stored.Spec.Replicas == nil {
		t.Fatal("stored Replicas = nil, want the API server to have defaulted it")
	}
	if *stored.Spec.Replicas != 1 {
		t.Errorf("stored Replicas = %d, want 1", *stored.Spec.Replicas)
	}
}

// An explicit zero must survive: scaling to nothing is a legal desired state,
// and it is the case a plain int32 field could not express.
func TestManagedAppPreservesExplicitZeroReplicas(t *testing.T) {
	stored := createAndRead(t.Context(), t, platformv1alpha1.ManagedAppSpec{
		Image:    "nginx:1.27",
		Replicas: int32Ptr(0),
	})

	if stored.Spec.Replicas == nil {
		t.Fatal("stored Replicas = nil, want an explicit 0")
	}
	if *stored.Spec.Replicas != 0 {
		t.Errorf("stored Replicas = %d, want 0", *stored.Spec.Replicas)
	}
}

// Port is defaulted rather than required because most images listen somewhere
// conventional; the default is what lets a two-line spec still yield a Service.
func TestManagedAppPortDefaulting(t *testing.T) {
	tests := []struct {
		name string
		spec platformv1alpha1.ManagedAppSpec
		want int32
	}{
		{
			name: "omitted port defaults to 8080",
			spec: platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"},
			want: 8080,
		},
		{
			name: "explicit port survives the round trip",
			spec: platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27", Port: int32Ptr(80)},
			want: 80,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stored := createAndRead(t.Context(), t, tc.spec)

			if stored.Spec.Port == nil {
				t.Fatalf("stored Port = nil, want %d", tc.want)
			}
			if *stored.Spec.Port != tc.want {
				t.Errorf("stored Port = %d, want %d", *stored.Spec.Port, tc.want)
			}
		})
	}
}

func TestManagedAppRoundTripsSpecUnchanged(t *testing.T) {
	spec := platformv1alpha1.ManagedAppSpec{Image: "ghcr.io/dz3ka/bosun:v0.1.0", Replicas: int32Ptr(3)}

	stored := createAndRead(t.Context(), t, spec)

	if stored.Spec.Image != spec.Image {
		t.Errorf("stored Image = %q, want %q", stored.Spec.Image, spec.Image)
	}
	if stored.Spec.Replicas == nil {
		t.Fatalf("stored Replicas = nil, want %d", *spec.Replicas)
	}
	if *stored.Spec.Replicas != *spec.Replicas {
		t.Errorf("stored Replicas = %d, want %d", *stored.Spec.Replicas, *spec.Replicas)
	}
}

func TestManagedAppRejectsSpecViolatingSchema(t *testing.T) {
	tests := []struct {
		name   string
		object func() client.Object
	}{
		{
			name: "empty image violates MinLength",
			object: func() client.Object {
				return newManagedApp(platformv1alpha1.ManagedAppSpec{Image: ""})
			},
		},
		{
			// The typed Spec always marshals an image key, so only an
			// unstructured object can omit the field the way the required
			// marker guards against.
			name:   "absent image violates required",
			object: managedAppWithoutImage,
		},
		{
			// Same reason as above: a typed ManagedApp always marshals a spec
			// object, so only an unstructured object can leave the key out and
			// reach the `required: [spec]` rule at the top of the schema.
			name:   "absent spec violates required",
			object: managedAppWithoutSpec,
		},
		{
			name: "negative replicas violates Minimum",
			object: func() client.Object {
				return newManagedApp(platformv1alpha1.ManagedAppSpec{
					Image:    "nginx:1.27",
					Replicas: int32Ptr(-1),
				})
			},
		},
		{
			// 0 and 65536 sit one step outside the TCP port range; a Service
			// built from either would be rejected far later, at reconcile time.
			name: "port below the TCP range violates Minimum",
			object: func() client.Object {
				return newManagedApp(platformv1alpha1.ManagedAppSpec{
					Image: "nginx:1.27",
					Port:  int32Ptr(0),
				})
			},
		},
		{
			name: "port above the TCP range violates Maximum",
			object: func() client.Object {
				return newManagedApp(platformv1alpha1.ManagedAppSpec{
					Image: "nginx:1.27",
					Port:  int32Ptr(65536),
				})
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := envtestClient(t)

			err := c.Create(t.Context(), tc.object())
			if err == nil {
				t.Fatal("create succeeded, want the API server to reject the object")
			}
			if !apierrors.IsInvalid(err) {
				t.Fatalf("create error = %v, want an Invalid (schema validation) error", err)
			}
		})
	}
}

func managedAppWithoutImage() client.Object {
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(platformv1alpha1.GroupVersion.WithKind("ManagedApp"))
	app.SetNamespace(testNamespace)
	app.SetGenerateName("bosun-test-")
	app.Object["spec"] = map[string]any{"replicas": int64(1)}
	return app
}

func managedAppWithoutSpec() client.Object {
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(platformv1alpha1.GroupVersion.WithKind("ManagedApp"))
	app.SetNamespace(testNamespace)
	app.SetGenerateName("bosun-test-")
	return app
}

// The status subresource is what keeps the reconciler from fighting whoever
// edits the spec: status reaches the server only through /status, so a client
// PUTting the whole object cannot clobber observed state, and the reconciler
// writing status cannot revert a spec change it has not seen yet. Both halves
// of that split are asserted here, because only the pairing proves the
// subresource is live — a CRD without it would pass the second check alone.
func TestManagedAppStatusIsWritableOnlyThroughTheStatusSubresource(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)

	app := newManagedApp(platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := c.Create(ctx, app); err != nil {
		t.Fatalf("create ManagedApp: %v", err)
	}
	key := client.ObjectKeyFromObject(app)

	setStatus(t, app)
	if err := c.Update(ctx, app); err != nil {
		t.Fatalf("update ManagedApp: %v", err)
	}

	var afterUpdate platformv1alpha1.ManagedApp
	if err := c.Get(ctx, key, &afterUpdate); err != nil {
		t.Fatalf("get ManagedApp %s after Update: %v", key.Name, err)
	}
	if afterUpdate.Status.ObservedGeneration != 0 {
		t.Errorf("ObservedGeneration after main-resource Update = %d, want 0 (the API server drops status)",
			afterUpdate.Status.ObservedGeneration)
	}
	if got := len(afterUpdate.Status.Conditions); got != 0 {
		t.Errorf("condition count after main-resource Update = %d, want 0 (the API server drops status)", got)
	}

	setStatus(t, &afterUpdate)
	if err := c.Status().Update(ctx, &afterUpdate); err != nil {
		t.Fatalf("update ManagedApp status: %v", err)
	}

	var afterStatusUpdate platformv1alpha1.ManagedApp
	if err := c.Get(ctx, key, &afterStatusUpdate); err != nil {
		t.Fatalf("get ManagedApp %s after Status().Update: %v", key.Name, err)
	}
	if want := afterUpdate.Generation; afterStatusUpdate.Status.ObservedGeneration != want {
		t.Errorf("ObservedGeneration = %d, want %d", afterStatusUpdate.Status.ObservedGeneration, want)
	}

	ready := meta.FindStatusCondition(afterStatusUpdate.Status.Conditions, platformv1alpha1.ConditionReady)
	if ready == nil {
		t.Fatalf("no %q condition, want one", platformv1alpha1.ConditionReady)
	}
	if ready.Status != metav1.ConditionTrue {
		t.Errorf("%s condition status = %q, want %q", platformv1alpha1.ConditionReady, ready.Status, metav1.ConditionTrue)
	}
	if ready.Reason != readyReason {
		t.Errorf("%s condition reason = %q, want %q", platformv1alpha1.ConditionReady, ready.Reason, readyReason)
	}

	if progressing := meta.FindStatusCondition(afterStatusUpdate.Status.Conditions, platformv1alpha1.ConditionProgressing); progressing == nil {
		t.Errorf("no %q condition, want one", platformv1alpha1.ConditionProgressing)
	}
}

// readyReason stands in for the reason the reconciler will supply; the API
// package deliberately owns condition types only, not reasons.
const readyReason = "AllReplicasAvailable"

// setStatus fills every status field so a dropped write is observable in both
// the scalar and the list-typed half of the struct.
func setStatus(t *testing.T, app *platformv1alpha1.ManagedApp) {
	t.Helper()
	app.Status.ObservedGeneration = app.Generation
	meta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
		Type:    platformv1alpha1.ConditionReady,
		Status:  metav1.ConditionTrue,
		Reason:  readyReason,
		Message: "1/1 replicas available",
	})
	meta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
		Type:   platformv1alpha1.ConditionProgressing,
		Status: metav1.ConditionFalse,
		Reason: "RolloutComplete",
	})
}
