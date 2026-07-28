// These tests exercise the reconciler against a real kube-apiserver, because
// almost everything worth proving about it is API-server behaviour: server-side
// defaulting, owner references, the status subresource, resourceVersion churn,
// and which names a Service will refuse. The external test package keeps them
// honest — they reach the controller only the way cmd/main.go does.
//
// envtest starts etcd and kube-apiserver and nothing else: no
// kube-controller-manager, no scheduler, no kubelet. So no Deployment ever
// becomes available on its own and no pod ever runs. Every test here is written
// around that: reconciles are invoked directly rather than waited for, and the
// one case that needs an available Deployment writes that status itself.
package controller_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
	"github.com/dz3ka/bosun/internal/controller"
)

// Event reasons, restated as the literals a user would read out of
// `kubectl describe`. The controller's own constants are unexported, and an
// external test asserting on them would be asserting on a variable name rather
// than on the string that reaches the cluster.
const (
	eventReasonCreated             = "Created"
	eventReasonAvailable           = "Available"
	eventReasonReconcileFailed     = "ReconcileFailed"
	conditionReasonReconcileFailed = "ReconcileFailed"
	conditionReasonAvailable       = "Available"
)

// pollInterval/pollTimeout bound the one test that waits on a running manager.
// Everything else is synchronous by construction.
const (
	pollInterval = 50 * time.Millisecond
	pollTimeout  = 30 * time.Second
)

// restConfig, testScheme and apiClient are nil unless envtest actually started.
// Tests reach them through envtestClient, which turns a missing control plane
// into a skip rather than a failure, so `go test ./...` stays green without the
// envtest assets.
var (
	restConfig *rest.Config
	testScheme *runtime.Scheme
	apiClient  client.Client
)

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

	// envtest and the manager log through controller-runtime, which errors out
	// if no logger is set within 30s of first use; test output is the go test
	// report, not logs.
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

	// Both halves are needed: client-go's scheme for the Deployment, Service and
	// Event the controller writes, and the platform scheme for the ManagedApp it
	// reads and for the owner references it stamps.
	testScheme = runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(testScheme); err != nil {
		fmt.Fprintf(os.Stderr, "add built-in types to scheme: %v\n", err)
		return 1
	}
	if err := platformv1alpha1.AddToScheme(testScheme); err != nil {
		fmt.Fprintf(os.Stderr, "add ManagedApp types to scheme: %v\n", err)
		return 1
	}

	// Uncached on purpose: an informer-backed client would make every assertion
	// a question about cache freshness rather than about the reconciler.
	apiClient, err = client.New(cfg, client.Options{Scheme: testScheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "build client: %v\n", err)
		return 1
	}
	restConfig = cfg

	return m.Run()
}

// int32Ptr is redeclared here rather than shared with the internal test file:
// this is the external test package, and reaching into the package under test
// for a helper is exactly what the split exists to prevent.
func int32Ptr(n int32) *int32 { return &n }

func envtestClient(t *testing.T) client.Client {
	t.Helper()
	if apiClient == nil {
		t.Skip("no envtest control plane: KUBEBUILDER_ASSETS is unset; run `make test` to exercise the API server cases")
	}
	return apiClient
}

// newNamespace gives each test its own namespace so none depends on another's
// cleanup or ordering.
//
// It is never deleted: envtest runs no namespace controller, so a deleted
// namespace would sit in Terminating forever and never release its contents.
// The whole control plane goes away at the end of the run instead.
func newNamespace(ctx context.Context, t *testing.T, c client.Client) string {
	t.Helper()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bosun-test-"}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	return ns.Name
}

// writeCountingClient counts the writes a reconcile issues.
//
// It exists because resourceVersion cannot prove "no write happened": the API
// server detects a no-op update and returns the stored object without bumping
// it, so an idempotence test built on resourceVersion alone stays green even for
// a reconciler that writes on every single pass. The count is the proof; the
// resourceVersion checks stay as the user-visible half of the same claim.
type writeCountingClient struct {
	client.Client

	// A pointer because the wrapper is stored by value in the reconciler and
	// controller-runtime hands it around by value too.
	writes *int
}

func (c writeCountingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	*c.writes++
	return c.Client.Create(ctx, obj, opts...)
}

func (c writeCountingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	*c.writes++
	return c.Client.Update(ctx, obj, opts...)
}

func (c writeCountingClient) Patch(
	ctx context.Context,
	obj client.Object,
	patch client.Patch,
	opts ...client.PatchOption,
) error {
	*c.writes++
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func (c writeCountingClient) Status() client.SubResourceWriter {
	return writeCountingStatusWriter{SubResourceWriter: c.Client.Status(), writes: c.writes}
}

type writeCountingStatusWriter struct {
	client.SubResourceWriter

	writes *int
}

func (w writeCountingStatusWriter) Update(
	ctx context.Context,
	obj client.Object,
	opts ...client.SubResourceUpdateOption,
) error {
	*w.writes++
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

// newReconciler builds the reconciler under test, a recorder whose events the
// caller can read back, and a counter of the writes it issued.
//
// record.NewFakeRecorder is used rather than a broadcaster wired to the API
// server because a broadcaster delivers asynchronously, which would turn every
// event assertion into a poll; the one test that runs a real manager checks the
// API-server-side Event objects instead.
func newReconciler(t *testing.T) (*controller.ManagedAppReconciler, *record.FakeRecorder, *int) {
	t.Helper()

	writes := new(int)
	recorder := record.NewFakeRecorder(32)
	reconciler := &controller.ManagedAppReconciler{
		Client:   writeCountingClient{Client: envtestClient(t), writes: writes},
		Recorder: recorder,
	}
	return reconciler, recorder, writes
}

// createApp stores a ManagedApp and returns what the API server made of it,
// which is where the CRD's defaulting becomes visible.
func createApp(
	ctx context.Context,
	t *testing.T,
	namespace, name string,
	spec platformv1alpha1.ManagedAppSpec,
) *platformv1alpha1.ManagedApp {
	t.Helper()

	app := &platformv1alpha1.ManagedApp{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       spec,
	}
	if name == "" {
		app.GenerateName = "bosun-test-"
	}
	if err := envtestClient(t).Create(ctx, app); err != nil {
		t.Fatalf("create ManagedApp: %v", err)
	}
	return app
}

// reconcileOnce drives a single pass and returns its error, so a test can
// assert on both the successful and the failing shapes. It fails the test if
// the reconciler ever asks for a timed requeue: a level-triggered controller
// with Owns() watches has nothing to poll for.
func reconcileOnce(
	ctx context.Context,
	t *testing.T,
	r *controller.ManagedAppReconciler,
	namespace, name string,
) error {
	t.Helper()

	result, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: namespace, Name: name},
	})
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want 0 (the Owns() watch is the only trigger)", result.RequeueAfter)
	}
	return err
}

// recordedReasons drains the fake recorder. FakeRecorder formats each event as
// "<type> <reason> <message>", so the first two fields are what a test asserts
// on and the message is left to the humans reading kubectl describe.
func recordedReasons(t *testing.T, recorder *record.FakeRecorder) []string {
	t.Helper()

	var reasons []string
	for {
		select {
		case raw := <-recorder.Events:
			fields := strings.SplitN(raw, " ", 3)
			if len(fields) < 2 {
				t.Fatalf("malformed recorded event %q, want \"<type> <reason> <message>\"", raw)
			}
			reasons = append(reasons, fields[0]+" "+fields[1])
		default:
			return reasons
		}
	}
}

func containsReason(reasons []string, want string) bool {
	for _, reason := range reasons {
		if reason == want {
			return true
		}
	}
	return false
}

func getDeployment(ctx context.Context, t *testing.T, namespace, name string) *appsv1.Deployment {
	t.Helper()

	var dep appsv1.Deployment
	if err := envtestClient(t).Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &dep); err != nil {
		t.Fatalf("get Deployment %s/%s: %v", namespace, name, err)
	}
	return &dep
}

func getService(ctx context.Context, t *testing.T, namespace, name string) *corev1.Service {
	t.Helper()

	var svc corev1.Service
	if err := envtestClient(t).Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &svc); err != nil {
		t.Fatalf("get Service %s/%s: %v", namespace, name, err)
	}
	return &svc
}

func getApp(ctx context.Context, t *testing.T, namespace, name string) *platformv1alpha1.ManagedApp {
	t.Helper()

	var app platformv1alpha1.ManagedApp
	if err := envtestClient(t).Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &app); err != nil {
		t.Fatalf("get ManagedApp %s/%s: %v", namespace, name, err)
	}
	return &app
}

func int32Value(t *testing.T, p *int32, what string) int32 {
	t.Helper()
	if p == nil {
		t.Fatalf("%s = nil, want a value", what)
	}
	return *p
}

// assertControllerOwnedBy checks the full owner reference, not just its
// presence: Controller distinguishes the one owner that reconciles the object
// from bystanders, and BlockOwnerDeletion is what makes deleting the ManagedApp
// wait for its children instead of orphaning them.
func assertControllerOwnedBy(t *testing.T, refs []metav1.OwnerReference, app *platformv1alpha1.ManagedApp) {
	t.Helper()

	if len(refs) != 1 {
		t.Fatalf("owner reference count = %d, want 1", len(refs))
	}
	ref := refs[0]

	if want := platformv1alpha1.SchemeGroupVersion.String(); ref.APIVersion != want {
		t.Errorf("owner APIVersion = %q, want %q", ref.APIVersion, want)
	}
	if ref.Kind != "ManagedApp" {
		t.Errorf("owner Kind = %q, want %q", ref.Kind, "ManagedApp")
	}
	if ref.Name != app.Name {
		t.Errorf("owner Name = %q, want %q", ref.Name, app.Name)
	}
	if ref.UID != app.UID {
		t.Errorf("owner UID = %q, want %q", ref.UID, app.UID)
	}
	if ref.Controller == nil || !*ref.Controller {
		t.Errorf("owner Controller = %v, want true", ref.Controller)
	}
	if ref.BlockOwnerDeletion == nil || !*ref.BlockOwnerDeletion {
		t.Errorf("owner BlockOwnerDeletion = %v, want true", ref.BlockOwnerDeletion)
	}
}

func wantSelectorLabels(appName string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       appName,
		"app.kubernetes.io/managed-by": "bosun",
	}
}

func assertLabels(t *testing.T, got, want map[string]string, what string) {
	t.Helper()

	if len(got) != len(want) {
		t.Errorf("%s = %v, want %v", what, got, want)
		return
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s[%q] = %q, want %q", what, key, got[key], value)
		}
	}
}

func TestReconcileCreatesTheOwnedDeploymentAndService(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{
		Image:    "nginx:1.27",
		Replicas: int32Ptr(2),
		Port:     int32Ptr(9090),
	})

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	t.Run("the Deployment carries the spec bosun owns", func(t *testing.T) {
		dep := getDeployment(ctx, t, namespace, app.Name)

		if got := int32Value(t, dep.Spec.Replicas, "Deployment replicas"); got != 2 {
			t.Errorf("Deployment replicas = %d, want 2", got)
		}
		if len(dep.Spec.Template.Spec.Containers) != 1 {
			t.Fatalf("container count = %d, want 1", len(dep.Spec.Template.Spec.Containers))
		}
		container := dep.Spec.Template.Spec.Containers[0]
		if container.Image != "nginx:1.27" {
			t.Errorf("container image = %q, want %q", container.Image, "nginx:1.27")
		}
		if len(container.Ports) != 1 {
			t.Fatalf("container port count = %d, want 1", len(container.Ports))
		}
		if container.Ports[0].ContainerPort != 9090 {
			t.Errorf("container port = %d, want 9090", container.Ports[0].ContainerPort)
		}
		if dep.Spec.Selector == nil {
			t.Fatal("Deployment selector = nil, want the bosun selector labels")
		}
		assertLabels(t, dep.Spec.Selector.MatchLabels, wantSelectorLabels(app.Name), "Deployment selector")
		assertLabels(t, dep.Spec.Template.Labels, wantSelectorLabels(app.Name), "pod template labels")
	})

	t.Run("the Service publishes the same port and selects the same pods", func(t *testing.T) {
		svc := getService(ctx, t, namespace, app.Name)

		if len(svc.Spec.Ports) != 1 {
			t.Fatalf("Service port count = %d, want 1", len(svc.Spec.Ports))
		}
		if svc.Spec.Ports[0].Port != 9090 {
			t.Errorf("Service port = %d, want 9090", svc.Spec.Ports[0].Port)
		}
		if got := svc.Spec.Ports[0].TargetPort.IntValue(); got != 9090 {
			t.Errorf("Service targetPort = %d, want 9090", got)
		}
		assertLabels(t, svc.Spec.Selector, wantSelectorLabels(app.Name), "Service selector")
	})

	// The failure this covers was found with `kubectl get deploy,svc -l
	// app.kubernetes.io/managed-by=bosun` returning nothing: a label selector
	// matches metadata.labels, so labelling only spec.selector and the pod
	// template leaves the operator's own fleet unenumerable.
	t.Run("both objects are selectable by the labels bosun stamps", func(t *testing.T) {
		selector := client.MatchingLabels{"app.kubernetes.io/managed-by": "bosun"}

		var deployments appsv1.DeploymentList
		if err := c.List(ctx, &deployments, client.InNamespace(namespace), selector); err != nil {
			t.Fatalf("list Deployments by the bosun label: %v", err)
		}
		if len(deployments.Items) != 1 {
			t.Errorf("Deployments matching %v = %d, want 1", selector, len(deployments.Items))
		}

		var services corev1.ServiceList
		if err := c.List(ctx, &services, client.InNamespace(namespace), selector); err != nil {
			t.Fatalf("list Services by the bosun label: %v", err)
		}
		if len(services.Items) != 1 {
			t.Errorf("Services matching %v = %d, want 1", selector, len(services.Items))
		}

		assertLabels(t, getDeployment(ctx, t, namespace, app.Name).Labels,
			wantSelectorLabels(app.Name), "Deployment labels")
		assertLabels(t, getService(ctx, t, namespace, app.Name).Labels,
			wantSelectorLabels(app.Name), "Service labels")
	})

	t.Run("both objects are controller-owned by the ManagedApp", func(t *testing.T) {
		assertControllerOwnedBy(t, getDeployment(ctx, t, namespace, app.Name).OwnerReferences, app)
		assertControllerOwnedBy(t, getService(ctx, t, namespace, app.Name).OwnerReferences, app)
	})

	t.Run("each creation is announced once", func(t *testing.T) {
		reasons := recordedReasons(t, recorder)

		var created int
		for _, reason := range reasons {
			if reason == corev1.EventTypeNormal+" "+eventReasonCreated {
				created++
			}
		}
		if created != 2 {
			t.Errorf("Created events = %d, want 2 (Deployment and Service); got %v", created, reasons)
		}
	})
}

// Idempotence is what keeps a level-triggered controller from feeding itself:
// every write wakes its own watch, so a reconciler that rewrites unchanged
// objects reconciles forever at whatever rate the rate limiter allows.
//
// "No error" would not prove it, and neither would resourceVersion on its own —
// the API server drops a no-op update without bumping it. So the write count is
// the assertion that would fail, and the resourceVersions are the user-visible
// half of the same claim.
func TestReconcileIsIdempotent(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, writes := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if *writes == 0 {
		t.Fatal("writes on the first Reconcile = 0, want the Deployment, Service and status writes")
	}
	depVersion := getDeployment(ctx, t, namespace, app.Name).ResourceVersion
	svcVersion := getService(ctx, t, namespace, app.Name).ResourceVersion
	appVersion := getApp(ctx, t, namespace, app.Name).ResourceVersion
	recordedReasons(t, recorder)
	*writes = 0

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	if *writes != 0 {
		t.Errorf("writes on an unchanged Reconcile = %d, want 0", *writes)
	}
	if got := getDeployment(ctx, t, namespace, app.Name).ResourceVersion; got != depVersion {
		t.Errorf("Deployment resourceVersion = %q, want %q (no write on an unchanged reconcile)", got, depVersion)
	}
	if got := getService(ctx, t, namespace, app.Name).ResourceVersion; got != svcVersion {
		t.Errorf("Service resourceVersion = %q, want %q (no write on an unchanged reconcile)", got, svcVersion)
	}
	if got := getApp(ctx, t, namespace, app.Name).ResourceVersion; got != appVersion {
		t.Errorf("ManagedApp resourceVersion = %q, want %q (no status write when nothing changed)", got, appVersion)
	}
	if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
		t.Errorf("events on an unchanged reconcile = %v, want none", reasons)
	}
}

// Drift correction is the reason this is a controller and not a one-shot
// installer: whatever edits the owned Deployment, the next reconcile puts the
// fields bosun owns back.
func TestReconcileRestoresDriftOnTheOwnedDeployment(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{
		Image:    "nginx:1.27",
		Replicas: int32Ptr(2),
	})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}

	drifted := getDeployment(ctx, t, namespace, app.Name)
	drifted.Spec.Template.Spec.Containers[0].Image = "someone-elses/image:latest"
	drifted.Spec.Replicas = int32Ptr(7)
	if err := c.Update(ctx, drifted); err != nil {
		t.Fatalf("hand-edit Deployment: %v", err)
	}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile after drift: %v", err)
	}

	restored := getDeployment(ctx, t, namespace, app.Name)
	if got := restored.Spec.Template.Spec.Containers[0].Image; got != "nginx:1.27" {
		t.Errorf("container image = %q, want %q", got, "nginx:1.27")
	}
	if got := int32Value(t, restored.Spec.Replicas, "Deployment replicas"); got != 2 {
		t.Errorf("Deployment replicas = %d, want 2", got)
	}
}

// Nothing runs under envtest, so the honest first report is "not ready yet":
// the Deployment exists but no replica is available. What is under test is that
// the report reaches the API server through the status subresource at all.
func TestReconcileRecordsObservedGenerationAndConditions(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	stored := getApp(ctx, t, namespace, app.Name)
	if stored.Status.ObservedGeneration != stored.Generation {
		t.Errorf("ObservedGeneration = %d, want %d", stored.Status.ObservedGeneration, stored.Generation)
	}

	ready := meta.FindStatusCondition(stored.Status.Conditions, platformv1alpha1.ConditionReady)
	if ready == nil {
		t.Fatalf("no %q condition, want one", platformv1alpha1.ConditionReady)
	}
	if ready.Status != metav1.ConditionFalse {
		t.Errorf("%s status = %q, want %q (envtest runs no Deployment controller)",
			platformv1alpha1.ConditionReady, ready.Status, metav1.ConditionFalse)
	}
	if ready.ObservedGeneration != stored.Generation {
		t.Errorf("%s observedGeneration = %d, want %d",
			platformv1alpha1.ConditionReady, ready.ObservedGeneration, stored.Generation)
	}

	progressing := meta.FindStatusCondition(stored.Status.Conditions, platformv1alpha1.ConditionProgressing)
	if progressing == nil {
		t.Fatalf("no %q condition, want one", platformv1alpha1.ConditionProgressing)
	}
	if progressing.Status != metav1.ConditionTrue {
		t.Errorf("%s status = %q, want %q", platformv1alpha1.ConditionProgressing, progressing.Status, metav1.ConditionTrue)
	}
}

// The one accepted fake in this file. envtest has no Deployment controller, so
// the only way to reach the branch that flips Ready to True — the branch a user
// actually waits for — is to write the Deployment status the missing controller
// would have written.
func TestReconcileMarksTheAppReadyWhenAllReplicasAreAvailable(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	recordedReasons(t, recorder)

	dep := getDeployment(ctx, t, namespace, app.Name)
	dep.Status.ObservedGeneration = dep.Generation
	dep.Status.Replicas = 1
	dep.Status.ReadyReplicas = 1
	dep.Status.AvailableReplicas = 1
	// updatedReplicas too, because that is what the missing controller would
	// report for a settled Deployment. Without it the derived status would be the
	// one for a rollout that has not finished — available, but still outstanding.
	dep.Status.UpdatedReplicas = 1
	if err := c.Status().Update(ctx, dep); err != nil {
		t.Fatalf("write Deployment status: %v", err)
	}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile after the Deployment became available: %v", err)
	}

	ready := meta.FindStatusCondition(getApp(ctx, t, namespace, app.Name).Status.Conditions, platformv1alpha1.ConditionReady)
	if ready == nil {
		t.Fatalf("no %q condition, want one", platformv1alpha1.ConditionReady)
	}
	if ready.Status != metav1.ConditionTrue {
		t.Errorf("%s status = %q, want %q", platformv1alpha1.ConditionReady, ready.Status, metav1.ConditionTrue)
	}
	if ready.Reason != conditionReasonAvailable {
		t.Errorf("%s reason = %q, want %q", platformv1alpha1.ConditionReady, ready.Reason, conditionReasonAvailable)
	}

	// The settled end state: nothing left to roll out, so Progressing has to come
	// back down. A Ready=True that still reports Progressing=True would never let
	// a caller tell "done" from "mid-rollout".
	progressing := meta.FindStatusCondition(
		getApp(ctx, t, namespace, app.Name).Status.Conditions, platformv1alpha1.ConditionProgressing)
	if progressing == nil {
		t.Fatalf("no %q condition, want one", platformv1alpha1.ConditionProgressing)
	}
	if progressing.Status != metav1.ConditionFalse {
		t.Errorf("%s status = %q, want %q", platformv1alpha1.ConditionProgressing, progressing.Status, metav1.ConditionFalse)
	}

	want := corev1.EventTypeNormal + " " + eventReasonAvailable
	if reasons := recordedReasons(t, recorder); !containsReason(reasons, want) {
		t.Errorf("recorded events = %v, want one %q", reasons, want)
	}
}

// A known limitation turned into coverage: a ManagedApp's name is a DNS-1123
// subdomain and may contain dots, but a Service name must be a DNS-1035 label
// and may not. Such a CR is accepted by the API server and then fails at
// reconcile time — which is exactly the shape of failure the status conditions
// and the Warning event exist to explain.
func TestReconcileReportsAServiceNameTheAPIServerRejects(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "my.app", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})

	err := reconcileOnce(ctx, t, reconciler, namespace, app.Name)
	if err == nil {
		t.Fatal("Reconcile error = nil, want the Service creation failure surfaced for backoff")
	}
	if !strings.Contains(err.Error(), "ensure Service") {
		t.Errorf("Reconcile error = %v, want it to name the Service it could not ensure", err)
	}

	// The Deployment write succeeded, so the failure really is the Service's.
	getDeployment(ctx, t, namespace, app.Name)

	ready := meta.FindStatusCondition(getApp(ctx, t, namespace, app.Name).Status.Conditions, platformv1alpha1.ConditionReady)
	if ready == nil {
		t.Fatalf("no %q condition, want one", platformv1alpha1.ConditionReady)
	}
	if ready.Status != metav1.ConditionFalse {
		t.Errorf("%s status = %q, want %q", platformv1alpha1.ConditionReady, ready.Status, metav1.ConditionFalse)
	}
	if ready.Reason != conditionReasonReconcileFailed {
		t.Errorf("%s reason = %q, want %q", platformv1alpha1.ConditionReady, ready.Reason, conditionReasonReconcileFailed)
	}

	want := corev1.EventTypeWarning + " " + eventReasonReconcileFailed
	if reasons := recordedReasons(t, recorder); !containsReason(reasons, want) {
		t.Errorf("recorded events = %v, want one %q", reasons, want)
	}
}

// A deleted ManagedApp is not an error and needs no requeue: the owner
// references make the API server's garbage collector delete the children, which
// is why this controller has no finalizer.
func TestReconcileIgnoresADeletedManagedApp(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	result, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: namespace, Name: "already-deleted"},
	})
	if err != nil {
		t.Errorf("Reconcile error = %v, want nil", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("Reconcile result = %+v, want the zero Result (no requeue)", result)
	}
	if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
		t.Errorf("recorded events = %v, want none", reasons)
	}
}

// The only test that runs a real manager, and the only proof that the loop is
// level-triggered: deleting the owned Deployment is a change to the *child*, so
// nothing but the Owns() watch can turn it back into a reconcile of the parent.
//
// It is confined to its own namespace via cache.Options so the running manager
// cannot see — or race — the objects the direct-invocation tests above create.
func TestOwnedDeploymentIsRecreatedByWatch(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	// Name validation is a process-global registry in controller-runtime, so a
	// second manager in the same test binary (`go test -count=2`) would be
	// rejected for reusing the name. Production keeps the check.
	skipNameValidation := true
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:     testScheme,
		Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: crconfig.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		t.Fatalf("build manager: %v", err)
	}

	reconciler := &controller.ManagedAppReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorderFor("managedapp-controller"),
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		t.Fatalf("set up controller: %v", err)
	}

	// t.Context() is cancelled just before cleanups run, so the join below
	// returns once the manager has shut down — no leaked goroutine racing the
	// next test, and no t.Errorf from a goroutine after the test finished.
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		if err := <-stopped; err != nil {
			t.Errorf("manager exited with error: %v", err)
		}
	})

	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("manager cache did not sync")
	}

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})

	original := waitForDeployment(ctx, t, namespace, app.Name, "")
	if err := c.Delete(ctx, original); err != nil {
		t.Fatalf("delete owned Deployment: %v", err)
	}

	recreated := waitForDeployment(ctx, t, namespace, app.Name, original.UID)
	if recreated.UID == original.UID {
		t.Errorf("recreated Deployment UID = %q, want a different object", recreated.UID)
	}

	// The manager wires a real broadcaster, so here — unlike the direct-invocation
	// tests — the events are Event objects in the API server.
	waitForEventReason(ctx, t, namespace, eventReasonCreated)
}

// waitForDeployment polls until a Deployment exists whose UID differs from
// notUID, so "it came back" cannot be satisfied by the object we are waiting
// for the garbage collector to remove.
func waitForDeployment(
	ctx context.Context,
	t *testing.T,
	namespace, name string,
	notUID types.UID,
) *appsv1.Deployment {
	t.Helper()

	var found appsv1.Deployment
	err := wait.PollUntilContextTimeout(ctx, pollInterval, pollTimeout, true,
		func(ctx context.Context) (bool, error) {
			var dep appsv1.Deployment
			if err := apiClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &dep); err != nil {
				// Any error here is "not yet": NotFound before the controller has
				// created it, and a transient failure is retried by the next tick.
				return false, nil
			}
			if dep.UID == notUID {
				return false, nil
			}
			found = dep
			return true, nil
		})
	if err != nil {
		t.Fatalf("wait for Deployment %s/%s: %v", namespace, name, err)
	}
	return &found
}

func waitForEventReason(ctx context.Context, t *testing.T, namespace, reason string) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, pollInterval, pollTimeout, true,
		func(ctx context.Context) (bool, error) {
			var events corev1.EventList
			if err := apiClient.List(ctx, &events, client.InNamespace(namespace)); err != nil {
				return false, nil
			}
			for _, event := range events.Items {
				if event.Reason == reason {
					return true, nil
				}
			}
			return false, nil
		})
	if err != nil {
		t.Fatalf("wait for an Event with reason %q in %s: %v", reason, namespace, err)
	}
}
