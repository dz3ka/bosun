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
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
	"github.com/dz3ka/bosun/internal/controller"
)

// Event reasons, restated as the literals a user would read out of
// `kubectl describe`. The controller's own constants are unexported, and an
// external test asserting on them would be asserting on a variable name rather
// than on the string that reaches the cluster.
// Event actions, restated as literals for the reason the reasons are: what
// reaches the cluster is a string, and the controller's constants are
// unexported. Only the real-manager tests can assert on these at all — the fake
// recorder throws the action away.
const (
	eventActionConverging  = "Converging"
	eventActionTearingDown = "TearingDown"
)

const (
	eventReasonCreated             = "Created"
	eventReasonDeleted             = "Deleted"
	eventReasonAvailable           = "Available"
	eventReasonReconcileFailed     = "ReconcileFailed"
	conditionReasonReconcileFailed = "ReconcileFailed"
	conditionReasonAvailable       = "Available"
)

// ownedObjectCount is how many objects one converged ManagedApp owns: the
// Deployment and the Service that run it, plus the ServiceMonitor,
// PrometheusRule, dashboard ConfigMap and OpenTelemetryCollector that observe
// it. It is the designed number of applies per pass and of Deleted events on
// the tearing-down one — two claims that must move together, which is why they
// read one constant rather than two literals.
//
// Created events are *not* one per owned object; narratedCreateCount is.
const ownedObjectCount = 6

// narratedCreateCount is how many owned objects announce their own creation: the
// two the controller Owns(), whose pre-read rides an informer that already exists.
// The other four are applied unannounced — see applyUnstructured. Deletes still
// number ownedObjectCount, because a DELETE needs no pre-read.
const narratedCreateCount = 2

// managedAppFinalizer is restated for the same reason as the event reasons: what
// the API server stores on the CR is a string, and it is the string — not the
// controller's unexported constant — that decides whether a delete waits. A test
// reading the constant would keep passing if the value on the object changed.
const managedAppFinalizer = "platform.bosun.dev/managedapp-teardown"

// Field manager names, restated for the same reason the event reasons above are:
// what the API server records in .metadata.managedFields is a string, and a test
// that read the controller's constant would assert a variable name instead of
// the identity every apply is filed under.
//
// m1FieldManager is not bosun's — it stands in for whatever wrote the Deployment
// before this milestone. M1 used controllerutil.CreateOrUpdate, whose Create and
// Update land under whichever manager name the client sends, so the tests pick a
// plausible one and set it explicitly (controllerutil.CreateOrUpdate takes no
// options, so the alternative would be a name the API server derives from the
// User-Agent — real, but not assertable).
const (
	bosunFieldManager = "bosun-managedapp-controller"
	m1FieldManager    = "manager"

	// The container bosun configures, restated for the same reason: the
	// controller's constant is unexported, and the name is a list-map key the API
	// server records in managedFields, so it is API surface here.
	bosunContainerName = "app"
)

// The log line that says an apply changed something. A converged reconcile must
// not emit it: it is the operator's only cheap signal that two field managers
// are trading writes, so a controller that logs it forever is a controller
// writing forever.
const logOwnedObjectConverged = "Owned object converged"

// The log line that says an owned object was skipped because its CRD is not
// installed. It is the whole of what a tolerated missing CRD leaves behind — no
// event, no condition, no object — so it is also the only way an operator finds
// out that nothing is scraping the app they just deployed.
const logOwnedObjectSkipped = "Owned object skipped: its CRD is not installed on this cluster"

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
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases"),
			// Third-party schemas bosun writes but does not own. See the provenance
			// headers in that directory; no CloudNativePG or Redpanda operator runs
			// here, only their CRDs, so the API server validates bosun's writes.
			filepath.Join("..", "..", "config", "crd", "vendor"),
		},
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

// writeCounts separates the two kinds of request a reconcile can issue, because
// server-side apply changed what idempotence means. Under CreateOrUpdate the
// claim was "an unchanged reconcile issues no write at all". Under SSA the
// reconciler applies both owned objects unconditionally on every pass and lets
// the API server resolve an unchanged apply to a no-op, so the claim is now "an
// unchanged reconcile mutates nothing": a fixed, small number of applies, and
// zero of everything else. A single conflated counter cannot state that — it
// would either forbid the applies the design requires or permit the mutations it
// forbids.
type writeCounts struct {
	// applies counts server-side apply requests. One per owned object per pass
	// is the designed steady state; more means the reconciler is applying in a
	// loop of its own.
	applies int

	// mutations counts every other write — Create, Update, Patch and status
	// Update. Any of these on a converged reconcile is a defect.
	mutations int

	// patches counts the Patch requests inside that total, separately, because
	// exactly one thing issues them: the conditional strategic-merge prune of the
	// Service's port list. Conflated into mutations it would still fail an
	// unconditional prune, but it would fail saying "some write happened" rather
	// than naming the write, and this is the one counter whose designed value is
	// zero on every pass that has nothing to prune.
	patches int
}

// writeCountingClient counts the requests a reconcile issues.
//
// It exists because resourceVersion cannot prove "no write happened": the API
// server detects a no-op write and returns the stored object without bumping it,
// so an idempotence test built on resourceVersion alone stays green even for a
// reconciler that writes on every single pass. The counts are the proof; the
// resourceVersion checks stay as the user-visible half of the same claim.
//
// Apply must be overridden even though it only increments a counter: without it
// the method is promoted straight off the embedded client.Client, the owned
// objects reach the API server uncounted, and the idempotence assertions become
// vacuous for exactly the two writes this milestone is about.
type writeCountingClient struct {
	client.Client

	// A pointer because the wrapper is stored by value in the reconciler and
	// controller-runtime hands it around by value too.
	counts *writeCounts
}

func (c writeCountingClient) Apply(
	ctx context.Context,
	obj runtime.ApplyConfiguration,
	opts ...client.ApplyOption,
) error {
	c.counts.applies++
	return c.Client.Apply(ctx, obj, opts...)
}

func (c writeCountingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.counts.mutations++
	return c.Client.Create(ctx, obj, opts...)
}

func (c writeCountingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.counts.mutations++
	return c.Client.Update(ctx, obj, opts...)
}

func (c writeCountingClient) Patch(
	ctx context.Context,
	obj client.Object,
	patch client.Patch,
	opts ...client.PatchOption,
) error {
	c.counts.mutations++
	c.counts.patches++
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func (c writeCountingClient) Status() client.SubResourceWriter {
	return writeCountingStatusWriter{SubResourceWriter: c.Client.Status(), counts: c.counts}
}

type writeCountingStatusWriter struct {
	client.SubResourceWriter

	counts *writeCounts
}

func (w writeCountingStatusWriter) Update(
	ctx context.Context,
	obj client.Object,
	opts ...client.SubResourceUpdateOption,
) error {
	w.counts.mutations++
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

// recordingSink captures the messages the reconciler logs, so a test can assert
// on what it did *not* say. The reconciler reads its logger with
// logf.FromContext, so a context carrying this sink is the whole seam — no
// production code knows it is being watched.
//
// No mutex: every reconcile that uses this is invoked directly from the test
// goroutine. The one test that runs a real manager does not capture logs.
type recordingSink struct {
	messages *[]string
}

func (s recordingSink) Init(logr.RuntimeInfo)               {}
func (s recordingSink) Enabled(int) bool                    { return true }
func (s recordingSink) Info(_ int, msg string, _ ...any)    { *s.messages = append(*s.messages, msg) }
func (s recordingSink) Error(_ error, msg string, _ ...any) { *s.messages = append(*s.messages, msg) }
func (s recordingSink) WithValues(_ ...any) logr.LogSink    { return s }
func (s recordingSink) WithName(_ string) logr.LogSink      { return s }

// captureLogs returns a context the reconciler logs into, and the slice those
// messages land in. Only the message is kept: the key/value pairs are the
// operator's detail, while the message is the identity of the line.
func captureLogs(ctx context.Context) (context.Context, *[]string) {
	messages := new([]string)
	return logf.IntoContext(ctx, logr.New(recordingSink{messages: messages})), messages
}

// newReconciler builds the reconciler under test, a recorder whose events the
// caller can read back, and a counter of the writes it issued.
//
// events.NewFakeRecorder is used rather than a broadcaster wired to the API
// server because a broadcaster delivers asynchronously, which would turn every
// event assertion into a poll; the one test that runs a real manager checks the
// API-server-side Event objects instead. It is also the only recorder that can
// answer these tests at all: the fake formats an event as "<type> <reason>
// <note>" and drops the action entirely, so the action is provable only against
// a real API server.
func newReconciler(t *testing.T) (*controller.ManagedAppReconciler, *events.FakeRecorder, *writeCounts) {
	t.Helper()

	counts := new(writeCounts)
	recorder := events.NewFakeRecorder(32)
	reconciler := &controller.ManagedAppReconciler{
		Client:   writeCountingClient{Client: envtestClient(t), counts: counts},
		Recorder: recorder,
	}
	return reconciler, recorder, counts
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

// deleteApp deletes a ManagedApp and returns it as the API server still holds
// it, so the caller can read the deletionTimestamp and the finalizers off the
// object the delete produced rather than removed.
//
// The Get is not a convenience: while any finalizer remains the API server marks
// the object instead of deleting it, so a DELETE that made the CR vanish is
// itself the failure this helper reports — the finalizer was never there.
func deleteApp(ctx context.Context, t *testing.T, namespace, name string) *platformv1alpha1.ManagedApp {
	t.Helper()

	stub := &platformv1alpha1.ManagedApp{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	if err := envtestClient(t).Delete(ctx, stub); err != nil {
		t.Fatalf("delete ManagedApp %s/%s: %v", namespace, name, err)
	}

	var terminating platformv1alpha1.ManagedApp
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := envtestClient(t).Get(ctx, key, &terminating); err != nil {
		t.Fatalf("get ManagedApp %s/%s after deleting it: %v (a finalizer should have kept it visible)",
			namespace, name, err)
	}
	return &terminating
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
func recordedReasons(t *testing.T, recorder *events.FakeRecorder) []string {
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

// recordedCreatedKinds drains the fake recorder and returns the kind named by
// each Created event, dropping every other event.
//
// The kind is precisely what recordedReasons throws away, and here it is the
// assertion: only two of the six owned objects announce their creation, so a
// count alone would also pass for a reconciler that announced the ServiceMonitor
// and stayed silent about the Service. The controller writes the message as
// "Created <kind> <name>", which the recorder flattens onto the end of its own
// "<type> <reason> " prefix — hence the fourth field.
func recordedCreatedKinds(t *testing.T, recorder *events.FakeRecorder) []string {
	t.Helper()

	var kinds []string
	for {
		select {
		case raw := <-recorder.Events:
			fields := strings.Fields(raw)
			if len(fields) < 2 {
				t.Fatalf("malformed recorded event %q, want \"<type> <reason> <message>\"", raw)
			}
			if fields[0] != corev1.EventTypeNormal || fields[1] != eventReasonCreated {
				continue
			}
			if len(fields) < 4 {
				t.Fatalf("malformed Created event %q, want \"<type> Created Created <kind> <name>\"", raw)
			}
			kinds = append(kinds, fields[3])
		default:
			return kinds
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

// appIsGone reports whether the API server has finished deleting a ManagedApp.
// That is the user-visible statement that bosun's teardown completed: a CR whose
// deletion was requested stays readable until the last finalizer comes off, so
// its disappearance is the finalizer's removal seen from outside.
//
// Only NotFound counts as gone. Any other error is a broken test environment
// rather than an answer, and returning true for it would turn every such failure
// into a passing assertion.
func appIsGone(ctx context.Context, t *testing.T, namespace, name string) bool {
	t.Helper()

	var app platformv1alpha1.ManagedApp
	err := envtestClient(t).Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &app)
	if err == nil {
		return false
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("get ManagedApp %s/%s: %v", namespace, name, err)
	}
	return true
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

// assertHasLabels checks that got contains every pair in want, and says nothing
// about the rest. It is the subset counterpart of assertLabels: the SSA tests
// care that a label survived, not that the map is exactly what bosun stamped —
// asserting the whole map is what the milestone stopped doing.
func assertHasLabels(t *testing.T, got, want map[string]string, what string) {
	t.Helper()

	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s[%q] = %q, want %q (whole map: %v)", what, key, got[key], value, got)
		}
	}
}

// containerNamed returns the pod-template container with the given name.
// Looking a container up by name rather than by index is the point of a
// listType=map list: after a third party has added one, the index of bosun's own
// container is not a fact any test may assume.
func containerNamed(t *testing.T, dep *appsv1.Deployment, name string) corev1.Container {
	t.Helper()

	for _, container := range dep.Spec.Template.Spec.Containers {
		if container.Name == name {
			return container
		}
	}

	var have []string
	for _, container := range dep.Spec.Template.Spec.Containers {
		have = append(have, container.Name)
	}
	t.Fatalf("no container named %q in %s/%s; have %v", name, dep.Namespace, dep.Name, have)
	return corev1.Container{}
}

// applyAsForeignManager writes ac under someone else's field manager, forcing
// ownership of whatever it names. That is what a mesh injector, an Argo sync or
// a hand-run `kubectl apply --server-side` looks like to the API server, and it
// is the only way to produce the co-ownership bosun then has to deal with: an
// Apply-operation entry, which conflicts differently from the Update-operation
// entry a CreateOrUpdate controller leaves behind.
func applyAsForeignManager(
	ctx context.Context,
	t *testing.T,
	manager string,
	ac *appsv1ac.DeploymentApplyConfiguration,
) {
	t.Helper()

	if err := envtestClient(t).Apply(ctx, ac, client.FieldOwner(manager), client.ForceOwnership); err != nil {
		t.Fatalf("apply Deployment as field manager %q: %v", manager, err)
	}
}

// managedFieldsEntry finds the .metadata.managedFields entry a field manager
// wrote with a given operation. Entries are keyed by that pair, so one manager
// that both Updated and Applied an object has two of them and they own different
// fields; picking by name alone would assert against whichever the API server
// happened to list first.
func managedFieldsEntry(
	t *testing.T,
	entries []metav1.ManagedFieldsEntry,
	manager string,
	operation metav1.ManagedFieldsOperationType,
) metav1.ManagedFieldsEntry {
	t.Helper()

	var have []string
	for _, entry := range entries {
		if entry.Manager == manager && entry.Operation == operation {
			return entry
		}
		have = append(have, fmt.Sprintf("%s/%s", entry.Manager, entry.Operation))
	}

	t.Fatalf("no managedFields entry for manager %q operation %q; have %v", manager, operation, have)
	return metav1.ManagedFieldsEntry{}
}

// assertOwnsField walks an entry's fieldsV1 set to the given path. fieldsV1 is
// JSON whose keys name the owned fields: "f:<name>" for a struct field and
// "k:{...}" for one entry of a listType=map list, nested exactly like the object
// itself.
//
// Walking it beats comparing the serialised blob, which would break the day the
// API server defaults one more field somewhere else in the object — a change to
// the test's environment, not to the ownership claim under test.
func assertOwnsField(t *testing.T, entry metav1.ManagedFieldsEntry, path ...string) {
	t.Helper()

	if entry.FieldsV1 == nil {
		t.Fatalf("managedFields entry %q/%s carries no fieldsV1", entry.Manager, entry.Operation)
	}
	// GetRawBytes rather than the Raw field: apimachinery deprecated direct
	// access so the representation behind FieldsV1 can change, and the accessor
	// is the part that is promised to keep returning the JSON below.
	var fields map[string]any
	if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields); err != nil {
		t.Fatalf("decode fieldsV1 of %q/%s: %v", entry.Manager, entry.Operation, err)
	}

	cursor := any(fields)
	for depth, key := range path {
		node, ok := cursor.(map[string]any)
		if !ok {
			t.Errorf("fieldsV1 of %q/%s: %v is a leaf, want it to contain %q",
				entry.Manager, entry.Operation, path[:depth], key)
			return
		}
		child, ok := node[key]
		if !ok {
			t.Errorf("fieldsV1 of %q/%s does not own %v: no %q under %v (has %v)",
				entry.Manager, entry.Operation, path, key, path[:depth], slices.Sorted(maps.Keys(node)))
			return
		}
		cursor = child
	}
}

// containerFieldPath spells out the fieldsV1 path to one field of one container,
// including the list-map key the API server writes for the containers list.
func containerFieldPath(container, field string) []string {
	return []string{
		"f:spec", "f:template", "f:spec", "f:containers",
		fmt.Sprintf("k:{\"name\":%q}", container),
		field,
	}
}

// servicePortFieldPath spells out the fieldsV1 path to one entry of a Service's
// port list. That list is keyed by (port, protocol) rather than by name, which is
// the whole reason bosun claims it exclusively: change the number and the key
// bosun owns simply ceases to exist.
func servicePortFieldPath(port int32) []string {
	return []string{
		"f:spec", "f:ports",
		fmt.Sprintf("k:{\"port\":%d,\"protocol\":\"TCP\"}", port),
	}
}

// findManagedFieldsEntry is managedFieldsEntry's non-fatal counterpart, for the
// claims an *absent* entry also satisfies. The strategic-merge prune leaves a
// second entry under bosun's manager with operation Update; whether the API
// server drops it once the following apply has taken its fields back is not
// something the design relies on, so a test may not require it to be there.
func findManagedFieldsEntry(
	entries []metav1.ManagedFieldsEntry,
	manager string,
	operation metav1.ManagedFieldsOperationType,
) (metav1.ManagedFieldsEntry, bool) {
	for _, entry := range entries {
		if entry.Manager == manager && entry.Operation == operation {
			return entry, true
		}
	}
	return metav1.ManagedFieldsEntry{}, false
}

// assertDoesNotOwnField is assertOwnsField's negative: it fails when an entry's
// fieldsV1 set reaches the whole path. Ownership of a *prefix* is not a failure —
// owning f:spec says nothing about owning f:spec/f:ports.
func assertDoesNotOwnField(t *testing.T, entry metav1.ManagedFieldsEntry, path ...string) {
	t.Helper()

	if entry.FieldsV1 == nil {
		return
	}
	var fields map[string]any
	if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields); err != nil {
		t.Fatalf("decode fieldsV1 of %q/%s: %v", entry.Manager, entry.Operation, err)
	}

	cursor := any(fields)
	for _, key := range path {
		node, ok := cursor.(map[string]any)
		if !ok {
			return
		}
		child, ok := node[key]
		if !ok {
			return
		}
		cursor = child
	}

	t.Errorf("fieldsV1 of %q/%s owns %v, want it to own no part of that path (whole set: %s)",
		entry.Manager, entry.Operation, path, entry.FieldsV1.GetRawBytes())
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

	// Only the watched objects, and each of them exactly once. The other four are
	// applied without a pre-read, so the reconciler has no "was it there before?"
	// to announce a creation from — see applyUnstructured, and
	// TestReconcileDoesNotPreReadUnwatchedObjects for why it must stay that way.
	t.Run("the two watched objects announce their creation, once each", func(t *testing.T) {
		created := recordedCreatedKinds(t, recorder)
		slices.Sort(created)

		want := []string{"Deployment", "Service"}
		if len(created) != narratedCreateCount || !slices.Equal(created, want) {
			t.Errorf("Created events = %v, want %v (%d, one per object the controller Owns())",
				created, want, narratedCreateCount)
		}
	})
}

// getConfigMap is the dashboard ConfigMap's counterpart to getDeployment and
// getService. It takes the object's own name rather than the app's, because the
// dashboard is the one owned object that does not reuse it.
func getConfigMap(ctx context.Context, t *testing.T, namespace, name string) *corev1.ConfigMap {
	t.Helper()

	var cm corev1.ConfigMap
	if err := envtestClient(t).Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &cm); err != nil {
		t.Fatalf("get ConfigMap %s/%s: %v", namespace, name, err)
	}
	return &cm
}

// expandGolden fills in the two values a golden document below cannot spell out:
// the namespace, which is generated fresh for every test so that none depends on
// another's cleanup, and the ManagedApp's UID, which the API server assigns.
//
// Everything else in those documents is a literal on purpose. The app's name is
// fixed by the test rather than generated for the same reason the event reasons
// at the top of this file are restated: a golden that interpolated it would stop
// failing on a builder that put the wrong name somewhere.
func expandGolden(document, namespace string, uid types.UID) string {
	return strings.NewReplacer("<namespace>", namespace, "<uid>", string(uid)).Replace(document)
}

// checkStoredDocument compares an object *as the API server stored it* against
// want, as two whole documents.
//
// Whole is the entire point, and it is a different claim from the one
// checkAppliedFields makes in managedapp_objects_test.go. That one pins the
// request body; this one pins what survived the schema. A CustomResourceDefinition
// *prunes* every field its schema does not define — silently, with no error and
// no warning — so a field bosun sends under a name the upstream schema never had
// is simply not there afterwards, and a request-body test cannot see it: the
// request really did carry the field. Only a full document read back from a real
// API server fails on an absent one.
//
// The five metadata keys dropped below are the ones no test can predict, and
// none of them is part of any claim made here: uid, resourceVersion, generation
// and creationTimestamp are the API server's bookkeeping, and managedFields has
// its own dedicated assertions elsewhere in this file. metadata.name,
// metadata.namespace, the labels and the owner references all stay in.
//
// Both sides go through JSON so the comparison is between decoded documents
// rather than Go types: unstructured content holds int64 where a decoded golden
// holds float64, and key order and whitespace are not part of the claim.
func checkStoredDocument(t *testing.T, stored *unstructured.Unstructured, want string) {
	t.Helper()

	pruned := stored.DeepCopy()
	if metadata, ok := pruned.Object["metadata"].(map[string]any); ok {
		for _, key := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "managedFields"} {
			delete(metadata, key)
		}
	}

	got, err := json.Marshal(pruned.Object)
	if err != nil {
		t.Fatalf("marshalling the stored %s failed: %v", stored.GetKind(), err)
	}

	var gotDocument, wantDocument any
	if err := json.Unmarshal(got, &gotDocument); err != nil {
		t.Fatalf("re-decoding the stored %s failed: %v", stored.GetKind(), err)
	}
	if err := json.Unmarshal([]byte(want), &wantDocument); err != nil {
		t.Fatalf("decoding the want document failed: %v", err)
	}

	if !reflect.DeepEqual(gotDocument, wantDocument) {
		t.Errorf("stored %s =\n%s\nwant\n%s", stored.GetKind(), got, want)
	}
}

// The four objects that observe a ManagedApp, as the API server holds them after
// one reconcile.
//
// Three of the four are third-party kinds bosun writes without a Go type
// (ADR-0022), which is what makes the read-back the assertion rather than a
// convenience: nothing in this module type-checks those documents, so a
// misspelled field is caught by the pinned schema pruning it and by nothing else.
// See checkStoredDocument for why the check has to be whole-document.
//
// The port is 9090 rather than the CRD's default, so a builder that published the
// default instead of the app's own port cannot pass by coincidence.
func TestReconcileCreatesTheFourObservabilityObjects(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "golden", platformv1alpha1.ManagedAppSpec{
		Image: "nginx:1.27",
		Port:  int32Ptr(9090),
	})

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// targetPort, not port: bosun's Service port is deliberately unnamed
	// (desiredService, ADR-0013), so a ServiceMonitor naming a port would match
	// nothing. It is stored as a number, which is what the schema's
	// x-kubernetes-int-or-string accepts for a container port number — and what an
	// int32 written into the unstructured content would have panicked on before it
	// ever reached here (ADR-0022).
	t.Run("the ServiceMonitor scrapes the Service by target port", func(t *testing.T) {
		checkStoredDocument(t, getThirdPartyObject(ctx, t, c, serviceMonitorGVK, namespace, app.Name),
			expandGolden(`{
				"apiVersion": "monitoring.coreos.com/v1",
				"kind": "ServiceMonitor",
				"metadata": {
					"name": "golden",
					"namespace": "<namespace>",
					"labels": {
						"app.kubernetes.io/name": "golden",
						"app.kubernetes.io/managed-by": "bosun"
					},
					"ownerReferences": [{
						"apiVersion": "platform.bosun.dev/v1alpha1",
						"kind": "ManagedApp",
						"name": "golden",
						"uid": "<uid>",
						"controller": true,
						"blockOwnerDeletion": true
					}]
				},
				"spec": {
					"selector": {
						"matchLabels": {
							"app.kubernetes.io/name": "golden",
							"app.kubernetes.io/managed-by": "bosun"
						}
					},
					"endpoints": [{
						"targetPort": 9090,
						"path": "/metrics",
						"interval": "30s"
					}]
				}
			}`, namespace, app.UID))
	})

	// The alert expressions are pinned here for the same reason
	// TestDesiredPrometheusRuleAlertsAreVerbatim pins them against the builder:
	// they encode the milestone's numeric SLO decision, and a paraphrase that reads
	// the same to a human changes what Prometheus evaluates. What this adds is the
	// half that test structurally cannot reach — that the pinned schema stores them
	// rather than pruning them.
	t.Run("the PrometheusRule carries both burn-rate alerts verbatim", func(t *testing.T) {
		checkStoredDocument(t, getThirdPartyObject(ctx, t, c, prometheusRuleGVK, namespace, app.Name),
			expandGolden(`{
				"apiVersion": "monitoring.coreos.com/v1",
				"kind": "PrometheusRule",
				"metadata": {
					"name": "golden",
					"namespace": "<namespace>",
					"labels": {
						"app.kubernetes.io/name": "golden",
						"app.kubernetes.io/managed-by": "bosun"
					},
					"ownerReferences": [{
						"apiVersion": "platform.bosun.dev/v1alpha1",
						"kind": "ManagedApp",
						"name": "golden",
						"uid": "<uid>",
						"controller": true,
						"blockOwnerDeletion": true
					}]
				},
				"spec": {
					"groups": [{
						"name": "bosun-managedapp-golden-slo",
						"rules": [
							{
								"alert": "BosunManagedAppErrorBudgetFastBurn",
								"expr": "(1 - avg_over_time(up{namespace=\"<namespace>\", service=\"golden\"}[1h])) > (14.4*0.005) and (1 - avg_over_time(up{namespace=\"<namespace>\", service=\"golden\"}[5m])) > (14.4*0.005)",
								"for": "2m",
								"labels": {
									"severity": "page"
								},
								"annotations": {
									"summary": "<namespace>/golden is burning its error budget fast",
									"description": "<namespace>/golden: over 14.4x the 99.5% error budget burn rate on both the 1h and 5m windows.",
									"runbook_url": "https://github.com/dz3ka/bosun/blob/main/README.md#slo-burn-rate-alerts"
								}
							},
							{
								"alert": "BosunManagedAppErrorBudgetSlowBurn",
								"expr": "(1 - avg_over_time(up{namespace=\"<namespace>\", service=\"golden\"}[1d])) > (3*0.005) and (1 - avg_over_time(up{namespace=\"<namespace>\", service=\"golden\"}[2h])) > (3*0.005)",
								"for": "15m",
								"labels": {
									"severity": "ticket"
								},
								"annotations": {
									"summary": "<namespace>/golden is burning its error budget slowly",
									"description": "<namespace>/golden: over 3x the 99.5% error budget burn rate on both the 1d and 2h windows.",
									"runbook_url": "https://github.com/dz3ka/bosun/blob/main/README.md#slo-burn-rate-alerts"
								}
							}
						]
					}]
				}
			}`, namespace, app.UID))
	})

	// Four spec fields in this document are not bosun's: configVersions,
	// ipFamilyPolicy, managementState and replicas are the CRD's own defaults,
	// which appear because this is the stored object rather than the request.
	// They are pinned rather than stripped deliberately — a re-pinned schema that
	// starts or stops defaulting one of them changes what would run in the
	// cluster, and this is the only test in the repo that would say so.
	//
	// processors stays absent: the batch processor was explicitly deferred, and a
	// whole-document check is what catches its return.
	t.Run("the OpenTelemetryCollector is a sidecar exporting to debug", func(t *testing.T) {
		checkStoredDocument(t, getThirdPartyObject(ctx, t, c, otelCollectorGVK, namespace, app.Name),
			expandGolden(`{
				"apiVersion": "opentelemetry.io/v1beta1",
				"kind": "OpenTelemetryCollector",
				"metadata": {
					"name": "golden",
					"namespace": "<namespace>",
					"labels": {
						"app.kubernetes.io/name": "golden",
						"app.kubernetes.io/managed-by": "bosun"
					},
					"ownerReferences": [{
						"apiVersion": "platform.bosun.dev/v1alpha1",
						"kind": "ManagedApp",
						"name": "golden",
						"uid": "<uid>",
						"controller": true,
						"blockOwnerDeletion": true
					}]
				},
				"spec": {
					"mode": "sidecar",
					"configVersions": 3,
					"ipFamilyPolicy": "SingleStack",
					"managementState": "managed",
					"replicas": 1,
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
			}`, namespace, app.UID))
	})

	// The dashboard is the one owned object without a golden document: its single
	// data key holds a rendered Grafana dashboard, thousands of characters of a
	// third-party schema this repo does not own and does not validate, so pinning
	// it whole would pin the vendor's file rather than bosun's claim. What is
	// asserted here is everything bosun does decide — the name, the labels a
	// Grafana sidecar selects on, the key, and that the payload is a dashboard
	// naming this app.
	t.Run("the dashboard ConfigMap is labelled for the Grafana sidecar", func(t *testing.T) {
		cm := getConfigMap(ctx, t, namespace, app.Name+"-dashboard")

		assertControllerOwnedBy(t, cm.OwnerReferences, app)
		wantLabels := wantSelectorLabels(app.Name)
		// The convention that makes a dashboard-loading sidecar pick this ConfigMap
		// up at all. Without it the dashboard is stored and never rendered.
		wantLabels["grafana_dashboard"] = "1"
		assertLabels(t, cm.Labels, wantLabels, "dashboard ConfigMap labels")

		if len(cm.Data) != 1 {
			t.Fatalf("dashboard ConfigMap data keys = %v, want exactly one", slices.Sorted(maps.Keys(cm.Data)))
		}
		rendered, ok := cm.Data[app.Name+".json"]
		if !ok {
			t.Fatalf("dashboard ConfigMap has no %q key; got %v", app.Name+".json", slices.Sorted(maps.Keys(cm.Data)))
		}

		var dashboard map[string]any
		if err := json.Unmarshal([]byte(rendered), &dashboard); err != nil {
			t.Fatalf("the stored dashboard is not valid JSON (%v): %s", err, rendered)
		}
		if got, want := dashboard["title"], "ManagedApp: "+namespace+"/"+app.Name; got != want {
			t.Errorf("dashboard title = %v, want %q", got, want)
		}
		// The uid is a hash of namespace and name (dashboardUID), so the value is
		// not a literal a test may restate — its derivation is pinned by
		// TestDashboardUID. What matters here is that a uid reached the cluster:
		// Grafana keys a dashboard by it, so an empty one collides with every other
		// dashboard that also has none.
		if uid, _ := dashboard["uid"].(string); !strings.HasPrefix(uid, "bosun-") {
			t.Errorf("dashboard uid = %v, want one derived by dashboardUID", dashboard["uid"])
		}
	})
}

// Idempotence is what keeps a level-triggered controller from feeding itself:
// every write wakes its own watch, so a reconciler that rewrites unchanged
// objects reconciles forever at whatever rate the rate limiter allows.
//
// Server-side apply restates the claim rather than weakening it. M1 asserted "an
// unchanged reconcile issues no request at all", which it could, because
// CreateOrUpdate read the object and decided in-process whether to write. This
// reconciler applies both owned objects on every single pass by design and lets
// the API server decide, so the claim is now "an unchanged reconcile *mutates*
// nothing": exactly two applies, zero writes of any other kind, and — the part
// that does the real work — not one of the three resourceVersions moves.
//
// That is strictly stronger than M1's version, because M1's write count was a
// claim about the controller's own bookkeeping, checked against the object it had
// just read. Here the same claim survives a full round trip: the API server
// received both requests, merged them against what it had stored, and concluded
// there was nothing to write. Nothing in the reconciler is trusted to have
// diffed correctly, because nothing in the reconciler diffs at all.
//
// Five assertions, because each of them fails for a different defect: the apply
// count catches a reconciler that applies in a loop, the mutation count catches a
// fall-back to Update, the resourceVersions catch an apply that is subtly not
// converged (a defaulted field bosun claims with a different value churns here
// and nowhere else), the events catch a Created event announced twice, and the
// log line catches the hot loop an operator would otherwise only see as noise.
func TestReconcileIsIdempotent(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})

	// The first pass is the control for every assertion made about the second.
	// Each of those is an absence — no mutation, no event, no log line — and an
	// absence proves nothing unless the presence has been seen on the same wiring:
	// a log sink that captured nothing, or a counter that intercepted nothing,
	// would look exactly like a perfectly idempotent reconciler.
	firstCtx, firstLogged := captureLogs(ctx)
	if err := reconcileOnce(firstCtx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if counts.applies != ownedObjectCount {
		t.Fatalf("applies on the first Reconcile = %d, want %d (one per owned object)",
			counts.applies, ownedObjectCount)
	}
	if counts.mutations != 2 {
		t.Fatalf("mutations on the first Reconcile = %d, want 2 (the finalizer add and the status update)", counts.mutations)
	}
	if !slices.Contains(*firstLogged, logOwnedObjectConverged) {
		t.Fatalf("logged %v on the creating Reconcile, want a %q line: without one, "+
			"the assertion below that the second pass logs nothing proves nothing",
			*firstLogged, logOwnedObjectConverged)
	}
	depVersion := getDeployment(ctx, t, namespace, app.Name).ResourceVersion
	svcVersion := getService(ctx, t, namespace, app.Name).ResourceVersion
	appVersion := getApp(ctx, t, namespace, app.Name).ResourceVersion
	recordedReasons(t, recorder)
	*counts = writeCounts{}

	loggedCtx, logged := captureLogs(ctx)
	if err := reconcileOnce(loggedCtx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	if counts.applies != ownedObjectCount {
		t.Errorf("applies on an unchanged Reconcile = %d, want %d (every owned object, unconditionally)",
			counts.applies, ownedObjectCount)
	}
	if counts.mutations != 0 {
		t.Errorf("Create/Update/Patch/status writes on an unchanged Reconcile = %d, want 0 "+
			"(this is also the regression proof for the finalizer's ContainsFinalizer guard: an "+
			"unguarded Update would rewrite the CR every pass and feed the For() watch its own writes)",
			counts.mutations)
	}
	// Stated separately from the line above because it is the assertion that fails
	// the day someone makes the Service port prune unconditional: the prune costs
	// a PATCH round trip, and a converged Service has nothing to prune, so the
	// steady state must issue none. Two extra requests per reconcile forever is
	// the cost, and a no-op strategic merge is not known to leave managedFields
	// alone — if it rewrote them the resourceVersion would move and the Owns()
	// watch would feed this controller its own writes.
	if counts.patches != 0 {
		t.Errorf("Patch requests on an unchanged Reconcile = %d, want 0 "+
			"(the Service port prune is conditional, and the converged list already matches)", counts.patches)
	}
	if got := getDeployment(ctx, t, namespace, app.Name).ResourceVersion; got != depVersion {
		t.Errorf("Deployment resourceVersion = %q, want %q (a converged apply is a server-side no-op)", got, depVersion)
	}
	if got := getService(ctx, t, namespace, app.Name).ResourceVersion; got != svcVersion {
		t.Errorf("Service resourceVersion = %q, want %q (a converged apply is a server-side no-op)", got, svcVersion)
	}
	if got := getApp(ctx, t, namespace, app.Name).ResourceVersion; got != appVersion {
		t.Errorf("ManagedApp resourceVersion = %q, want %q (no status write when nothing changed)", got, appVersion)
	}
	if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
		t.Errorf("events on an unchanged reconcile = %v, want none", reasons)
	}
	if slices.Contains(*logged, logOwnedObjectConverged) {
		t.Errorf("logged %v on an unchanged reconcile, want no %q line", *logged, logOwnedObjectConverged)
	}
}

// The idempotence claim above, carried to the four objects it deliberately says
// nothing about. It is a separate test rather than four more assertions there
// because it fails for a defect of its own, which no counter can see: the write
// count on a churning pass is exactly the designed one, and the log line and the
// events are the two watched objects' — the four observability applies are silent
// by design (applyUnstructured), so a reconciler rewriting all four on every pass
// looks, from every other observable in this suite, perfectly converged.
//
// A moved resourceVersion is what does see it, and the failure it guards is
// specific to how these four are written. Three go out as unstructured content
// (ADR-0022), where a value spelled with the wrong JSON type — an int32 where the
// schema wants an integer, a duration the API server normalises — round-trips as
// a *different* value than the one sent, so every apply writes, and every write
// wakes a watch that reconciles again. Nothing in this module type-checks those
// documents; the compiler cannot see it and neither can the request-body tests.
//
// The fourth, the dashboard ConfigMap, carries a rendered JSON document in a data
// key. Rendering it non-deterministically — a map iterated in Go's randomised
// order and marshalled key by key, say — churns it on every single pass, and this
// is the only test in the repo that would notice.
//
// The creating pass is the control for all of it: an object whose resourceVersion
// this test never read cannot have been proven not to move.
func TestReconcileDoesNotChurnTheObservabilityObjects(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, counts := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{
		Image: "nginx:1.27",
		Port:  int32Ptr(9090),
	})

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}

	// Read after the creating pass, so a version that is empty here is a missing
	// object rather than a converged one — which the getters already fail on.
	observability := []struct {
		kind string
		read func() string
	}{
		{serviceMonitorGVK.Kind, func() string {
			return getThirdPartyObject(ctx, t, c, serviceMonitorGVK, namespace, app.Name).GetResourceVersion()
		}},
		{prometheusRuleGVK.Kind, func() string {
			return getThirdPartyObject(ctx, t, c, prometheusRuleGVK, namespace, app.Name).GetResourceVersion()
		}},
		{otelCollectorGVK.Kind, func() string {
			return getThirdPartyObject(ctx, t, c, otelCollectorGVK, namespace, app.Name).GetResourceVersion()
		}},
		{"ConfigMap", func() string {
			return getConfigMap(ctx, t, namespace, app.Name+"-dashboard").ResourceVersion
		}},
	}

	before := make([]string, len(observability))
	for i, owned := range observability {
		before[i] = owned.read()
	}
	*counts = writeCounts{}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	// Restated here rather than left to TestReconcileIsIdempotent: the versions
	// below only mean "the API server resolved the apply to a no-op" if the applies
	// were issued at all, and a reconciler that stopped writing these four would
	// otherwise pass this test cleanly.
	if counts.applies != ownedObjectCount {
		t.Fatalf("applies on the second Reconcile = %d, want %d (every owned object, unconditionally): "+
			"the unchanged resourceVersions below prove nothing about an apply that never went out",
			counts.applies, ownedObjectCount)
	}

	for i, owned := range observability {
		if got := owned.read(); got != before[i] {
			t.Errorf("%s resourceVersion = %q, want %q (a converged apply is a server-side no-op; "+
				"a moved version means bosun and the API server disagree about a value bosun sends every pass)",
				owned.kind, got, before[i])
		}
	}
}

// readRecordingClient records the kind of every object the reconciler reads. It
// changes no behaviour: this is the one property of a reconcile that neither the
// write counters nor the API server can show, because a read leaves no trace
// anywhere the test could go and look for it afterwards.
type readRecordingClient struct {
	client.Client

	// A pointer for the same reason writeCountingClient's counts is one: the
	// wrapper is stored by value in the reconciler and passed around by value.
	kinds *[]string
}

func (c readRecordingClient) Get(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
	opts ...client.GetOption,
) error {
	switch typed := obj.(type) {
	case *unstructured.Unstructured:
		// The only objects that carry their own kind: a typed object is handed to
		// Get with an empty TypeMeta, the client filling it in from the scheme.
		*c.kinds = append(*c.kinds, typed.GetKind())
	default:
		*c.kinds = append(*c.kinds, reflect.TypeOf(obj).Elem().Name())
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// A reconcile reads the two owned objects the controller watches, and no other.
//
// This is the regression guard for the whole read budget, and nothing else in
// this suite can be: the tests drive the reconciler with an uncached client, so
// a pre-read that costs a live API GET in production is invisible here — it
// succeeds, it is fast, and every other assertion stays green. The cost only
// becomes a fact about the cluster once something counts the reads.
//
// Two costs are being kept out, and they are different costs. A Get of an
// *unstructured.Unstructured is never served from the manager's cache
// (CacheOptions{Unstructured: false}), so pre-reading the ServiceMonitor, the
// PrometheusRule and the OpenTelemetryCollector would be three live GETs on
// every pass forever. The dashboard ConfigMap is typed, so its Get would be
// worse: no informer for ConfigMaps exists — nothing Owns() that kind — and the
// cache would lazily start one, LISTing and WATCHing every ConfigMap in the
// cluster to answer a question about one.
//
// The Deployment and the Service are the control. Their reads are free, because
// SetupWithManager's Owns() watches already run those informers, and asserting
// they happen is what proves this test can see a read at all.
func TestReconcileDoesNotPreReadUnwatchedObjects(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	readKinds := new([]string)
	reconciler.Client = readRecordingClient{Client: reconciler.Client, kinds: readKinds}

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})

	// Both passes, because both must stay within the budget: the creating one is
	// where a "was it already there?" read is most tempting, and the converged one
	// is the pass that runs for the rest of the app's life.
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	for _, want := range []string{"Deployment", "Service"} {
		if !slices.Contains(*readKinds, want) {
			t.Fatalf("reads = %v, want one of a %s: with none, the absences asserted below prove nothing",
				*readKinds, want)
		}
	}

	for _, unwanted := range []string{"ServiceMonitor", "PrometheusRule", "OpenTelemetryCollector", "ConfigMap"} {
		if slices.Contains(*readKinds, unwanted) {
			t.Errorf("reads = %v, want no %s: nothing Owns() that kind, so the read is a live API GET "+
				"(unstructured) or a new cluster-wide informer (typed), on every pass forever",
				*readKinds, unwanted)
		}
	}
}

// unreadableOwnedObjectCache fails every read of an owned object the way a
// broken informer does — with a server error rather than a NotFound. It leaves
// the ManagedApp read alone, because a reconcile that cannot read its own CR
// returns before it writes anything, and the narration under test happens after
// that point.
//
// A wrapper rather than a whole fake client: the applies still have to reach the
// real API server, since the claim being tested is that they do.
type unreadableOwnedObjectCache struct {
	client.Client
}

func (c unreadableOwnedObjectCache) Get(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
	opts ...client.GetOption,
) error {
	switch obj.(type) {
	// The Deployment and the Service are the two the reconciler actually reads,
	// and one readable kind would be enough to produce the Created event this
	// test asserts is absent. The other owned kinds are listed anyway: they are
	// not read today (see TestReconcileDoesNotPreReadUnwatchedObjects), and a
	// pre-read reintroduced for one of them must fail this test rather than slip
	// past an injector that does not cover it.
	case *appsv1.Deployment, *corev1.Service, *corev1.ConfigMap, *unstructured.Unstructured:
		// Internal error, deliberately: NotFound is the one error that carries
		// knowledge ("it is not there"), and this test is about every other one.
		return apierrors.NewInternalError(fmt.Errorf("read %s from the cache", key))
	default:
		return c.Client.Get(ctx, key, obj, opts...)
	}
}

// An unreadable cache must cost a log line, never a write, and never a claim
// about something the reconciler cannot know.
//
// The reconciler narrates a write by comparing the resourceVersion before the
// apply with the one after, and "before" comes from the cache. When that read
// fails for any reason other than NotFound there is no "before" — but an empty
// string is also what a brand-new object reads as, so a reconciler that treated
// the two alike would announce a Created event on every single pass for as long
// as the failure lasted. Created is the one event that says something happened
// *once*, so a stream of them is not noise, it is a false statement about the
// cluster, and it outlives the failure in `kubectl describe`.
//
// The third assertion is what makes the other two worth making. Silence is easy
// to get by doing nothing at all; the objects have to be in the API server
// afterwards, written by the very pass that said nothing about them.
//
// The first app is the control: on the same wiring, with the cache readable, the
// creation is announced. Without it the assertions below could not tell a
// reconciler that stayed silent from a recorder and a log sink that never
// captured anything.
func TestReconcileStaysSilentWhenTheCacheCannotBeRead(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts := newReconciler(t)

	control := createApp(ctx, t, namespace, "readable-cache", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	controlCtx, controlLogged := captureLogs(ctx)
	if err := reconcileOnce(controlCtx, t, reconciler, namespace, control.Name); err != nil {
		t.Fatalf("control Reconcile: %v", err)
	}
	if !slices.Contains(*controlLogged, logOwnedObjectConverged) {
		t.Fatalf("control Reconcile logged %v, want a %q line", *controlLogged, logOwnedObjectConverged)
	}
	if reasons := recordedReasons(t, recorder); !containsReason(reasons, corev1.EventTypeNormal+" "+eventReasonCreated) {
		t.Fatalf("control Reconcile recorded %v, want a Created event", reasons)
	}
	*counts = writeCounts{}

	app := createApp(ctx, t, namespace, "unreadable-cache", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	reconciler.Client = unreadableOwnedObjectCache{Client: reconciler.Client}

	loggedCtx, logged := captureLogs(ctx)
	if err := reconcileOnce(loggedCtx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile with an unreadable cache: %v", err)
	}

	if reasons := recordedReasons(t, recorder); containsReason(reasons, corev1.EventTypeNormal+" "+eventReasonCreated) {
		t.Errorf("recorded events = %v, want no Created event: the reconciler cannot know the objects were new", reasons)
	}
	if slices.Contains(*logged, logOwnedObjectConverged) {
		t.Errorf("logged %v, want no %q line: there is no before/after pair to compare", *logged, logOwnedObjectConverged)
	}

	if counts.applies != ownedObjectCount {
		t.Errorf("applies = %d, want %d (every owned object): an unreadable cache costs a log line, not a write",
			counts.applies, ownedObjectCount)
	}
	getDeployment(ctx, t, namespace, app.Name)
	getService(ctx, t, namespace, app.Name)
}

// Adoption is the one thing every existing cluster does on the day this
// milestone ships, and there is no second chance at it: every Deployment bosun
// already manages was written by controllerutil.CreateOrUpdate, so the API
// server holds an Update-operation manager entry owning precisely the fields
// bosun now wants to apply. An apply that touches a field owned by another
// manager is rejected with a 409 unless it forces ownership — so a reconciler
// that dropped client.ForceOwnership would not degrade gracefully, it would fail
// every reconcile of every pre-existing app, forever, with drift uncorrected and
// Ready stuck False. Nothing else in this suite would notice: every other test
// starts from an empty namespace, where there is no prior owner to conflict with.
//
// The negative control below is load-bearing. "No conflict" is only evidence if
// there was a conflict to have.
func TestReconcileAdoptsADeploymentLeftBehindByCreateOrUpdate(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{
		Image:    "nginx:1.27",
		Replicas: int32Ptr(2),
		Port:     int32Ptr(9090),
	})

	// M1's field shape, field for field: the two identifying labels on metadata,
	// spec.replicas, the selector, the pod-template labels, and one container
	// carrying name, image and a TCP port. Written as a whole typed object,
	// because that is what CreateOrUpdate sent.
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      app.Name,
			Labels:    wantSelectorLabels(app.Name),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(2),
			Selector: &metav1.LabelSelector{MatchLabels: wantSelectorLabels(app.Name)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: wantSelectorLabels(app.Name)},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  bosunContainerName,
						Image: "nginx:1.20",
						Ports: []corev1.ContainerPort{{ContainerPort: 9090, Protocol: corev1.ProtocolTCP}},
					}},
				},
			},
		},
	}
	if err := controllerutil.SetControllerReference(app, dep, testScheme); err != nil {
		t.Fatalf("set the controller reference the way M1 did: %v", err)
	}
	if err := c.Create(ctx, dep, client.FieldOwner(m1FieldManager)); err != nil {
		t.Fatalf("create the pre-SSA Deployment: %v", err)
	}

	// The drift correction M1 would have issued on some later reconcile. It is
	// what moves the image out of the Create entry and into an Update entry —
	// operation Update is the case the ADR calls out, and the image is the field
	// this test then watches bosun take back.
	dep.Spec.Template.Spec.Containers[0].Image = "nginx:1.25"
	if err := c.Update(ctx, dep, client.FieldOwner(m1FieldManager)); err != nil {
		t.Fatalf("hand-edit the pre-SSA Deployment as its own field manager: %v", err)
	}

	m1Entry := managedFieldsEntry(t, getDeployment(ctx, t, namespace, app.Name).ManagedFields,
		m1FieldManager, metav1.ManagedFieldsOperationUpdate)
	assertOwnsField(t, m1Entry, containerFieldPath(bosunContainerName, "f:image")...)

	// The negative control: an apply that does not force ownership is rejected
	// over these fields. If this stops conflicting, the assertions below stop
	// meaning anything and this test must be repaired rather than trusted.
	probe := appsv1ac.Deployment(app.Name, namespace).
		WithSpec(appsv1ac.DeploymentSpec().WithReplicas(9))
	if err := c.Apply(ctx, probe, client.FieldOwner("conflict-probe")); !apierrors.IsConflict(err) {
		t.Fatalf("unforced apply over %q's fields: error = %v, want a 409 conflict", m1FieldManager, err)
	}

	err := reconcileOnce(ctx, t, reconciler, namespace, app.Name)
	if apierrors.IsConflict(err) {
		t.Fatalf("Reconcile = %v, want no conflict: adopting a CreateOrUpdate-era Deployment "+
			"is exactly what client.ForceOwnership exists for", err)
	}
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	adopted := getDeployment(ctx, t, namespace, app.Name)
	if got := containerNamed(t, adopted, bosunContainerName).Image; got != "nginx:1.27" {
		t.Errorf("container image = %q, want %q (the stale image was not corrected)", got, "nginx:1.27")
	}
	if got := int32Value(t, adopted.Spec.Replicas, "Deployment replicas"); got != 2 {
		t.Errorf("Deployment replicas = %d, want 2", got)
	}

	// The adoption itself, as the API server recorded it: an Apply entry under
	// bosun's field manager, owning the fields it asserts. This is what makes the
	// next reconcile a no-op instead of another fight.
	bosunEntry := managedFieldsEntry(t, adopted.ManagedFields, bosunFieldManager, metav1.ManagedFieldsOperationApply)
	assertOwnsField(t, bosunEntry, "f:spec", "f:replicas")
	assertOwnsField(t, bosunEntry, containerFieldPath(bosunContainerName, "f:name")...)
	assertOwnsField(t, bosunEntry, containerFieldPath(bosunContainerName, "f:image")...)
	assertOwnsField(t, bosunEntry, containerFieldPath(bosunContainerName, "f:ports")...)
}

// The other conflict, and a different code path in the API server: a co-owner
// that applied rather than updated. Adoption meets an Update entry, whose fields
// an apply may simply take over; here bosun meets an Apply-operation manager
// that legitimately owns spec.replicas and disagrees about its value, which is
// the conflict server-side apply was designed to report rather than resolve.
//
// Forcing is the deliberate answer: reasserting a field bosun claims *is* the
// drift correction this controller exists to perform. If this regressed, an
// autoscaler or a stray `kubectl apply --server-side` would take spec.replicas
// away permanently and every subsequent reconcile would return a 409 — the app
// would sit at someone else's replica count with a ReconcileFailed condition.
func TestReconcileForcesReplicasBackFromAForeignApplyManager(t *testing.T) {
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

	applyAsForeignManager(ctx, t, "rogue-operator", appsv1ac.Deployment(app.Name, namespace).
		WithSpec(appsv1ac.DeploymentSpec().WithReplicas(5)))

	// The precondition, spelled out: the foreign manager really did take the
	// field, so what follows is a forced hand-back and not a no-op.
	hijacked := getDeployment(ctx, t, namespace, app.Name)
	if got := int32Value(t, hijacked.Spec.Replicas, "Deployment replicas"); got != 5 {
		t.Fatalf("Deployment replicas after the foreign apply = %d, want 5", got)
	}
	rogueEntry := managedFieldsEntry(t, hijacked.ManagedFields, "rogue-operator", metav1.ManagedFieldsOperationApply)
	assertOwnsField(t, rogueEntry, "f:spec", "f:replicas")

	err := reconcileOnce(ctx, t, reconciler, namespace, app.Name)
	if apierrors.IsConflict(err) {
		t.Fatalf("Reconcile = %v, want no conflict: a co-owner of spec.replicas is what "+
			"client.ForceOwnership resolves", err)
	}
	if err != nil {
		t.Fatalf("Reconcile after the foreign apply: %v", err)
	}

	restored := getDeployment(ctx, t, namespace, app.Name)
	if got := int32Value(t, restored.Spec.Replicas, "Deployment replicas"); got != 2 {
		t.Errorf("Deployment replicas = %d, want 2 (the desired count, forced back)", got)
	}
	assertOwnsField(t, managedFieldsEntry(t, restored.ManagedFields, bosunFieldManager,
		metav1.ManagedFieldsOperationApply), "f:spec", "f:replicas")
}

// The narrowing this milestone is for, and the reason ADR-0009 is superseded
// rather than amended.
//
// M1's setDeploymentSpec ended with `Containers = Containers[:1]` — the one
// structural claim it made about the list — so a container injected by a service
// mesh, a logging agent or a debug sidecar was deleted on the very next
// reconcile, and re-injected, and deleted again: an unbounded write-fight between
// bosun and the injector, with pods restarting through all of it. This test would
// have failed under M1 by construction, whichever order the two containers ended
// up in.
//
// It passes now because spec.template.spec.containers is a listType=map keyed by
// name: bosun's apply claims the entry named "app" and says nothing about any
// other, so the API server merges rather than replaces. Bosun asserts what it
// configures and stops asserting the shape of everything around it.
func TestReconcileLeavesAForeignSidecarContainerInPlace(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{
		Image: "nginx:1.27",
		Port:  int32Ptr(9090),
	})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}

	applyAsForeignManager(ctx, t, "mesh-injector", appsv1ac.Deployment(app.Name, namespace).
		WithSpec(appsv1ac.DeploymentSpec().
			WithTemplate(corev1ac.PodTemplateSpec().
				WithSpec(corev1ac.PodSpec().
					WithContainers(corev1ac.Container().
						WithName("sidecar").
						WithImage("busybox:1.36").
						WithPorts(corev1ac.ContainerPort().
							WithContainerPort(15020).
							WithProtocol(corev1.ProtocolTCP)))))))

	injected := getDeployment(ctx, t, namespace, app.Name)
	if len(injected.Spec.Template.Spec.Containers) != 2 {
		t.Fatalf("containers after the injection = %d, want 2 (app and sidecar)",
			len(injected.Spec.Template.Spec.Containers))
	}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile after the injection: %v", err)
	}

	merged := getDeployment(ctx, t, namespace, app.Name)
	if got := len(merged.Spec.Template.Spec.Containers); got != 2 {
		t.Fatalf("containers after the reconcile = %d, want 2: bosun claims the %q entry and no other",
			got, bosunContainerName)
	}
	sidecar := containerNamed(t, merged, "sidecar")
	if sidecar.Image != "busybox:1.36" {
		t.Errorf("sidecar image = %q, want %q", sidecar.Image, "busybox:1.36")
	}

	// The sidecar's own port list, explicitly. Unlike the Service's spec.ports,
	// containers[].ports is *not* claimed exclusively — bosun corrects nothing
	// there and a stray container port simply persists — so this is the assertion
	// that would fail if someone extended the Service prune to the pod template by
	// symmetry. See pruneServicePorts for why that symmetry is false.
	if len(sidecar.Ports) != 1 {
		t.Fatalf("sidecar port count = %d, want 1: %+v", len(sidecar.Ports), sidecar.Ports)
	}
	if got := sidecar.Ports[0].ContainerPort; got != 15020 {
		t.Errorf("sidecar port = %d, want 15020", got)
	}

	// The other half of the claim: surviving a foreign container must not cost
	// bosun the fields it does own.
	own := containerNamed(t, merged, bosunContainerName)
	if own.Image != "nginx:1.27" {
		t.Errorf("container %q image = %q, want %q", bosunContainerName, own.Image, "nginx:1.27")
	}
	if len(own.Ports) != 1 {
		t.Fatalf("container %q port count = %d, want 1", bosunContainerName, len(own.Ports))
	}
	if own.Ports[0].ContainerPort != 9090 {
		t.Errorf("container %q port = %d, want 9090", bosunContainerName, own.Ports[0].ContainerPort)
	}
}

// The same narrowing, one field over. Labels are how everything else in a
// cluster finds an object: Argo stamps its instance label, Helm its release
// name, a mesh its injection toggle, a cost tool its cost centre. M1 stamped the
// object's own labels key by key and already survived this, but assigned the pod
// template's label map wholesale — so a template label a third party added was
// deleted on the next reconcile, and with it the pods' only membership in
// whatever selected them.
//
// Under SSA both maps merge, because bosun's apply names only its own two keys.
func TestReconcileLeavesForeignLabelsInPlace(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}

	objectLabels := map[string]string{"argocd.argoproj.io/instance": "checkout"}
	templateLabels := map[string]string{"sidecar.istio.io/inject": "true"}
	applyAsForeignManager(ctx, t, "argocd-controller", appsv1ac.Deployment(app.Name, namespace).
		WithLabels(objectLabels).
		WithSpec(appsv1ac.DeploymentSpec().
			WithTemplate(corev1ac.PodTemplateSpec().
				WithLabels(templateLabels))))

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile after the foreign labels: %v", err)
	}

	merged := getDeployment(ctx, t, namespace, app.Name)
	assertHasLabels(t, merged.Labels, objectLabels, "Deployment labels")
	assertHasLabels(t, merged.Labels, wantSelectorLabels(app.Name), "Deployment labels")
	assertHasLabels(t, merged.Spec.Template.Labels, templateLabels, "pod template labels")
	assertHasLabels(t, merged.Spec.Template.Labels, wantSelectorLabels(app.Name), "pod template labels")
}

// The Service's port list is the one place the milestone claims *more* than
// M1 did, and this is the drift that forces it.
//
// spec.ports is a listType=map keyed by (port, protocol), so an
// Update-operation manager — a `kubectl edit svc` — that changes the port
// *number* destroys the very key bosun's apply owns. structured-merge-diff
// prunes only the entries in the applier's own previous set and then adds back
// whatever an Update manager owns, so bosun's next apply *adds its port back*
// beside the edited one. A Service with two ports requires a name on each, and
// bosun's is unnamed, so from that moment every reconcile fails validation with
// "spec.ports[0].name: Required value": Ready=False, ReconcileFailed, and a
// Warning event on every pass, forever. ForceOwnership cannot rescue it either —
// replaying the live list verbatim modifies nothing, so there is no conflict for
// force to resolve.
//
// Hence the conditional strategic-merge `$patch: replace` this test exercises.
func TestReconcileCorrectsAServicePortChangedByAnotherManager(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{
		Image: "nginx:1.27",
		Port:  int32Ptr(8080),
	})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	recordedReasons(t, recorder)

	// A typed Update rather than an apply, deliberately: the failure mode needs an
	// Update-operation manager entry, because that is the one addBackDanglingItems
	// consults when it re-inserts a pruned list entry.
	edited := getService(ctx, t, namespace, app.Name)
	edited.Spec.Ports[0].Port = 9090
	edited.Spec.Ports[0].TargetPort = intstr.FromInt32(9090)
	if err := c.Update(ctx, edited, client.FieldOwner("kubectl-edit")); err != nil {
		t.Fatalf("move the Service port as another field manager: %v", err)
	}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile after the foreign port edit: %v", err)
	}

	corrected := getService(ctx, t, namespace, app.Name)

	if len(corrected.Spec.Ports) != 1 {
		t.Fatalf("Service port count = %d, want 1 (the exclusive claim replaces the list, "+
			"it does not merge into it): %+v", len(corrected.Spec.Ports), corrected.Spec.Ports)
	}
	if got := corrected.Spec.Ports[0].Port; got != 8080 {
		t.Errorf("Service port = %d, want 8080", got)
	}
	if got := corrected.Spec.Ports[0].TargetPort.IntValue(); got != 8080 {
		t.Errorf("Service targetPort = %d, want 8080", got)
	}

	// The user-visible half of the same claim: the wedge announced itself as a
	// Warning event on every single pass.
	unwanted := corev1.EventTypeWarning + " " + eventReasonReconcileFailed
	if reasons := recordedReasons(t, recorder); containsReason(reasons, unwanted) {
		t.Errorf("recorded events = %v, want no %q", reasons, unwanted)
	}

	// Where the port list ends up owned — the half of D7 the design does
	// guarantee.
	applyEntry := managedFieldsEntry(t, corrected.ManagedFields, bosunFieldManager, metav1.ManagedFieldsOperationApply)
	assertOwnsField(t, applyEntry, servicePortFieldPath(8080)...)

	// The other half, as the run above actually shows it. The prune goes out under
	// bosun's own field manager, and structured-merge-diff keys managers by name
	// *and* operation, so bosun now has a second, Update-operation entry — and the
	// apply that follows does not empty it. It cannot: the prune already made the
	// list correct, so the apply modifies nothing, so there is no conflict for
	// ForceOwnership to resolve. That is the very mechanism that stopped
	// server-side apply from fixing this on its own, met again one step later. Both
	// entries therefore co-own the same port entry, permanently, and this test
	// asserts neither co-ownership nor its absence.
	//
	// What it does assert is that the Update entry holds no *stale* key.
	// addBackDanglingItems re-inserts whatever an Update-operation manager owns, so
	// a leftover 9090 here would be a foreign port resurrected by bosun's own next
	// apply — the wedge, rebuilt out of bosun's own bookkeeping.
	if updateEntry, ok := findManagedFieldsEntry(
		corrected.ManagedFields, bosunFieldManager, metav1.ManagedFieldsOperationUpdate); ok {
		assertDoesNotOwnField(t, updateEntry, servicePortFieldPath(9090)...)
	}
}

// The M1 → M2 upgrade path, pinned. Every Service bosun already manages was
// written by controllerutil.CreateOrUpdate — a plain Create, so the API server
// holds a Create-operation entry owning the port list — and any of them whose
// spec.port changed in the CR before the first reconcile under server-side apply
// meets exactly the wedge above on the very first pass of the new binary. There
// is no second chance at this one: without the prune the app never reconciles
// green again.
func TestReconcileAdoptsAnM1ServiceWhosePortChanged(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{
		Image: "nginx:1.27",
		Port:  int32Ptr(9090),
	})

	// M1's setServiceSpec, field for field: the two identifying labels, the
	// selector, and one unnamed port carrying port, targetPort and protocol —
	// written as a whole typed object, because that is what CreateOrUpdate sent.
	// The port is the CR's *old* value.
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      app.Name,
			Labels:    wantSelectorLabels(app.Name),
		},
		Spec: corev1.ServiceSpec{
			Selector: wantSelectorLabels(app.Name),
			Ports: []corev1.ServicePort{{
				Port:       8080,
				TargetPort: intstr.FromInt32(8080),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
	if err := controllerutil.SetControllerReference(app, svc, testScheme); err != nil {
		t.Fatalf("set the controller reference the way M1 did: %v", err)
	}
	if err := c.Create(ctx, svc, client.FieldOwner(m1FieldManager)); err != nil {
		t.Fatalf("create the pre-SSA Service: %v", err)
	}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile over the M1 Service: %v", err)
	}

	adopted := getService(ctx, t, namespace, app.Name)

	if len(adopted.Spec.Ports) != 1 {
		t.Fatalf("Service port count = %d, want 1 (the M1 port must be replaced, not joined): %+v",
			len(adopted.Spec.Ports), adopted.Spec.Ports)
	}
	if got := adopted.Spec.Ports[0].Port; got != 9090 {
		t.Errorf("Service port = %d, want 9090 (the CR's current spec.port)", got)
	}
	if got := adopted.Spec.Ports[0].TargetPort.IntValue(); got != 9090 {
		t.Errorf("Service targetPort = %d, want 9090", got)
	}

	// Adoption proper: the port list is bosun's to assert from here on, and no
	// bosun entry still names the M1 port — an Update-operation manager holding
	// the old key is what addBackDanglingItems would re-insert on the next apply.
	assertOwnsField(t, managedFieldsEntry(t, adopted.ManagedFields, bosunFieldManager,
		metav1.ManagedFieldsOperationApply), servicePortFieldPath(9090)...)
	if updateEntry, ok := findManagedFieldsEntry(
		adopted.ManagedFields, bosunFieldManager, metav1.ManagedFieldsOperationUpdate); ok {
		assertDoesNotOwnField(t, updateEntry, servicePortFieldPath(8080)...)
	}
}

// The other shape of the same wedge, and the one that shows why bosun's port
// stays unnamed. Someone adds a second port by hand; the API server will not
// accept that without a name on every port, so their edit names bosun's port too.
// The exclusive claim discards both — list membership and the name that was
// stamped onto bosun's own entry — and puts the single unnamed port back.
//
// Unnamed is what makes the claim self-enforcing rather than merely enforced: a
// foreign *apply* that tried to add a second port would be rejected at source,
// because the port it must not touch has no name to make the result valid.
func TestReconcileRemovesAForeignSecondServicePort(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{
		Image: "nginx:1.27",
		Port:  int32Ptr(8080),
	})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}

	edited := getService(ctx, t, namespace, app.Name)
	edited.Spec.Ports[0].Name = "http"
	edited.Spec.Ports = append(edited.Spec.Ports, corev1.ServicePort{
		Name:       "metrics",
		Port:       9090,
		TargetPort: intstr.FromInt32(9090),
		Protocol:   corev1.ProtocolTCP,
	})
	if err := c.Update(ctx, edited, client.FieldOwner("kubectl-edit")); err != nil {
		t.Fatalf("add a second Service port as another field manager: %v", err)
	}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile after the second port was added: %v", err)
	}

	pruned := getService(ctx, t, namespace, app.Name)
	if len(pruned.Spec.Ports) != 1 {
		t.Fatalf("Service port count = %d, want 1 (bosun claims the whole list): %+v",
			len(pruned.Spec.Ports), pruned.Spec.Ports)
	}
	if got := pruned.Spec.Ports[0].Port; got != 8080 {
		t.Errorf("Service port = %d, want 8080", got)
	}
	if got := pruned.Spec.Ports[0].Name; got != "" {
		t.Errorf("Service port name = %q, want it unnamed: a name is what would let a "+
			"second port be added beside it", got)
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

// rejectingServiceMonitorApply refuses the ServiceMonitor apply the way an
// admission webhook or a policy engine does — with a Forbidden that comes back
// identically for as long as the policy stands. Every other write passes
// straight through, which is what makes the objects applied after it evidence
// rather than coincidence.
//
// Forbidden and deliberately not a NoKindMatchError: an uninstalled CRD is
// tolerated on purpose (applyUnstructured), so injecting one would test the
// opposite claim and would pass against a reconciler that swallowed every
// monitoring failure there is.
//
// The kind is read off the apply configuration through a GetKind() *string*,
// which is what identifies the three unstructured applies: a typed apply
// configuration carries GetKind() *string instead, so this assertion cannot
// match the Deployment's or the Service's or the dashboard ConfigMap's.
//
// The ServiceMonitor is always refused; the PrometheusRule is opt-in, for the
// reason rejectingOwnedDelete's rejectService is: one refused apply and two
// refused applies prove different things. With one, the objects applied after it
// are evidence the pass carried on; with two, ensureOwnedObjects returns an
// errors.Join and the message reaching the recorder is the only place a newline
// can appear.
type rejectingServiceMonitorApply struct {
	client.Client

	rejectPrometheusRule bool
}

func (c rejectingServiceMonitorApply) Apply(
	ctx context.Context,
	obj runtime.ApplyConfiguration,
	opts ...client.ApplyOption,
) error {
	if unstructuredAC, ok := obj.(interface{ GetKind() string }); ok {
		switch unstructuredAC.GetKind() {
		case serviceMonitorGVK.Kind:
			return apierrors.NewForbidden(
				schema.GroupResource{Group: serviceMonitorGVK.Group, Resource: "servicemonitors"},
				"", fmt.Errorf("denied by policy"))
		case prometheusRuleGVK.Kind:
			if c.rejectPrometheusRule {
				return apierrors.NewForbidden(
					schema.GroupResource{Group: prometheusRuleGVK.Group, Resource: "prometheusrules"},
					"", fmt.Errorf("denied by policy"))
			}
		}
	}
	return c.Client.Apply(ctx, obj, opts...)
}

// A monitoring object bosun cannot write is a reconcile that failed, and it says
// so in the two places a user looks: the Ready condition and a Warning event.
//
// This is the case the four new applies could most plausibly have got wrong in
// either direction. Swallowed, and a cluster whose policy blocks ServiceMonitors
// would report every app as converged while nothing scraped it; returned early,
// and one rejected object would stop the three after it from ever being written
// — so the assertions come in both halves, the failure being reported and the
// rest of the pass completing anyway.
//
// The message has to name the ServiceMonitor. deriveConditions deliberately does
// not enumerate the six owned kinds (its comment says why), so the wrapped error
// is the only thing that tells an operator reading `kubectl describe` which of
// the six failed — and with four of them added in one milestone, "failed to
// ensure the app's owned objects" alone is not an answer.
//
// The first assertion is this test's own control: an injector that stopped
// biting would produce a reconcile with no error at all, and the Fatal there is
// what stops everything below from passing vacuously.
func TestReconcileReportsARejectedServiceMonitorApply(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	reconciler.Client = rejectingServiceMonitorApply{Client: reconciler.Client}

	err := reconcileOnce(ctx, t, reconciler, namespace, app.Name)
	if err == nil {
		t.Fatal("Reconcile error = nil, want the rejected ServiceMonitor apply surfaced for backoff")
	}
	if !strings.Contains(err.Error(), serviceMonitorGVK.Kind) {
		t.Errorf("Reconcile error = %v, want it to name the %s it could not ensure", err, serviceMonitorGVK.Kind)
	}

	// The injector really did stop the write, rather than reporting a failure over
	// an object that reached the cluster anyway.
	monitor := &unstructured.Unstructured{}
	monitor.SetGroupVersionKind(serviceMonitorGVK)
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: app.Name}, monitor); !apierrors.IsNotFound(err) {
		t.Errorf("get ServiceMonitor: error = %v, want NotFound (the apply was refused)", err)
	}

	// The other half of the joined error: the objects after the rejected one were
	// still written. ensureOwnedObjects joins the four observability applies rather
	// than returning on the first, precisely so that one rejected kind does not
	// take the other three down with it — and nothing but the cluster can show it,
	// since a joined error and an early return look the same from the CR's status.
	getThirdPartyObject(ctx, t, c, prometheusRuleGVK, namespace, app.Name)
	getThirdPartyObject(ctx, t, c, otelCollectorGVK, namespace, app.Name)
	getConfigMap(ctx, t, namespace, app.Name+"-dashboard")
	getDeployment(ctx, t, namespace, app.Name)
	getService(ctx, t, namespace, app.Name)

	stored := getApp(ctx, t, namespace, app.Name)
	ready := meta.FindStatusCondition(stored.Status.Conditions, platformv1alpha1.ConditionReady)
	if ready == nil {
		t.Fatalf("no %q condition, want one", platformv1alpha1.ConditionReady)
	}
	if ready.Status != metav1.ConditionFalse {
		t.Errorf("%s status = %q, want %q", platformv1alpha1.ConditionReady, ready.Status, metav1.ConditionFalse)
	}
	if ready.Reason != conditionReasonReconcileFailed {
		t.Errorf("%s reason = %q, want %q", platformv1alpha1.ConditionReady, ready.Reason, conditionReasonReconcileFailed)
	}
	if !strings.Contains(ready.Message, serviceMonitorGVK.Kind) {
		t.Errorf("%s message = %q, want it to name the %s: the condition is where an operator finds out "+
			"which of the six owned objects failed", platformv1alpha1.ConditionReady, ready.Message, serviceMonitorGVK.Kind)
	}

	want := corev1.EventTypeWarning + " " + eventReasonReconcileFailed
	if reasons := recordedReasons(t, recorder); !containsReason(reasons, want) {
		t.Errorf("recorded events = %v, want one %q", reasons, want)
	}
}

// Two refused applies is the converging pass's twin of the two refused deletes
// below, and the one shape that produces a multi-line error here:
// ensureOwnedObjects joins its four observability failures, and errors.Join's
// Error() separates them with a newline. `kubectl describe` renders events in a
// table, one row per event, so a newline breaks the table apart at exactly the
// moment an operator is reading it to find out why the app will not converge.
//
// The single-kind case above cannot see this: one rejected apply is one error,
// and its message has no newline in it whichever way the event is written.
func TestReconcileReportsASingleLineWarningWhenTwoOwnedAppliesAreRejected(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	reconciler.Client = rejectingServiceMonitorApply{Client: reconciler.Client, rejectPrometheusRule: true}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err == nil {
		t.Fatal("Reconcile error = nil, want both rejected applies surfaced for backoff")
	}

	// Read raw rather than through recordedReasons, which keeps only the type and
	// the reason — the message is the whole claim here. Selected out of the pass's
	// events rather than taken as the first one: the Deployment and the Service are
	// created successfully in the same pass and announce themselves, so the Warning
	// is not the only event on the channel.
	var warning string
	for {
		var raw string
		select {
		case raw = <-recorder.Events:
		default:
			t.Fatal("no Warning recorded, want one naming both rejected applies")
		}
		if strings.HasPrefix(raw, corev1.EventTypeWarning+" "+eventReasonReconcileFailed) {
			warning = raw
			break
		}
	}

	if strings.Contains(warning, "\n") {
		t.Errorf("recorded event = %q, want no newline: kubectl describe renders events one per row", warning)
	}
	if !strings.Contains(warning, serviceMonitorGVK.Kind) || !strings.Contains(warning, prometheusRuleGVK.Kind) {
		t.Errorf("recorded event = %q, want it to name both the %s and the %s it could not ensure",
			warning, serviceMonitorGVK.Kind, prometheusRuleGVK.Kind)
	}
	if !strings.Contains(warning, "; ") {
		t.Errorf("recorded event = %q, want the two joined apply failures separated by %q", warning, "; ")
	}
}

// unservedObservabilityCRDApply answers every unstructured apply the way a
// cluster with neither prometheus-operator nor the OpenTelemetry Operator
// installed does — with the error the RESTMapper raises for a kind no API group
// serves — and passes every typed apply straight through.
//
// Injected rather than achieved by uninstalling a CRD: the three vendored CRDs
// are installed once for the whole suite (TestMain), and half the tests in this
// file read the objects they define.
//
// The error is a real *meta.NoKindMatchError, constructed rather than imitated.
// The branch under test is guarded by meta.IsNoMatchError, which type-asserts;
// an errors.New with the same text reads identically in a failure message and
// would send the reconcile down the ordinary failure path, proving the opposite
// of what this test claims.
//
// Matching on "carries a GroupVersionKind() method" is matching on "went through
// applyUnstructured": client.ApplyConfigurationFromUnstructured embeds the
// *unstructured.Unstructured, while a generated apply configuration exposes only
// GetKind() *string and GetAPIVersion() *string — which is what stops this from
// biting the Deployment, the Service and the dashboard ConfigMap, exactly as it
// stops rejectingServiceMonitorApply above.
type unservedObservabilityCRDApply struct {
	client.Client
}

func (c unservedObservabilityCRDApply) Apply(
	ctx context.Context,
	obj runtime.ApplyConfiguration,
	opts ...client.ApplyOption,
) error {
	if unstructuredAC, ok := obj.(interface {
		GroupVersionKind() schema.GroupVersionKind
	}); ok {
		gvk := unstructuredAC.GroupVersionKind()
		return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
	}
	return c.Client.Apply(ctx, obj, opts...)
}

// A cluster that serves none of the three observability CRDs is a supported
// cluster, not a broken one: `make dev-install` and hack/preview-e2e.sh install
// bosun's own three CRDs and nothing else. So the applies that cannot land are
// tolerated, and the app they observe still goes Ready.
//
// tearDown's half of that decision is proven on a live bare cluster by
// hack/preview-e2e.sh — an intolerant DELETE wedges every ManagedApp in
// Terminating, which is impossible to miss. The apply half runs on every one of
// those same bare-cluster passes and is invisible there: it looks exactly like a
// converged reconcile, which is precisely the reason it needs asserting here.
//
// Ready=True is the assertion that carries the decision. A reconcile that
// returned no error but reported the app degraded would satisfy every other
// check below while still telling the operator of a deliberately
// operator-less cluster that their app is broken, for ever, with nothing to fix.
//
// The Warning check is the second half of that: the branch logs at Info by
// design, and a Warning that fires on every pass of a normal cluster is a
// Warning operators learn to scroll past.
func TestReconcileToleratesObservabilityCRDsThatAreNotInstalled(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	// The three CRD-backed objects, which are exactly the ones the injector
	// answers with a no-kind match. Their count is also how many skip lines one
	// pass must log, so the two claims read one slice rather than two literals.
	unservedKinds := []schema.GroupVersionKind{serviceMonitorGVK, prometheusRuleGVK, otelCollectorGVK}

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	reconciler.Client = unservedObservabilityCRDApply{Client: reconciler.Client}

	loggedCtx, logged := captureLogs(ctx)
	if err := reconcileOnce(loggedCtx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile against a cluster serving none of the observability CRDs = %v, want nil: "+
			"a kind the cluster does not serve is not a failure to converge", err)
	}

	// Both controls for everything below, and Fatal for that reason. The objects
	// really did not reach the cluster — so the successful pass above is tolerance
	// rather than a reconcile that quietly wrote them anyway — and the tolerating
	// branch is the one that let it through, rather than some other swallow.
	for _, gvk := range unservedKinds {
		stub := &unstructured.Unstructured{}
		stub.SetGroupVersionKind(gvk)
		err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: app.Name}, stub)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("get %s: error = %v, want NotFound (its apply was answered with a no-kind match)", gvk.Kind, err)
		}
	}
	skipped := 0
	for _, message := range *logged {
		if message == logOwnedObjectSkipped {
			skipped++
		}
	}
	if skipped != len(unservedKinds) {
		t.Fatalf("logged %v, want %d %q lines: a skip nobody can see is a cluster nobody can fix",
			*logged, len(unservedKinds), logOwnedObjectSkipped)
	}

	// The objects whose kinds the cluster does serve were still written. The
	// Deployment and the Service say the injector matched only the unstructured
	// applies; the dashboard ConfigMap is applied after all three skipped ones, so
	// it says a tolerated skip did not end the pass.
	getDeployment(ctx, t, namespace, app.Name)
	getService(ctx, t, namespace, app.Name)
	getConfigMap(ctx, t, namespace, app.Name+"-dashboard")

	// envtest runs no Deployment controller, so the status it would have written
	// is written here — the same accepted fake, and for the same reason, as
	// TestReconcileMarksTheAppReadyWhenAllReplicasAreAvailable.
	dep := getDeployment(ctx, t, namespace, app.Name)
	dep.Status.ObservedGeneration = dep.Generation
	dep.Status.Replicas = 1
	dep.Status.ReadyReplicas = 1
	dep.Status.AvailableReplicas = 1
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
	if ready.Status != metav1.ConditionTrue || ready.Reason != conditionReasonAvailable {
		t.Errorf("%s = %q/%q, want %q/%q: a cluster deliberately without prometheus-operator is in its "+
			"expected configuration, not degraded", platformv1alpha1.ConditionReady,
			ready.Status, ready.Reason, metav1.ConditionTrue, conditionReasonAvailable)
	}

	// Every event from both passes, not just the last: the skips happened on each
	// of them, and a Warning raised on either is one an operator would see on every
	// reconcile this cluster ever runs.
	for _, reason := range recordedReasons(t, recorder) {
		if strings.HasPrefix(reason, corev1.EventTypeWarning) {
			t.Errorf("recorded event %q, want no %s: the skipped CRDs are the cluster's normal state",
				reason, corev1.EventTypeWarning)
		}
	}
}

// A ManagedApp the API server no longer holds is not an error and needs no
// requeue, because teardown has already run: the finalizer is what kept the CR
// readable until the Deployment and the Service were gone, so a Get that returns
// NotFound is reporting a cleanup that finished, not one that was skipped.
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

// The finalizer and teardown cases below all rest on one property of this
// environment: envtest starts no kube-controller-manager, and therefore no
// garbage collector. On a real cluster the owner references would reap the
// Deployment and the Service whether or not bosun ever issued a DELETE, so their
// absence would prove nothing. Here nothing else can remove them, which makes
// "both children are NotFound afterwards" a statement about this controller's
// own writes. Finalizer removal is an ordinary Update the API server honours, so
// the CR's disappearance is observable for the same reason.

// One pass has to leave a stored finalizer *and* both children: the finalizer
// detour is not allowed to cost a reconcile, or every new ManagedApp would spend
// one pass converging nothing.
//
// It deliberately claims no ordering. After a single pass the CR carries the
// finalizer and both objects exist whichever way round the two steps ran, so
// nothing in this body could tell them apart. The ordering — finalizer first, so
// no owned object can outlive a CR that never waits for it — is pinned by
// TestReconcileCreatesNoOwnedObjectsWhenTheManagedAppVanishesBeforeTheFinalizerLands,
// whose applies == 0 is the only assertion in this suite that discriminates on it.
func TestReconcileStoresTheFinalizerAndConvergesBothOwnedObjectsInOnePass(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// Read back from the API server rather than trusting the in-memory object the
	// reconciler updated: the claim is that the finalizer was stored, and only a
	// stored finalizer makes a delete wait.
	stored := getApp(ctx, t, namespace, app.Name)
	if !slices.Contains(stored.Finalizers, managedAppFinalizer) {
		t.Errorf("ManagedApp finalizers = %v, want them to contain %q", stored.Finalizers, managedAppFinalizer)
	}

	// Both getters fail the test if the object is not there, so their bare calls
	// are the assertion: the same pass that took the finalizer detour still
	// converged everything it owns.
	getDeployment(ctx, t, namespace, app.Name)
	getService(ctx, t, namespace, app.Name)
}

// ownedObjectStubs names every object one ManagedApp owns, as empty objects a
// Get can be issued against. Each call builds a fresh set, because a Get fills
// the object it is handed and a reused one would answer the second question with
// the first one's contents.
//
// It is a list of stubs rather than of getters so that the same set states both
// halves of a teardown claim — every object is there beforehand, and none is
// afterwards — from one place. The kind is carried alongside because a NotFound
// on the wrong object is otherwise reported as `*v1.ConfigMap`, and two of the
// six are ConfigMaps to a reader who does not know which name is whose.
func ownedObjectStubs(t *testing.T, namespace, name string) []struct {
	kind string
	obj  client.Object
} {
	t.Helper()

	objectMeta := metav1.ObjectMeta{Namespace: namespace, Name: name}
	stubs := []struct {
		kind string
		obj  client.Object
	}{
		{"Deployment", &appsv1.Deployment{ObjectMeta: objectMeta}},
		{"Service", &corev1.Service{ObjectMeta: objectMeta}},
		{serviceMonitorGVK.Kind, newThirdPartyObject(serviceMonitorGVK, namespace, name, nil)},
		{prometheusRuleGVK.Kind, newThirdPartyObject(prometheusRuleGVK, namespace, name, nil)},
		{otelCollectorGVK.Kind, newThirdPartyObject(otelCollectorGVK, namespace, name, nil)},
		// The one owned object that does not take the CR's own name.
		{"dashboard ConfigMap", &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name + "-dashboard",
		}}},
	}

	// The list and the constant must not drift apart: the Deleted events are
	// counted against ownedObjectCount, and a list that lost an entry would agree
	// with a teardown that had lost the same one.
	if len(stubs) != ownedObjectCount {
		t.Fatalf("owned object stubs = %d, want %d (ownedObjectCount)", len(stubs), ownedObjectCount)
	}
	return stubs
}

// The milestone's central claim, end to end: deleting a ManagedApp removes every
// object bosun created and only then lets the CR go.
//
// All six, in one pass, is the part M6 put at risk. Four of them were added to
// ensureOwnedObjects and to tearDown separately, and nothing but a check on the
// cluster couples the two lists — an object converged but never deleted survives
// its owner here, where envtest runs no garbage collector to hide the omission,
// exactly as it would on a cluster whose owner references were stripped.
//
// The assertion made *before* the second reconcile is the load-bearing one. It
// is the only place the finalizer's blocking is visible at all: a CR that is
// still readable, carrying a deletionTimestamp, is the API server saying it
// accepted the delete and is waiting for someone. Without it the rest of this
// test would also pass for a controller with no finalizer whatsoever, since the
// children would then be deleted by the same reconcile for a CR that had already
// vanished.
func TestDeletingAManagedAppTearsDownItsOwnedObjectsAndRemovesTheFinalizer(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// The control for the absences asserted after the teardown: every one of the
	// six is in the API server first, so "NotFound" below is a deletion rather than
	// an object that was never created.
	for _, owned := range ownedObjectStubs(t, namespace, app.Name) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(owned.obj), owned.obj); err != nil {
			t.Fatalf("get %s before the teardown: %v (it must exist for its absence afterwards to mean anything)",
				owned.kind, err)
		}
	}

	// Drained so the Deleted events counted below are this test's teardown and not
	// the creation's leftovers.
	recordedReasons(t, recorder)

	terminating := deleteApp(ctx, t, namespace, app.Name)
	if terminating.DeletionTimestamp.IsZero() {
		t.Fatalf("deletionTimestamp on the deleted ManagedApp = %v, want it set: "+
			"the API server marks a finalized object instead of removing it", terminating.DeletionTimestamp)
	}
	if !slices.Contains(terminating.Finalizers, managedAppFinalizer) {
		t.Fatalf("finalizers on the terminating ManagedApp = %v, want them to contain %q",
			terminating.Finalizers, managedAppFinalizer)
	}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("teardown Reconcile: %v", err)
	}

	for _, owned := range ownedObjectStubs(t, namespace, app.Name) {
		err := c.Get(ctx, client.ObjectKeyFromObject(owned.obj), owned.obj)
		if !apierrors.IsNotFound(err) {
			t.Errorf("get %s after teardown: error = %v, want NotFound", owned.kind, err)
		}
	}

	if !appIsGone(ctx, t, namespace, app.Name) {
		t.Errorf("ManagedApp %s/%s is still present after teardown, want it gone: "+
			"removing the last finalizer is what lets the API server finish the delete", namespace, app.Name)
	}

	// One per object removed. The events outlive the CR they describe, so they are
	// the only record of the teardown an operator can still go and find.
	reasons := recordedReasons(t, recorder)
	var deleted int
	for _, reason := range reasons {
		if reason == corev1.EventTypeNormal+" "+eventReasonDeleted {
			deleted++
		}
	}
	if deleted != ownedObjectCount {
		t.Errorf("Deleted events = %d, want %d (one per owned object); got %v",
			deleted, ownedObjectCount, reasons)
	}

	// A teardown that worked says so and nothing else. The warning a rejected
	// teardown emits has to be conditional on the failure, or every deleted
	// ManagedApp would leave a Warning behind that outlives it in the namespace.
	unwanted := corev1.EventTypeWarning + " " + eventReasonReconcileFailed
	if containsReason(reasons, unwanted) {
		t.Errorf("recorded events = %v, want no %q on a teardown that completed", reasons, unwanted)
	}
}

// Teardown must survive being run against a cluster where it has nothing left to
// do, because that is what a restart looks like. A manager killed after deleting
// both objects but before removing the finalizer comes back to exactly this
// state: a Terminating CR whose children are already gone. If the second attempt
// treated NotFound as a failure it would return an error forever and the CR would
// never be released.
//
// Silence is half the claim. A pass that deletes nothing must say nothing, or
// every restart would announce a teardown that had already happened.
func TestTeardownIsIdempotentWhenTheOwnedObjectsAreAlreadyGone(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// Deleted by hand, which is what stands in for the earlier teardown pass this
	// one is resuming after. Every owned object, not just the two workload ones:
	// a single survivor would be deleted by the pass below and would announce it,
	// which is the silence half of the claim.
	objectMeta := metav1.ObjectMeta{Namespace: namespace, Name: app.Name}
	owned := []client.Object{
		&appsv1.Deployment{ObjectMeta: objectMeta},
		&corev1.Service{ObjectMeta: objectMeta},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: app.Name + "-dashboard"}},
		newThirdPartyObject(serviceMonitorGVK, namespace, app.Name, nil),
		newThirdPartyObject(prometheusRuleGVK, namespace, app.Name, nil),
		newThirdPartyObject(otelCollectorGVK, namespace, app.Name, nil),
	}
	for _, obj := range owned {
		if err := c.Delete(ctx, obj); err != nil {
			t.Fatalf("delete the owned %T %s by hand: %v", obj, obj.GetName(), err)
		}
	}
	recordedReasons(t, recorder)

	deleteApp(ctx, t, namespace, app.Name)

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("teardown Reconcile with nothing left to delete: %v", err)
	}

	if !appIsGone(ctx, t, namespace, app.Name) {
		t.Errorf("ManagedApp %s/%s is still present, want it gone: a teardown with nothing to delete "+
			"still has a finalizer to remove", namespace, app.Name)
	}

	reasons := recordedReasons(t, recorder)
	for _, reason := range reasons {
		if reason == corev1.EventTypeNormal+" "+eventReasonDeleted {
			t.Errorf("recorded events = %v, want no %q: nothing was deleted on this pass",
				reasons, corev1.EventTypeNormal+" "+eventReasonDeleted)
			break
		}
	}
}

// staleManagedAppCache answers every ManagedApp read from a snapshot the caller
// captured earlier, whatever the API server currently holds. It is the only way
// to reach the two windows below from a test: both need the CR's *read* and the
// CR's *existence* to disagree, and a reconcile whose own Get goes to the API
// server can never see that — once the CR is gone the Get returns NotFound and
// Reconcile is finished before the code under test runs.
//
// A real manager reads through an informer cache that lags every DELETE by a
// few milliseconds, so this wrapper is not a contrivance: it is that lag, made
// deterministic. Everything but ManagedApp passes through, because the writes
// still have to reach the real API server — that is what produces the NotFound.
type staleManagedAppCache struct {
	client.Client

	app *platformv1alpha1.ManagedApp
}

func (c staleManagedAppCache) Get(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
	opts ...client.GetOption,
) error {
	if into, ok := obj.(*platformv1alpha1.ManagedApp); ok {
		// Deep-copied so the reconciler's own mutations — RemoveFinalizer, the
		// status it never writes here — cannot reach back into the snapshot and
		// change what a later pass would read.
		c.app.DeepCopyInto(into)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// conflictingManagedAppUpdate rejects every write to a ManagedApp with the 409
// the API server returns when the stored resourceVersion has moved on. Only the
// CR is affected: the owned objects still delete for real, so teardown reaches
// the finalizer removal with nothing left owing.
type conflictingManagedAppUpdate struct {
	client.Client
}

func (c conflictingManagedAppUpdate) Update(
	ctx context.Context,
	obj client.Object,
	opts ...client.UpdateOption,
) error {
	if app, ok := obj.(*platformv1alpha1.ManagedApp); ok {
		return apierrors.NewConflict(
			schema.GroupResource{Group: platformv1alpha1.GroupVersion.Group, Resource: "managedapps"},
			app.Name,
			fmt.Errorf("the object has been modified; please apply your changes to the latest version"))
	}
	return c.Client.Update(ctx, obj, opts...)
}

// Two reconciles of the same terminating CR can be in flight at once — a delete
// event and an owned object's delete event both enqueue it — and the second one
// reads a cache that has not yet seen the CR disappear. It therefore enters
// teardown for a CR that is already out of etcd, and its finalizer-removal
// Update comes back NotFound. That is not a failure: the API server only drops a
// deleting object once its *last* finalizer is off, so the NotFound is proof
// bosun's finalizer is already gone, and this same pass's two deletes already
// returned success-or-NotFound. Nothing is owed, and an error here would be
// counted in controller_runtime_reconcile_errors_total for work that completed.
//
// The stale-cache seam is what makes this reachable at all. Simply reconciling
// twice proves nothing: the second pass's own Get returns NotFound and
// client.IgnoreNotFound ends the reconcile before teardown is ever entered.
func TestTeardownDoesNotErrorWhenTheManagedAppIsAlreadyGone(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// The snapshot the duplicate pass will read: a CR carrying the deletionTimestamp
	// and the finalizer, exactly as an informer that missed the DELETE still holds it.
	terminating := deleteApp(ctx, t, namespace, app.Name)

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("teardown Reconcile: %v", err)
	}
	if !appIsGone(ctx, t, namespace, app.Name) {
		t.Fatalf("ManagedApp %s/%s is still present after teardown, want it gone: "+
			"the duplicate pass below is only meaningful once the CR is out of etcd", namespace, app.Name)
	}

	// Drained and zeroed so everything asserted below belongs to the duplicate pass.
	recordedReasons(t, recorder)
	*counts = writeCounts{}

	reconciler.Client = staleManagedAppCache{Client: reconciler.Client, app: terminating}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Errorf("duplicate teardown Reconcile error = %v, want nil: the CR is already gone, "+
			"so its finalizer is already off and nothing is left to remove", err)
	}

	// The pass removed nothing, so it must have announced nothing: a Deleted event
	// outlives the CR, and a second one would claim a teardown that never happened.
	if reasons := recordedReasons(t, recorder); containsReason(reasons, corev1.EventTypeNormal+" "+eventReasonDeleted) {
		t.Errorf("recorded events = %v, want no %q: this pass deleted nothing",
			reasons, corev1.EventTypeNormal+" "+eventReasonDeleted)
	}

	// One write and one only — the finalizer-removal Update that came back
	// NotFound. More would mean the pass converged something on a CR that is gone.
	if counts.mutations != 1 {
		t.Errorf("mutations during the duplicate teardown = %d, want 1 (the finalizer-removal Update)",
			counts.mutations)
	}
}

// The negative control for the test above. "NotFound is success" must not have
// become "failure is success": a finalizer-removal Update that fails for any
// other reason has to keep the finalizer on the CR and requeue, or bosun would
// release a CR whose teardown it never finished.
//
// Conflict is the right rejection to test with, and deliberately not swallowed:
// a 409 proves the CR is still in etcd, so the next pass re-Gets it and
// converges from whatever it finds.
func TestTeardownKeepsTheFinalizerWhenTheRemovalUpdateFails(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	deleteApp(ctx, t, namespace, app.Name)

	// Installed only now, so the finalizer this test needs on the CR was stored by
	// an unobstructed pass.
	reconciler.Client = conflictingManagedAppUpdate{Client: reconciler.Client}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err == nil {
		t.Error("teardown Reconcile error = nil, want the rejected finalizer removal reported: " +
			"a failed removal must requeue, not be treated as a completed teardown")
	}

	stored := getApp(ctx, t, namespace, app.Name)
	if !slices.Contains(stored.Finalizers, managedAppFinalizer) {
		t.Errorf("ManagedApp finalizers = %v, want them to still contain %q: the removal was rejected",
			stored.Finalizers, managedAppFinalizer)
	}
}

// rejectingOwnedDelete refuses to delete the owned Deployment the way an
// admission webhook or a stuck quota does — with a Forbidden that will come back
// identically for as long as the policy stands, which is what makes the CR wedge
// in Terminating rather than fail once.
//
// The Deployment is always refused; the Service is opt-in, because one child
// refused and both children refused prove different things. With one, the other
// child's Deleted event is evidence the seam bites where it is aimed; with both,
// tearDown returns an errors.Join and the message reaching the recorder is the
// only place a newline can appear.
type rejectingOwnedDelete struct {
	client.Client

	rejectService bool
}

func (c rejectingOwnedDelete) Delete(
	ctx context.Context,
	obj client.Object,
	opts ...client.DeleteOption,
) error {
	switch owned := obj.(type) {
	case *appsv1.Deployment:
		return apierrors.NewForbidden(
			schema.GroupResource{Group: appsv1.GroupName, Resource: "deployments"},
			owned.Name,
			fmt.Errorf("denied by policy"))
	case *corev1.Service:
		if c.rejectService {
			return apierrors.NewForbidden(
				schema.GroupResource{Resource: "services"},
				owned.Name,
				fmt.Errorf("denied by policy"))
		}
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// A teardown that cannot finish leaves the CR in Terminating indefinitely, and
// the manager's stderr is not where the person holding kubectl on that namespace
// can read why. The event is: it is an object in the namespace, attached to a CR
// that is on its way out, which is the whole reason it has to be written to the
// API server rather than logged.
//
// The last two assertions are what separate this from the wrong fix. A
// reconciler that emitted the warning and then returned nil — treating the
// announcement as the handling — would leave a Deployment running with no CR to
// name it, and the finalizer already off, so nothing would ever try again.
func TestTeardownReportsAWarningWhenAnOwnedDeleteIsRejected(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	deleteApp(ctx, t, namespace, app.Name)

	// Drained so the events asserted below are the teardown's, and the wrapper is
	// installed only now so the finalizer this test needs was stored by an
	// unobstructed pass.
	recordedReasons(t, recorder)
	reconciler.Client = rejectingOwnedDelete{Client: reconciler.Client}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err == nil {
		t.Error("teardown Reconcile error = nil, want the rejected Deployment delete surfaced for backoff")
	}

	want := corev1.EventTypeWarning + " " + eventReasonReconcileFailed
	if reasons := recordedReasons(t, recorder); !containsReason(reasons, want) {
		t.Errorf("recorded events = %v, want one %q: a wedged teardown has to say so on the object", reasons, want)
	}

	stored := getApp(ctx, t, namespace, app.Name)
	if !slices.Contains(stored.Finalizers, managedAppFinalizer) {
		t.Errorf("ManagedApp finalizers = %v, want them to still contain %q: the Deployment is still there",
			stored.Finalizers, managedAppFinalizer)
	}
}

// Two owned deletes refused is the one shape that produces a multi-line error:
// tearDown joins the two delete failures, and errors.Join's Error() separates
// them with a newline. `kubectl describe` renders events in a table, one row per
// event, so a newline in the message breaks the table apart at exactly the
// moment an operator is reading it to find out why a CR will not go away.
//
// The assertion is on the message rather than the reason on purpose: the reason
// is already covered by the single-child case above, and it would keep passing
// with the flattening removed.
func TestTeardownReportsASingleLineWarningWhenBothOwnedDeletesAreRejected(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	deleteApp(ctx, t, namespace, app.Name)

	// Drained so the message read below is this pass's, and installed only now so
	// both children exist to be refused.
	recordedReasons(t, recorder)
	reconciler.Client = rejectingOwnedDelete{Client: reconciler.Client, rejectService: true}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err == nil {
		t.Fatal("teardown Reconcile error = nil, want both rejected deletes surfaced for backoff")
	}

	// Read raw rather than through recordedReasons, which keeps only the type and
	// the reason — the message is the whole claim here. Selected out of the pass's
	// events rather than taken as the first one: the four objects the injector
	// leaves alone are deleted successfully in the same pass and announce
	// themselves, so the Warning is not the only event on the channel.
	var warning string
	for {
		var raw string
		select {
		case raw = <-recorder.Events:
		default:
			t.Fatal("no Warning recorded, want one naming both rejected deletes")
		}
		if strings.HasPrefix(raw, corev1.EventTypeWarning+" "+eventReasonReconcileFailed) {
			warning = raw
			break
		}
	}

	if strings.Contains(warning, "\n") {
		t.Errorf("recorded event = %q, want no newline: kubectl describe renders events one per row", warning)
	}
	if !strings.Contains(warning, "; ") {
		t.Errorf("recorded event = %q, want the two joined delete failures separated by %q", warning, "; ")
	}
}

// ensureFinalizer has the same window as teardown's removal, in the other
// direction: the CR is live at Get time, not necessarily at Update time. Delete
// a brand-new ManagedApp before its first reconcile lands and the API server
// removes it immediately — there is no finalizer yet to hold it — so the add
// comes back NotFound.
//
// Dropping that error is only half the fix, and the half this test is not about.
// The pass must also *stop*: converging on would apply a Deployment and a Service
// owned by a UID that no longer exists, and envtest's API server accepts both
// happily. With no garbage collector running here, nothing would ever remove
// them — which is exactly what an orphaned owner reference means on a real
// cluster too, once the UID it names is gone.
func TestReconcileCreatesNoOwnedObjectsWhenTheManagedAppVanishesBeforeTheFinalizerLands(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})

	// Captured before the delete: a CR with no deletionTimestamp and no finalizer,
	// which is what an informer that has not seen the DELETE still serves.
	live := app.DeepCopy()
	if err := c.Delete(ctx, &platformv1alpha1.ManagedApp{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: app.Name},
	}); err != nil {
		t.Fatalf("delete the ManagedApp before its first reconcile: %v", err)
	}
	if !appIsGone(ctx, t, namespace, app.Name) {
		t.Fatalf("ManagedApp %s/%s survived the delete, want it gone: "+
			"nothing has put a finalizer on it yet", namespace, app.Name)
	}

	reconciler.Client = staleManagedAppCache{Client: reconciler.Client, app: live}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Errorf("Reconcile error = %v, want nil: a CR that no longer exists needs no finalizer", err)
	}

	if counts.applies != 0 {
		t.Errorf("applies = %d, want 0: the pass must return once the finalizer cannot be stored",
			counts.applies)
	}
	for _, owned := range []struct {
		kind string
		obj  client.Object
	}{
		{"Deployment", &appsv1.Deployment{}},
		{"Service", &corev1.Service{}},
	} {
		err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: app.Name}, owned.obj)
		if !apierrors.IsNotFound(err) {
			t.Errorf("get %s: error = %v, want NotFound: it would be owned by a UID that no longer exists",
				owned.kind, err)
		}
	}

	// Nothing failed here, so nothing may be announced as a failure: the warning
	// the sibling tests demand belongs to the errors this branch swallows on
	// purpose, and an unconditional emission would attach one to every CR that was
	// simply deleted early.
	unwanted := corev1.EventTypeWarning + " " + eventReasonReconcileFailed
	if reasons := recordedReasons(t, recorder); containsReason(reasons, unwanted) {
		t.Errorf("recorded events = %v, want no %q: a vanished CR is not a failure", reasons, unwanted)
	}
}

// The warning above is worth nothing if it only reaches the recorder when the
// finalizer write is swallowed anyway. Every other rejection has to be both
// returned and announced — and the pass must still stop, which is what makes the
// missing Deployment an assertion rather than a side note.
//
// Conflict is the rejection to use: it is what the API server really returns
// when the cached CR has moved on, and it is the one case the existing
// swallow-NotFound branch must not cover.
func TestReconcileReportsAWarningWhenTheFinalizerCannotBeAdded(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})

	// Installed before the first pass, so the finalizer is never stored at all and
	// the very first Update ensureFinalizer issues is the one that is rejected.
	reconciler.Client = conflictingManagedAppUpdate{Client: reconciler.Client}

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err == nil {
		t.Error("Reconcile error = nil, want the rejected finalizer write surfaced for backoff")
	}

	want := corev1.EventTypeWarning + " " + eventReasonReconcileFailed
	if reasons := recordedReasons(t, recorder); !containsReason(reasons, want) {
		t.Errorf("recorded events = %v, want one %q", reasons, want)
	}

	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: app.Name}, &appsv1.Deployment{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("get Deployment: error = %v, want NotFound: no finalizer means nothing may be created yet", err)
	}
}

// The regression this pins is an ordering defect, and it is invisible in the end
// state. Put the deletion branch *after* ensureOwnedObjects and a terminating
// pass re-applies the Deployment and the Service and then deletes them again: the
// cluster afterwards is byte-identical, the test above stays green, and the
// controller is writing to a CR the API server is only holding open for it.
//
// So the observable has to be the write, not the absence. A terminating pass
// issues no apply at all, and the applies counter is the only thing that can say
// so — which is why this is a separate test rather than another assertion on the
// teardown above.
func TestReconcileDoesNotRecreateOwnedObjectsWhileTerminating(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, counts := newReconciler(t)

	app := createApp(ctx, t, namespace, "", platformv1alpha1.ManagedAppSpec{Image: "nginx:1.27"})
	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// Snapshotted rather than assumed to be 2: what this test claims is that the
	// terminating pass adds none, whatever the converging one cost.
	before := counts.applies

	deleteApp(ctx, t, namespace, app.Name)

	if err := reconcileOnce(ctx, t, reconciler, namespace, app.Name); err != nil {
		t.Fatalf("teardown Reconcile: %v", err)
	}

	if counts.applies != before {
		t.Errorf("applies during the terminating Reconcile = %d, want %d (a terminating CR is never re-applied)",
			counts.applies-before, 0)
	}

	// The cheap corroboration: whatever the pass wrote, the Deployment is not
	// there when it ends.
	var dep appsv1.Deployment
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: app.Name}, &dep)
	if !apierrors.IsNotFound(err) {
		t.Errorf("get Deployment after the terminating Reconcile: error = %v, want NotFound", err)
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
		Recorder: mgr.GetEventRecorder("managedapp-controller"),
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
	// tests — the events are Event objects in the API server. That makes this the
	// only place the action is visible: the fake recorder discards it, and the API
	// server rejects an events.k8s.io/v1 Event whose action is empty, so a
	// reconciler that stopped naming one would not fail this assertion — it would
	// fail to publish the event at all and time out above.
	created := waitForEventReason(ctx, t, namespace, eventReasonCreated)
	if created.Action != eventActionConverging {
		t.Errorf("Created event action = %q, want %q (the exit the pass took)",
			created.Action, eventActionConverging)
	}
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

// waitForEventReason polls until an Event with the given reason exists in the
// namespace and returns it, so a caller can assert on the fields the fake
// recorder never sees — the action above all. The list is the core/v1 view: the
// controllers publish through events.k8s.io/v1, and the API server serves the
// same objects under both, mapping note onto message and action onto action.
func waitForEventReason(ctx context.Context, t *testing.T, namespace, reason string) corev1.Event {
	t.Helper()

	var found corev1.Event
	err := wait.PollUntilContextTimeout(ctx, pollInterval, pollTimeout, true,
		func(ctx context.Context) (bool, error) {
			var list corev1.EventList
			if err := apiClient.List(ctx, &list, client.InNamespace(namespace)); err != nil {
				return false, nil
			}
			for _, event := range list.Items {
				if event.Reason == reason {
					found = event
					return true, nil
				}
			}
			return false, nil
		})
	if err != nil {
		t.Fatalf("wait for an Event with reason %q in %s: %v", reason, namespace, err)
	}
	return found
}

// The limit the controllers truncate their event notes to, proved against a
// real kube-apiserver rather than restated from the source.
//
// It is not a limit any bosun code can enforce or observe at runtime. The
// broadcaster writes events on its own goroutine and swallows the rejection —
// twelve retries, a log line, and the event is gone — so the only place the
// ceiling is visible at all is here, in a direct create. That makes this test
// the thing that would notice if a future Kubernetes moved the number, which is
// the risk the unexported constant carries.
//
// Three cases, and the third is the one worth the test: a note of 1024 runes
// that are two bytes each is rejected, so the check counts bytes and not runes.
// A rune-based truncation would pass every other assertion in this suite and
// still lose half the events it was written to save.
//
// The events are created through the events.k8s.io/v1 API with EventTime set,
// because that is exactly what makes the strict validation branch apply — the
// deprecated recorder left EventTime zero, which is why this limit was
// unreachable before the migration.
func TestTheAPIServerRejectsAnEventNoteOverAThousandAndTwentyFourBytes(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	tests := []struct {
		name       string
		note       string
		wantStored bool
	}{
		{
			// "Longer than", not "as long as": the boundary the truncation aims at.
			name:       "exactly 1024 bytes",
			note:       strings.Repeat("a", 1024),
			wantStored: true,
		},
		{
			name:       "1025 bytes",
			note:       strings.Repeat("a", 1025),
			wantStored: false,
		},
		{
			name:       "1024 runes of two bytes each",
			note:       strings.Repeat("é", 1024),
			wantStored: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			event := &eventsv1.Event{
				ObjectMeta:          metav1.ObjectMeta{GenerateName: "note-limit-", Namespace: namespace},
				EventTime:           metav1.NowMicro(),
				ReportingController: "bosun.dev/note-limit-test",
				ReportingInstance:   "note-limit-test",
				Action:              eventActionConverging,
				Reason:              eventReasonReconcileFailed,
				Type:                corev1.EventTypeWarning,
				Regarding: corev1.ObjectReference{
					Kind: "Namespace", Name: namespace, Namespace: namespace, APIVersion: "v1",
				},
				Note: tc.note,
			}

			err := c.Create(ctx, event)

			if tc.wantStored {
				if err != nil {
					t.Fatalf("create an Event with a %d-byte note: %v", len(tc.note), err)
				}
				var stored eventsv1.Event
				key := types.NamespacedName{Namespace: namespace, Name: event.Name}
				if err := c.Get(ctx, key, &stored); err != nil {
					t.Fatalf("read back the Event the API server accepted: %v", err)
				}
				if stored.Note != tc.note {
					t.Errorf("stored note is %d bytes, want the %d it was created with",
						len(stored.Note), len(tc.note))
				}
				return
			}
			if err == nil {
				t.Fatalf("the API server accepted a %d-byte note; the truncation this suite "+
					"pins would be unnecessary", len(tc.note))
			}
			if !apierrors.IsInvalid(err) {
				t.Fatalf("create failed with %v, want an Invalid error naming the note's length", err)
			}
			// Named explicitly, because an Invalid error for some unrelated field
			// would otherwise let this case pass without the limit being involved
			// at all.
			if !strings.Contains(err.Error(), "message") {
				t.Errorf("create was rejected for %v, want a rejection naming the message field", err)
			}
		})
	}
}
