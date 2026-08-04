// These tests exercise the PaymentStack reconciler against the same real
// kube-apiserver the ManagedApp tests use, and they share that package's single
// TestMain: the control plane, the uncached client, newNamespace and the
// write-counting wrapper all come from managedapp_envtest_test.go. ADR-0007's
// rule is one control plane per envtest *package*, and this is the same package.
//
// What is different here is what the environment can and cannot do. No
// CloudNativePG operator and no Redpanda operator run against this API server —
// only their vendored CRDs are installed, so the two third-party children are
// permanently statusless unless a test writes their status itself. That is not a
// gap in the fixture but the shape of the milestone: the stack's aggregate Ready
// has to be honest about a child nothing is reporting on, and the only way to see
// the other half of that claim is to fabricate the Ready conditions by hand.
package controller_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
	"github.com/dz3ka/bosun/internal/controller"
)

// Restated as literals for the same reason the ManagedApp suite restates its
// own: these strings are what reach the cluster and what an operator reads back
// out of it, and a test that referenced the controller's unexported constants
// would keep passing if the values changed underneath them.
const (
	paymentStackFinalizer        = "platform.bosun.dev/paymentstack-teardown"
	conditionReasonChildNotReady = "ChildNotReady"
)

// The suffix every child's name is composed from, spelled out here rather than
// derived: the naming rule is the contract teardown and every operator's
// `kubectl get` depend on, so the tests state the names they expect in full.
const databaseChildSuffix = "db"

// sampleStackSpec is the stack every test below starts from: two apps, the one
// database, and two topics — five children in all.
//
// Two of each rather than one is deliberate. The aggregate condition names the
// *first* child that is not ready in spec order, and a spec with one app and one
// topic cannot tell "first in declaration order" apart from "the only one there
// is", nor from a map iteration that happened to come out that way.
func sampleStackSpec() platformv1alpha1.PaymentStackSpec {
	return platformv1alpha1.PaymentStackSpec{
		Apps: []platformv1alpha1.PaymentStackApp{
			{Name: "api", Image: "nginx:1.27", Replicas: int32Ptr(2), Port: int32Ptr(9090)},
			{Name: "worker", Image: "nginx:1.27"},
		},
		Database: platformv1alpha1.PaymentStackDatabase{Instances: int32Ptr(2)},
		Messaging: platformv1alpha1.PaymentStackMessaging{
			ClusterRef: "payments",
			Topics: []platformv1alpha1.PaymentStackTopic{
				{Name: "payments.authorised", Partitions: int32Ptr(1)},
				{Name: "payments.settled"},
			},
		},
	}
}

// childNames lists every object a sampleStackSpec stack owns, in spec order.
func childNames(stack *platformv1alpha1.PaymentStack) []string {
	names := make([]string, 0, len(stack.Spec.Apps)+1+len(stack.Spec.Messaging.Topics))
	for _, app := range stack.Spec.Apps {
		names = append(names, stack.Name+"--"+app.Name)
	}
	names = append(names, stack.Name+"--"+databaseChildSuffix)
	for _, topic := range stack.Spec.Messaging.Topics {
		names = append(names, stack.Name+"--"+topic.Name)
	}
	return names
}

// newPaymentStackReconciler mirrors newReconciler: the reconciler under test, a
// recorder whose events can be read back synchronously, and a count of the
// writes each pass issued.
func newPaymentStackReconciler(t *testing.T) (*controller.PaymentStackReconciler, *events.FakeRecorder, *writeCounts) {
	t.Helper()

	counts := new(writeCounts)
	recorder := events.NewFakeRecorder(32)
	reconciler := &controller.PaymentStackReconciler{
		Client:   writeCountingClient{Client: envtestClient(t), counts: counts},
		Recorder: recorder,
	}
	return reconciler, recorder, counts
}

// createStack stores a PaymentStack and returns what the API server made of it,
// which is where the CRD's six defaults become visible — every builder
// dereferences those pointers without a nil check, so a fixture that skipped the
// round trip would be testing a stack this controller can never receive.
func createStack(
	ctx context.Context,
	t *testing.T,
	namespace, name string,
	spec platformv1alpha1.PaymentStackSpec,
) *platformv1alpha1.PaymentStack {
	t.Helper()

	stack := &platformv1alpha1.PaymentStack{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       spec,
	}
	if name == "" {
		stack.GenerateName = "bosun-test-"
	}
	if err := envtestClient(t).Create(ctx, stack); err != nil {
		t.Fatalf("create PaymentStack: %v", err)
	}
	return stack
}

func getStack(ctx context.Context, t *testing.T, namespace, name string) *platformv1alpha1.PaymentStack {
	t.Helper()

	var stack platformv1alpha1.PaymentStack
	if err := envtestClient(t).Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &stack); err != nil {
		t.Fatalf("get PaymentStack %s/%s: %v", namespace, name, err)
	}
	return &stack
}

// reconcileStackOnce drives a single pass, and fails the test if the reconciler
// ever asks for a timed requeue. It is a near-copy of reconcileOnce rather than
// a generalisation of it: the two take different reconciler types, and the seam
// that would unify them is an interface written for the tests alone.
func reconcileStackOnce(
	ctx context.Context,
	t *testing.T,
	r *controller.PaymentStackReconciler,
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

// stackCondition reads one condition off the stored PaymentStack.
func stackCondition(ctx context.Context, t *testing.T, namespace, name, conditionType string) *metav1.Condition {
	t.Helper()

	stack := getStack(ctx, t, namespace, name)
	condition := meta.FindStatusCondition(stack.Status.Conditions, conditionType)
	if condition == nil {
		t.Fatalf("PaymentStack %s/%s has no %s condition, want one", namespace, name, conditionType)
	}
	return condition
}

// markManagedAppReady writes the Ready condition a running ManagedApp controller
// would write. envtest starts no controllers at all, so every child's status in
// these tests is fabricated.
func markManagedAppReady(ctx context.Context, t *testing.T, namespace, name string) {
	t.Helper()

	app := getApp(ctx, t, namespace, name)
	meta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
		Type:    platformv1alpha1.ConditionReady,
		Status:  metav1.ConditionTrue,
		Reason:  "TestFabricated",
		Message: "fabricated by the test: envtest runs no ManagedApp controller",
	})
	if err := envtestClient(t).Status().Update(ctx, app); err != nil {
		t.Fatalf("write the Ready condition on ManagedApp %s/%s: %v", namespace, name, err)
	}
}

// markThirdPartyObjectReady is markManagedAppReady for the two kinds bosun has
// no Go type for. lastTransitionTime is spelled out because the vendored CRDs
// require it alongside message, reason, status and type — this is the standard
// metav1.Condition schema, and the API server enforces it.
func markThirdPartyObjectReady(
	ctx context.Context,
	t *testing.T,
	c client.Client,
	gvk schema.GroupVersionKind,
	namespace, name string,
) {
	t.Helper()

	obj := getThirdPartyObject(ctx, t, c, gvk, namespace, name)
	conditions := []any{map[string]any{
		"type":               platformv1alpha1.ConditionReady,
		"status":             string(metav1.ConditionTrue),
		"reason":             "TestFabricated",
		"message":            fmt.Sprintf("fabricated by the test: envtest runs no %s operator", gvk.Kind),
		"lastTransitionTime": metav1.Now().UTC().Format(time.RFC3339),
	}}
	if err := unstructured.SetNestedSlice(obj.Object, conditions, "status", "conditions"); err != nil {
		t.Fatalf("set status.conditions on %s %s/%s: %v", gvk.Kind, namespace, name, err)
	}
	if err := c.Status().Update(ctx, obj); err != nil {
		t.Fatalf("write the Ready condition on %s %s/%s: %v", gvk.Kind, namespace, name, err)
	}
}

// markEveryChildReady fabricates the Ready condition on all five children of a
// sampleStackSpec stack.
func markEveryChildReady(ctx context.Context, t *testing.T, c client.Client, stack *platformv1alpha1.PaymentStack) {
	t.Helper()

	for _, app := range stack.Spec.Apps {
		markManagedAppReady(ctx, t, stack.Namespace, stack.Name+"--"+app.Name)
	}
	markThirdPartyObjectReady(ctx, t, c, cnpgClusterGVK, stack.Namespace, stack.Name+"--"+databaseChildSuffix)
	for _, topic := range stack.Spec.Messaging.Topics {
		markThirdPartyObjectReady(ctx, t, c, redpandaTopicGVK, stack.Namespace, stack.Name+"--"+topic.Name)
	}
}

// assertControllerOwnedByStack is assertControllerOwnedBy for a PaymentStack
// owner. Controller and BlockOwnerDeletion are checked, not just presence: the
// first is what makes this stack the one reconciler of the child, and the second
// is what makes deleting the stack wait for the child rather than orphan it.
func assertControllerOwnedByStack(
	t *testing.T,
	refs []metav1.OwnerReference,
	stack *platformv1alpha1.PaymentStack,
	what string,
) {
	t.Helper()

	if len(refs) != 1 {
		t.Fatalf("%s owner reference count = %d, want 1", what, len(refs))
	}
	ref := refs[0]

	if want := platformv1alpha1.SchemeGroupVersion.String(); ref.APIVersion != want {
		t.Errorf("%s owner APIVersion = %q, want %q", what, ref.APIVersion, want)
	}
	if ref.Kind != "PaymentStack" {
		t.Errorf("%s owner Kind = %q, want %q", what, ref.Kind, "PaymentStack")
	}
	if ref.Name != stack.Name {
		t.Errorf("%s owner Name = %q, want %q", what, ref.Name, stack.Name)
	}
	if ref.UID != stack.UID {
		t.Errorf("%s owner UID = %q, want %q", what, ref.UID, stack.UID)
	}
	if ref.Controller == nil || !*ref.Controller {
		t.Errorf("%s owner Controller = %v, want true", what, ref.Controller)
	}
	if ref.BlockOwnerDeletion == nil || !*ref.BlockOwnerDeletion {
		t.Errorf("%s owner BlockOwnerDeletion = %v, want true", what, ref.BlockOwnerDeletion)
	}
}

func TestPaymentStackReconcileCreatesEveryChild(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	t.Run("one ManagedApp per spec.apps entry, named for the stack and the app", func(t *testing.T) {
		api := getApp(ctx, t, namespace, stack.Name+"--api")
		if api.Spec.Image != "nginx:1.27" {
			t.Errorf("ManagedApp image = %q, want %q", api.Spec.Image, "nginx:1.27")
		}
		if got := int32Value(t, api.Spec.Replicas, "ManagedApp replicas"); got != 2 {
			t.Errorf("ManagedApp replicas = %d, want 2", got)
		}
		if got := int32Value(t, api.Spec.Port, "ManagedApp port"); got != 9090 {
			t.Errorf("ManagedApp port = %d, want 9090", got)
		}
		assertControllerOwnedByStack(t, api.OwnerReferences, stack, "ManagedApp")

		// The second app carries no explicit replicas or port, so it proves the
		// other half of the defaulting: the API server filled the stack's pointers
		// in and the builder passed those values down rather than restating its own.
		worker := getApp(ctx, t, namespace, stack.Name+"--worker")
		if got := int32Value(t, worker.Spec.Replicas, "ManagedApp replicas"); got != 1 {
			t.Errorf("defaulted ManagedApp replicas = %d, want 1", got)
		}
		if got := int32Value(t, worker.Spec.Port, "ManagedApp port"); got != 8080 {
			t.Errorf("defaulted ManagedApp port = %d, want 8080", got)
		}
	})

	t.Run("one CloudNativePG Cluster, sized as the stack asked", func(t *testing.T) {
		cluster := getThirdPartyObject(ctx, t, c, cnpgClusterGVK, namespace, stack.Name+"--"+databaseChildSuffix)

		instances, found, err := unstructured.NestedInt64(cluster.Object, "spec", "instances")
		if err != nil || !found {
			t.Fatalf("read spec.instances: found=%v err=%v", found, err)
		}
		if instances != 2 {
			t.Errorf("spec.instances = %d, want 2", instances)
		}
		size, found, err := unstructured.NestedString(cluster.Object, "spec", "storage", "size")
		if err != nil || !found {
			t.Fatalf("read spec.storage.size: found=%v err=%v", found, err)
		}
		if size != "1Gi" {
			t.Errorf("spec.storage.size = %q, want %q (the CRD's default)", size, "1Gi")
		}
		assertControllerOwnedByStack(t, cluster.GetOwnerReferences(), stack, "Cluster")
	})

	t.Run("one Redpanda Topic per spec.messaging.topics entry", func(t *testing.T) {
		topic := getThirdPartyObject(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--payments.authorised")

		clusterRef, found, err := unstructured.NestedString(topic.Object, "spec", "cluster", "clusterRef", "name")
		if err != nil || !found {
			t.Fatalf("read spec.cluster.clusterRef.name: found=%v err=%v", found, err)
		}
		if clusterRef != "payments" {
			t.Errorf("spec.cluster.clusterRef.name = %q, want %q", clusterRef, "payments")
		}
		// The object's name carries the stack prefix, so the broker-side name has
		// to be restated or the topic would be created under the wrong name.
		broker, found, err := unstructured.NestedString(topic.Object, "spec", "overwriteTopicName")
		if err != nil || !found {
			t.Fatalf("read spec.overwriteTopicName: found=%v err=%v", found, err)
		}
		if broker != "payments.authorised" {
			t.Errorf("spec.overwriteTopicName = %q, want %q", broker, "payments.authorised")
		}
		assertControllerOwnedByStack(t, topic.GetOwnerReferences(), stack, "Topic")

		second := getThirdPartyObject(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--payments.settled")
		partitions, found, err := unstructured.NestedInt64(second.Object, "spec", "partitions")
		if err != nil || !found {
			t.Fatalf("read spec.partitions: found=%v err=%v", found, err)
		}
		if partitions != 1 {
			t.Errorf("defaulted spec.partitions = %d, want 1", partitions)
		}
	})

	t.Run("the finalizer is stored in the same pass", func(t *testing.T) {
		stored := getStack(ctx, t, namespace, stack.Name)
		if len(stored.Finalizers) != 1 || stored.Finalizers[0] != paymentStackFinalizer {
			t.Errorf("finalizers = %v, want [%s]", stored.Finalizers, paymentStackFinalizer)
		}
	})
}

// Idempotence is the property that keeps a level-triggered controller from
// feeding itself, and it is the one this milestone puts most at risk: five
// children are applied on every pass, three of them through a schema this module
// does not compile against. A field spelled with the wrong type — an int32 where
// the CRD wants an int64, a quantity written in a non-canonical form — round
// trips through the API server as a *different* value, so every pass writes and
// every write wakes a watch. The compiler cannot see it; a moved resourceVersion
// can.
func TestPaymentStackReconcileIsIdempotent(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}

	// The first pass is the control: an assertion that the second pass mutates
	// nothing proves nothing unless the same counters saw the first pass mutate
	// something.
	if counts.applies != 5 {
		t.Fatalf("applies on the first Reconcile = %d, want 5 (two ManagedApps, one Cluster, two Topics)", counts.applies)
	}
	if counts.mutations != 2 {
		t.Fatalf("mutations on the first Reconcile = %d, want 2 (the finalizer add and the status update)", counts.mutations)
	}

	before := make(map[string]string, 5)
	for _, name := range childNames(stack) {
		before[name] = childResourceVersion(ctx, t, c, namespace, name)
	}
	stackVersion := getStack(ctx, t, namespace, stack.Name).ResourceVersion
	recordedReasons(t, recorder)
	*counts = writeCounts{}

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	if counts.applies != 5 {
		t.Errorf("applies on an unchanged Reconcile = %d, want 5 (every child, unconditionally)", counts.applies)
	}
	if counts.mutations != 0 {
		t.Errorf("Create/Update/Patch/status writes on an unchanged Reconcile = %d, want 0 "+
			"(the finalizer's ContainsFinalizer guard and the status change gate are what make this hold)",
			counts.mutations)
	}
	for _, name := range childNames(stack) {
		if got := childResourceVersion(ctx, t, c, namespace, name); got != before[name] {
			t.Errorf("child %s resourceVersion = %q, want %q (a converged apply is a server-side no-op)",
				name, got, before[name])
		}
	}
	if got := getStack(ctx, t, namespace, stack.Name).ResourceVersion; got != stackVersion {
		t.Errorf("PaymentStack resourceVersion = %q, want %q (no status write when nothing changed)", got, stackVersion)
	}
	if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
		t.Errorf("events on an unchanged reconcile = %v, want none", reasons)
	}
}

// childResourceVersion reads a child's resourceVersion without the caller having
// to say which kind it is. Unstructured for all three, including the ManagedApp:
// the assertion is about one metadata field, and a typed read would need a
// per-kind branch to state the same thing three times.
func childResourceVersion(ctx context.Context, t *testing.T, c client.Client, namespace, name string) string {
	t.Helper()

	for _, gvk := range []schema.GroupVersionKind{
		platformv1alpha1.SchemeGroupVersion.WithKind("ManagedApp"),
		cnpgClusterGVK,
		redpandaTopicGVK,
	} {
		child := &unstructured.Unstructured{}
		child.SetGroupVersionKind(gvk)
		if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, child); err == nil {
			return child.GetResourceVersion()
		}
	}
	t.Fatalf("no ManagedApp, Cluster or Topic named %s/%s", namespace, name)
	return ""
}

// The regression that a single-dash child name shipped. Two stacks in one
// namespace, both legal before and after the fix: "payments" declaring app
// "eu-api" and "payments-eu" declaring app "api" each derived "payments-eu-api",
// so the second stack applied over the first stack's child rather than beside it.
// Nothing surfaced the overlap — both stacks are applied by one field manager
// with ForceOwnership, so the apply took the controller owner reference and the
// spec instead of returning a conflict, and both stacks went on reporting Ready
// over an object only one of them still owned. The delayed half is worse than the
// flip: whichever stack was torn down first deleted the workload the other one
// declared.
//
// Everything here is asserted namespace-wide rather than per stack, because the
// bug's signature is a *missing* object: a test that only read back each stack's
// own children by name would have found one object under both names and passed.
func TestTwoStacksWithOverlappingNamesOwnDistinctChildren(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newPaymentStackReconciler(t)

	// One app and one topic each, so the namespace-wide counts below are the
	// property under test and not arithmetic over sampleStackSpec's five children.
	// The images, replica counts and partition counts differ so that a child whose
	// spec was overwritten by the other stack cannot pass by carrying equal values.
	firstSpec := sampleStackSpec()
	firstSpec.Apps = []platformv1alpha1.PaymentStackApp{
		{Name: "eu-api", Image: "nginx:1.27", Replicas: int32Ptr(2), Port: int32Ptr(9090)},
	}
	firstSpec.Messaging.Topics = []platformv1alpha1.PaymentStackTopic{
		{Name: "eu-orders", Partitions: int32Ptr(3)},
	}

	secondSpec := sampleStackSpec()
	secondSpec.Apps = []platformv1alpha1.PaymentStackApp{
		{Name: "api", Image: "nginx:1.28", Replicas: int32Ptr(5), Port: int32Ptr(8081)},
	}
	secondSpec.Messaging.Topics = []platformv1alpha1.PaymentStackTopic{
		{Name: "orders", Partitions: int32Ptr(1)},
	}

	first := createStack(ctx, t, namespace, "payments", firstSpec)
	second := createStack(ctx, t, namespace, "payments-eu", secondSpec)
	for _, stack := range []*platformv1alpha1.PaymentStack{first, second} {
		if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
			t.Fatalf("Reconcile %s: %v", stack.Name, err)
		}
	}

	// Named as literals, like every other child name in this file: deriving them
	// from the controller's own naming function is exactly the check that would
	// keep passing if the function changed underneath it.
	const (
		firstApp    = "payments--eu-api"
		firstTopic  = "payments--eu-orders"
		secondApp   = "payments-eu--api"
		secondTopic = "payments-eu--orders"
	)

	t.Run("each stack has its own ManagedApp", func(t *testing.T) {
		var apps platformv1alpha1.ManagedAppList
		if err := c.List(ctx, &apps, client.InNamespace(namespace)); err != nil {
			t.Fatalf("list ManagedApps in %s: %v", namespace, err)
		}
		if len(apps.Items) != 2 {
			t.Fatalf("ManagedApps = %d, want 2 (%q for stack %q and %q for stack %q; "+
				"one object means the two stacks derived the same child name)",
				len(apps.Items), firstApp, first.Name, secondApp, second.Name)
		}

		tests := []struct {
			stack    *platformv1alpha1.PaymentStack
			name     string
			image    string
			replicas int32
		}{
			{stack: first, name: firstApp, image: "nginx:1.27", replicas: 2},
			{stack: second, name: secondApp, image: "nginx:1.28", replicas: 5},
		}
		for _, tc := range tests {
			app := getApp(ctx, t, namespace, tc.name)
			assertControllerOwnedByStack(t, app.OwnerReferences, tc.stack, "ManagedApp "+tc.name)

			if app.Spec.Image != tc.image {
				t.Errorf("ManagedApp %s image = %q, want %q (the other stack's apply overwrote the spec)",
					tc.name, app.Spec.Image, tc.image)
			}
			if got := int32Value(t, app.Spec.Replicas, "ManagedApp replicas"); got != tc.replicas {
				t.Errorf("ManagedApp %s replicas = %d, want %d", tc.name, got, tc.replicas)
			}
		}
	})

	t.Run("each stack has its own Topic", func(t *testing.T) {
		tests := []struct {
			stack      *platformv1alpha1.PaymentStack
			name       string
			broker     string
			partitions int64
		}{
			{stack: first, name: firstTopic, broker: "eu-orders", partitions: 3},
			{stack: second, name: secondTopic, broker: "orders", partitions: 1},
		}
		for _, tc := range tests {
			topic := getThirdPartyObject(ctx, t, c, redpandaTopicGVK, namespace, tc.name)
			assertControllerOwnedByStack(t, topic.GetOwnerReferences(), tc.stack, "Topic "+tc.name)

			broker, found, err := unstructured.NestedString(topic.Object, "spec", "overwriteTopicName")
			if err != nil || !found {
				t.Fatalf("read spec.overwriteTopicName on %s: found=%v err=%v", tc.name, found, err)
			}
			if broker != tc.broker {
				t.Errorf("Topic %s spec.overwriteTopicName = %q, want %q", tc.name, broker, tc.broker)
			}
			partitions, found, err := unstructured.NestedInt64(topic.Object, "spec", "partitions")
			if err != nil || !found {
				t.Fatalf("read spec.partitions on %s: found=%v err=%v", tc.name, found, err)
			}
			if partitions != tc.partitions {
				t.Errorf("Topic %s spec.partitions = %d, want %d (the other stack's apply overwrote the spec)",
					tc.name, partitions, tc.partitions)
			}
		}
	})

	// The steady state, which is where the damage actually accumulated: a stack is
	// reconciled on every watch event, and each of those passes used to rewrite the
	// other stack's children. A moved resourceVersion is the observable form of it.
	t.Run("reconciling one stack does not touch the other's children", func(t *testing.T) {
		otherChildren := []string{secondApp, "payments-eu--db", secondTopic}

		before := make(map[string]string, len(otherChildren))
		for _, name := range otherChildren {
			before[name] = childResourceVersion(ctx, t, c, namespace, name)
		}

		if err := reconcileStackOnce(ctx, t, reconciler, namespace, first.Name); err != nil {
			t.Fatalf("Reconcile %s: %v", first.Name, err)
		}

		for _, name := range otherChildren {
			if got := childResourceVersion(ctx, t, c, namespace, name); got != before[name] {
				t.Errorf("child %s resourceVersion = %q, want %q (a pass over stack %q must not write stack %q's children)",
					name, got, before[name], first.Name, second.Name)
			}
		}
	})
}

// A stack whose children exist but report nothing is not ready, and the whole
// point of saying so is naming what to go and look at. The offender must be the
// *first* child in spec order — apps in declaration order, then the database,
// then the topics — because ranging the observation map instead would pick one at
// random on every pass, flapping the message between reconciles that saw exactly
// the same cluster.
func TestPaymentStackIsNotReadyWhileAChildReportsNothing(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	t.Run("Ready is False and names the first app", func(t *testing.T) {
		ready := stackCondition(ctx, t, namespace, stack.Name, platformv1alpha1.ConditionReady)

		if ready.Status != metav1.ConditionFalse {
			t.Errorf("Ready = %q, want %q", ready.Status, metav1.ConditionFalse)
		}
		if ready.Reason != conditionReasonChildNotReady {
			t.Errorf("Ready reason = %q, want %q", ready.Reason, conditionReasonChildNotReady)
		}
		want := fmt.Sprintf("ManagedApp %s--api reports no Ready condition", stack.Name)
		if ready.Message != want {
			t.Errorf("Ready message = %q, want %q", ready.Message, want)
		}
		if ready.ObservedGeneration != stack.Generation {
			t.Errorf("Ready observedGeneration = %d, want %d", ready.ObservedGeneration, stack.Generation)
		}
	})

	// Two-state, like ManagedApp's. A child with no Ready condition is not ready;
	// there is deliberately no Unknown for "we have not heard yet", because the two
	// third-party children never will be heard from under this milestone's
	// acceptance and a permanent Unknown reports nothing an operator can act on.
	t.Run("Ready is never Unknown", func(t *testing.T) {
		ready := stackCondition(ctx, t, namespace, stack.Name, platformv1alpha1.ConditionReady)
		if ready.Status == metav1.ConditionUnknown {
			t.Errorf("Ready = %q, want True or False and never Unknown", ready.Status)
		}
	})

	t.Run("Progressing is True and no Available event is announced", func(t *testing.T) {
		progressing := stackCondition(ctx, t, namespace, stack.Name, platformv1alpha1.ConditionProgressing)
		if progressing.Status != metav1.ConditionTrue {
			t.Errorf("Progressing = %q, want %q", progressing.Status, metav1.ConditionTrue)
		}

		reasons := recordedReasons(t, recorder)
		if containsReason(reasons, corev1.EventTypeNormal+" "+eventReasonAvailable) {
			t.Errorf("events = %v, want no %s event while a child reports nothing", reasons, eventReasonAvailable)
		}
	})

	// The last child in spec order is the one an "any child" check would miss, and
	// the one a map range would name only sometimes.
	t.Run("the last topic is named once everything before it is ready", func(t *testing.T) {
		for _, app := range stack.Spec.Apps {
			markManagedAppReady(ctx, t, namespace, stack.Name+"--"+app.Name)
		}
		markThirdPartyObjectReady(ctx, t, c, cnpgClusterGVK, namespace, stack.Name+"--"+databaseChildSuffix)
		markThirdPartyObjectReady(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--payments.authorised")

		if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}

		ready := stackCondition(ctx, t, namespace, stack.Name, platformv1alpha1.ConditionReady)
		want := fmt.Sprintf("Topic %s--payments.settled reports no Ready condition", stack.Name)
		if ready.Message != want {
			t.Errorf("Ready message = %q, want %q", ready.Message, want)
		}
	})
}

func TestPaymentStackIsReadyWhenEveryChildIsReady(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	recordedReasons(t, recorder)

	markEveryChildReady(ctx, t, c, stack)
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	ready := stackCondition(ctx, t, namespace, stack.Name, platformv1alpha1.ConditionReady)
	if ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %q (%s), want %q", ready.Status, ready.Message, metav1.ConditionTrue)
	}
	if ready.Reason != conditionReasonAvailable {
		t.Errorf("Ready reason = %q, want %q", ready.Reason, conditionReasonAvailable)
	}
	if want := "all 5 children are ready"; ready.Message != want {
		t.Errorf("Ready message = %q, want %q", ready.Message, want)
	}

	progressing := stackCondition(ctx, t, namespace, stack.Name, platformv1alpha1.ConditionProgressing)
	if progressing.Status != metav1.ConditionFalse {
		t.Errorf("Progressing = %q, want %q", progressing.Status, metav1.ConditionFalse)
	}

	// Announced only on the transition, and only after the API server stored it:
	// an Available event a reader cannot go and verify is a claim about a status
	// that may never have been written.
	reasons := recordedReasons(t, recorder)
	if !containsReason(reasons, corev1.EventTypeNormal+" "+eventReasonAvailable) {
		t.Errorf("events = %v, want an %s event on the transition to Ready", reasons, eventReasonAvailable)
	}

	// A third pass observes the same ready children and must announce nothing:
	// the event is bounded by the transition, not by the workqueue.
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("third Reconcile: %v", err)
	}
	if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
		t.Errorf("events on a pass that changed nothing = %v, want none", reasons)
	}
}

// The case that separates apply from create. Every child is applied on every
// pass, so an edited spec has to reach an object that already exists — and the
// child has to be the same object afterwards, not a replacement, or the data a
// Topic or a Cluster holds would go with it.
func TestPaymentStackConvergesAnEditedTopicPartitionCount(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}

	topicName := stack.Name + "--payments.authorised"
	created := getThirdPartyObject(ctx, t, c, redpandaTopicGVK, namespace, topicName)
	if partitions, _, _ := unstructured.NestedInt64(created.Object, "spec", "partitions"); partitions != 1 {
		t.Fatalf("spec.partitions before the edit = %d, want 1", partitions)
	}

	edited := getStack(ctx, t, namespace, stack.Name)
	edited.Spec.Messaging.Topics[0].Partitions = int32Ptr(3)
	if err := c.Update(ctx, edited); err != nil {
		t.Fatalf("edit the stack's topic partitions: %v", err)
	}

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	converged := getThirdPartyObject(ctx, t, c, redpandaTopicGVK, namespace, topicName)
	partitions, found, err := unstructured.NestedInt64(converged.Object, "spec", "partitions")
	if err != nil || !found {
		t.Fatalf("read spec.partitions: found=%v err=%v", found, err)
	}
	if partitions != 3 {
		t.Errorf("spec.partitions = %d, want 3", partitions)
	}
	// The UID is what says this is the same object. A reconciler that deleted and
	// recreated the Topic would satisfy the assertion above and lose every message
	// in it.
	if converged.GetUID() != created.GetUID() {
		t.Errorf("Topic UID = %q, want %q (the edit must be an apply to the existing object, not a replacement)",
			converged.GetUID(), created.GetUID())
	}

	// observedGeneration follows the spec that was acted on, so a reader never
	// attributes the conditions above to the generation before the edit.
	stored := getStack(ctx, t, namespace, stack.Name)
	if stored.Status.ObservedGeneration != stored.Generation {
		t.Errorf("status.observedGeneration = %d, want %d",
			stored.Status.ObservedGeneration, stored.Generation)
	}
}

// dropStackApp removes one app from a stored stack's spec and returns the shrunken
// stack. It is the whole input to the converge loop's add-only failure: a stack
// that stops declaring an app used to leave that app's ManagedApp — and therefore
// its Deployment, its Service and its pods — running, while the stack went on
// reporting Ready=True over the children it still declared.
func dropStackApp(ctx context.Context, t *testing.T, namespace, name, app string) *platformv1alpha1.PaymentStack {
	t.Helper()

	stack := getStack(ctx, t, namespace, name)
	kept := make([]platformv1alpha1.PaymentStackApp, 0, len(stack.Spec.Apps))
	for _, candidate := range stack.Spec.Apps {
		if candidate.Name != app {
			kept = append(kept, candidate)
		}
	}
	if len(kept) == len(stack.Spec.Apps) {
		t.Fatalf("PaymentStack %s/%s declares no app named %q to drop", namespace, name, app)
	}

	stack.Spec.Apps = kept
	if err := envtestClient(t).Update(ctx, stack); err != nil {
		t.Fatalf("shrink the spec of PaymentStack %s/%s: %v", namespace, name, err)
	}
	return stack
}

// A spec that shrinks has to take the child it dropped with it. Nothing else
// will: owner-reference garbage collection cascades from a *deleted owner*, and
// the owner here is alive and healthy, so an unrequested workload would go on
// serving for as long as the stack existed — under a stack still reporting
// Ready=True, because a converge loop that only ever applies what the spec names
// never asks what else is out there.
//
// The survivors' resourceVersions are the other half of the claim. Reaping is a
// delete of everything the spec no longer names, and the cheap wrong way to
// implement it — delete and re-create, or re-apply harder — would satisfy the
// first assertion while churning the four children it was supposed to leave
// alone.
func TestPaymentStackReapsAChildTheSpecNoLongerDeclares(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}
	markEveryChildReady(ctx, t, c, stack)
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("converging Reconcile: %v", err)
	}
	readyBefore := stackCondition(ctx, t, namespace, stack.Name, platformv1alpha1.ConditionReady)
	if readyBefore.Status != metav1.ConditionTrue {
		t.Fatalf("Ready before the shrink = %q (%s), want %q: the shrink has to start from a ready stack",
			readyBefore.Status, readyBefore.Message, metav1.ConditionTrue)
	}

	orphan := stack.Name + "--worker"
	survivors := []string{
		stack.Name + "--api",
		stack.Name + "--" + databaseChildSuffix,
		stack.Name + "--payments.authorised",
		stack.Name + "--payments.settled",
	}
	versionsBefore := make(map[string]string, len(survivors))
	for _, name := range survivors {
		versionsBefore[name] = childResourceVersion(ctx, t, c, namespace, name)
	}
	recordedEventMessages(t, recorder)

	dropStackApp(ctx, t, namespace, stack.Name, "worker")
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("Reconcile after the shrink: %v", err)
	}

	t.Run("the undeclared child is gone", func(t *testing.T) {
		if !appIsGone(ctx, t, namespace, orphan) {
			t.Errorf("ManagedApp %s still exists, want it reaped: the spec no longer declares it", orphan)
		}
	})

	t.Run("the children the spec still declares are untouched", func(t *testing.T) {
		for _, name := range survivors {
			if got := childResourceVersion(ctx, t, c, namespace, name); got != versionsBefore[name] {
				t.Errorf("child %s resourceVersion = %q, want %q: the reap must not churn what it keeps",
					name, got, versionsBefore[name])
			}
		}
	})

	t.Run("the stack is ready over the children it now declares", func(t *testing.T) {
		ready := stackCondition(ctx, t, namespace, stack.Name, platformv1alpha1.ConditionReady)
		if ready.Status != metav1.ConditionTrue {
			t.Errorf("Ready = %q (%s), want %q", ready.Status, ready.Message, metav1.ConditionTrue)
		}
		if want := "all 4 children are ready"; ready.Message != want {
			t.Errorf("Ready message = %q, want %q", ready.Message, want)
		}
	})

	t.Run("the reap is narrated once, as a reap", func(t *testing.T) {
		messages := recordedEventMessages(t, recorder)
		want := fmt.Sprintf("Deleted orphaned ManagedApp %s", orphan)
		found := 0
		for _, message := range messages {
			if strings.Contains(message, want) {
				found++
			}
		}
		if found != 1 {
			t.Errorf("recorded events = %v, want exactly one containing %q", messages, want)
		}
	})
}

// rejectingManagedAppDelete refuses to delete a child ManagedApp the way an
// admission webhook or a stuck policy does.
//
// It cannot be rejectingTopicDelete: that one predicates on
// *unstructured.Unstructured and the Topic GVK, so it would fall straight through
// to the real client here and the reap would succeed — the test would pass while
// proving nothing. The typed predicate is the point, because the reaped child is
// the one kind bosun has a Go type for.
type rejectingManagedAppDelete struct {
	client.Client
}

func (c rejectingManagedAppDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if child, ok := obj.(*platformv1alpha1.ManagedApp); ok {
		return apierrors.NewForbidden(
			schema.GroupResource{Group: platformv1alpha1.SchemeGroupVersion.Group, Resource: "managedapps"},
			child.GetName(),
			fmt.Errorf("denied by policy"))
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// An orphan bosun cannot remove is a workload still serving that nothing asked
// for, so the stack must not report Ready over the children it does still have.
// This is the case that catches the reap being written as `_ = r.Delete(…)`, or
// its error being joined into a slice the reconcile never returns: either one
// leaves the suite green and the lie in place.
func TestPaymentStackIsNotReadyWhenAnOrphanCannotBeDeleted(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, _, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}
	markEveryChildReady(ctx, t, c, stack)
	dropStackApp(ctx, t, namespace, stack.Name, "worker")

	// Installed only now, so the pass above stored the finalizer and created the
	// children through an unobstructed client.
	reconciler.Client = rejectingManagedAppDelete{Client: reconciler.Client}

	err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name)
	if err == nil {
		t.Fatal("Reconcile error = nil, want the refused reap surfaced for backoff")
	}
	// Forbidden specifically: the error has to reach the caller with its API status
	// intact, or a reader cannot tell a policy rejection from a vanished object.
	if !apierrors.IsForbidden(err) {
		t.Errorf("Reconcile error = %v, want a Forbidden from the refused delete", err)
	}

	if appIsGone(ctx, t, namespace, stack.Name+"--worker") {
		t.Errorf("ManagedApp %s--worker is gone, want the refusal to have stopped the delete", stack.Name)
	}

	ready := stackCondition(ctx, t, namespace, stack.Name, platformv1alpha1.ConditionReady)
	if ready.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %q (%s), want %q while an orphan is still running",
			ready.Status, ready.Message, metav1.ConditionFalse)
	}
	if ready.Reason != conditionReasonReconcileFailed {
		t.Errorf("Ready reason = %q, want %q", ready.Reason, conditionReasonReconcileFailed)
	}
}

// The reap's own bound on narration (ADR-0017). An orphan always carries the
// ManagedApp controller's finalizer, so it stays listed for as long as its own
// teardown takes: a delete issued on every pass would emit a Deleted event on
// every pass, a stream bounded by the workqueue rather than by the reap. The
// deletionTimestamp the first delete set is what says the request has already been
// made — read off the cluster, not remembered.
func TestPaymentStackNarratesAReapedOrphanOnlyOnce(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// No ManagedApp controller runs in this test, so the test's finalizer stands in
	// for bosun's own — the reaped child stays in Terminating and stays listed.
	orphan := stack.Name + "--worker"
	holdManagedApp(ctx, t, namespace, orphan)
	dropStackApp(ctx, t, namespace, stack.Name, "worker")
	recordedEventMessages(t, recorder)

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("reaping Reconcile: %v", err)
	}

	messages := recordedEventMessages(t, recorder)
	if len(messages) != 1 {
		t.Fatalf("recorded events on the reaping pass = %v, want exactly one Deleted for the orphan", messages)
	}
	if want := fmt.Sprintf("Deleted orphaned ManagedApp %s", orphan); !strings.Contains(messages[0], want) {
		t.Errorf("recorded event = %q, want it to report %q", messages[0], want)
	}
	if got := getApp(ctx, t, namespace, orphan); got.DeletionTimestamp.IsZero() {
		t.Fatalf("held ManagedApp %s deletionTimestamp = nil, want it terminating", orphan)
	}

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if messages := recordedEventMessages(t, recorder); len(messages) != 0 {
		t.Errorf("recorded events on a pass whose orphan was already terminating = %v, want none", messages)
	}
}

// testHoldFinalizer keeps a child ManagedApp readable in Terminating for as long
// as a test needs to look at what teardown did and did not do.
//
// It does not fake a slow teardown, it produces one: while the string is on the
// child the API server cannot remove the object, which is exactly the state
// bosun's own managedapp-teardown finalizer creates on a real cluster. So every
// assertion made while it is held is an assertion about a *stable* state rather
// than a race against a window milliseconds wide.
const testHoldFinalizer = "bosun-test.platform.bosun.dev/hold"

// deleteStack is deleteApp's twin, and the Get is load-bearing for the same
// reason: while any finalizer remains the API server marks the object instead of
// removing it, so a stack that vanished on DELETE is the failure this helper
// reports — the finalizer was never stored.
func deleteStack(ctx context.Context, t *testing.T, namespace, name string) *platformv1alpha1.PaymentStack {
	t.Helper()

	stub := &platformv1alpha1.PaymentStack{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	if err := envtestClient(t).Delete(ctx, stub); err != nil {
		t.Fatalf("delete PaymentStack %s/%s: %v", namespace, name, err)
	}

	var terminating platformv1alpha1.PaymentStack
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := envtestClient(t).Get(ctx, key, &terminating); err != nil {
		t.Fatalf("get PaymentStack %s/%s after deleting it: %v (the finalizer should have kept it visible)",
			namespace, name, err)
	}
	return &terminating
}

// stackIsGone reports whether the API server has finished deleting a
// PaymentStack, which is the user-visible statement that bosun released it. Only
// NotFound counts, for appIsGone's reason: any other error is a broken
// environment, and reading it as "gone" would turn every such failure into a
// passing assertion.
func stackIsGone(ctx context.Context, t *testing.T, namespace, name string) bool {
	t.Helper()

	var stack platformv1alpha1.PaymentStack
	err := envtestClient(t).Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &stack)
	if err == nil {
		return false
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("get PaymentStack %s/%s: %v", namespace, name, err)
	}
	return true
}

// thirdPartyObjectIsGone is stackIsGone for the two kinds bosun has no Go type
// for.
func thirdPartyObjectIsGone(
	ctx context.Context,
	t *testing.T,
	c client.Client,
	gvk schema.GroupVersionKind,
	namespace, name string,
) bool {
	t.Helper()

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj)
	if err == nil {
		return false
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("get %s %s/%s: %v", gvk.Kind, namespace, name, err)
	}
	return true
}

// updateManagedApp applies mutate to a child ManagedApp, retrying on conflict.
//
// The retry is not defensive padding: in the manager-backed test below bosun's
// own ManagedApp controller is writing that object's finalizer list at the same
// moment, and a 409 there is the API server doing its job.
func updateManagedApp(
	ctx context.Context,
	t *testing.T,
	namespace, name string,
	mutate func(*platformv1alpha1.ManagedApp),
) {
	t.Helper()

	c := envtestClient(t)
	err := wait.PollUntilContextTimeout(ctx, pollInterval, pollTimeout, true,
		func(ctx context.Context) (bool, error) {
			var app platformv1alpha1.ManagedApp
			if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &app); err != nil {
				return false, err
			}
			mutate(&app)
			if err := c.Update(ctx, &app); err != nil {
				if apierrors.IsConflict(err) {
					return false, nil
				}
				return false, err
			}
			return true, nil
		})
	if err != nil {
		t.Fatalf("update ManagedApp %s/%s: %v", namespace, name, err)
	}
}

func holdManagedApp(ctx context.Context, t *testing.T, namespace, name string) {
	t.Helper()
	updateManagedApp(ctx, t, namespace, name, func(app *platformv1alpha1.ManagedApp) {
		controllerutil.AddFinalizer(app, testHoldFinalizer)
	})
}

func releaseManagedApp(ctx context.Context, t *testing.T, namespace, name string) {
	t.Helper()
	updateManagedApp(ctx, t, namespace, name, func(app *platformv1alpha1.ManagedApp) {
		controllerutil.RemoveFinalizer(app, testHoldFinalizer)
	})
}

// recordedEventMessages drains the fake recorder keeping the whole formatted
// event. It sits beside recordedReasons rather than replacing it: most
// assertions are about which reasons were emitted, and the two teardown cases
// that need the message — the order the children were removed in, and the
// flattening of a joined error — would be asserting on a substring of nothing if
// they used the reason alone.
func recordedEventMessages(t *testing.T, recorder *events.FakeRecorder) []string {
	t.Helper()

	var messages []string
	for {
		select {
		case raw := <-recorder.Events:
			messages = append(messages, raw)
		default:
			return messages
		}
	}
}

// waitUntil polls for an observable condition. Every wait in these tests is
// expressed this way rather than as a sleep: what is being waited for is a
// controller's write reaching the API server, and the only honest bound on that
// is the state itself.
func waitUntil(ctx context.Context, t *testing.T, what string, condition func(context.Context) bool) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, pollInterval, pollTimeout, true,
		func(ctx context.Context) (bool, error) { return condition(ctx), nil })
	if err != nil {
		t.Fatalf("wait until %s: %v", what, err)
	}
}

// Phase one of teardown, and the reason it is a phase at all: the ManagedApps go
// first, and while any of them is still terminating the stack holds its finalizer
// and leaves the database and the topics exactly where they are.
//
// The second pass is the other half of the claim. A pass that finds the same
// child still terminating has nothing to remove and nothing to say — no event, no
// write of any kind — because an event per waiting pass would be a stream bounded
// by the workqueue rather than by the teardown (ADR-0017), and a status write on
// a terminating object races its removal for a reader that will never come
// (ADR-0019).
func TestPaymentStackTeardownHoldsTheFinalizerWhileAManagedAppTerminates(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// No ManagedApp controller runs in this test, so nothing would hold a deleted
	// child open; the test's finalizer stands in for bosun's own.
	holdManagedApp(ctx, t, namespace, stack.Name+"--api")

	deleteStack(ctx, t, namespace, stack.Name)
	recordedReasons(t, recorder)
	*counts = writeCounts{}
	versionBefore := getStack(ctx, t, namespace, stack.Name).ResourceVersion

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("first teardown Reconcile: %v", err)
	}

	t.Run("every child ManagedApp is deleted and announced once", func(t *testing.T) {
		if got := getApp(ctx, t, namespace, stack.Name+"--api"); got.DeletionTimestamp.IsZero() {
			t.Errorf("held ManagedApp %s--api deletionTimestamp = nil, want it terminating", stack.Name)
		}
		if !appIsGone(ctx, t, namespace, stack.Name+"--worker") {
			t.Errorf("ManagedApp %s--worker still exists, want it deleted in the first teardown pass", stack.Name)
		}

		want := corev1.EventTypeNormal + " " + eventReasonDeleted
		reasons := recordedReasons(t, recorder)
		deleted := 0
		for _, reason := range reasons {
			if reason == want {
				deleted++
			}
		}
		if deleted != 2 {
			t.Errorf("recorded events = %v, want exactly two %q, one per child ManagedApp", reasons, want)
		}
	})

	t.Run("the database and the topics are untouched", func(t *testing.T) {
		if thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, stack.Name+"--"+databaseChildSuffix) {
			t.Error("the CNPG Cluster is gone, want it kept until every ManagedApp has finished terminating")
		}
		for _, topic := range stack.Spec.Messaging.Topics {
			if thirdPartyObjectIsGone(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--"+topic.Name) {
				t.Errorf("Topic %s--%s is gone, want phase two to wait for the ManagedApps", stack.Name, topic.Name)
			}
		}
	})

	t.Run("the stack keeps its finalizer and its status is left alone", func(t *testing.T) {
		stored := getStack(ctx, t, namespace, stack.Name)
		if !slices.Contains(stored.Finalizers, paymentStackFinalizer) {
			t.Errorf("PaymentStack finalizers = %v, want them to still contain %q: a child is still terminating",
				stored.Finalizers, paymentStackFinalizer)
		}
		// ADR-0019: no status write and no Terminating condition on a deleting pass.
		if counts.mutations != 0 {
			t.Errorf("Create/Update/Patch/status writes on a terminating pass = %d, want 0", counts.mutations)
		}
		if counts.applies != 0 {
			t.Errorf("applies on a terminating pass = %d, want 0: a terminating stack is never re-applied",
				counts.applies)
		}
		if stored.ResourceVersion != versionBefore {
			t.Errorf("PaymentStack resourceVersion = %q, want %q (a terminating pass writes no status)",
				stored.ResourceVersion, versionBefore)
		}
		if condition := meta.FindStatusCondition(stored.Status.Conditions, "Terminating"); condition != nil {
			t.Errorf("PaymentStack has a Terminating condition (%v), want none: the deletionTimestamp and the "+
				"shrinking child set already say it", condition)
		}
	})

	t.Run("a second pass with the child still terminating is silent", func(t *testing.T) {
		*counts = writeCounts{}
		versionBefore := getStack(ctx, t, namespace, stack.Name).ResourceVersion

		if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
			t.Fatalf("second teardown Reconcile: %v", err)
		}

		if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
			t.Errorf("events on a waiting pass = %v, want none: it removed nothing", reasons)
		}
		if counts.mutations != 0 {
			t.Errorf("writes on a waiting pass = %d, want 0", counts.mutations)
		}
		stored := getStack(ctx, t, namespace, stack.Name)
		if stored.ResourceVersion != versionBefore {
			t.Errorf("PaymentStack resourceVersion = %q, want %q", stored.ResourceVersion, versionBefore)
		}
		if !slices.Contains(stored.Finalizers, paymentStackFinalizer) {
			t.Errorf("PaymentStack finalizers = %v, want them to still contain %q",
				stored.Finalizers, paymentStackFinalizer)
		}
		if thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, stack.Name+"--"+databaseChildSuffix) {
			t.Error("the CNPG Cluster is gone after a waiting pass, want it kept")
		}
	})
}

// staleManagedAppList serves phase one the list a cached client serves one
// revision behind: a child that is already out of etcd is still in it.
//
// Injected rather than raced for. A hand deletion landing between the real List
// and the Delete is a window milliseconds wide, and a test that had to hit it
// would be asserting on a coin flip; what is injected is only the stale *read*,
// so the DELETE that follows is a real one against the real API server and the
// NotFound the branch under test classifies is the API server's own.
type staleManagedAppList struct {
	client.Client
	ghost platformv1alpha1.ManagedApp
}

func (c staleManagedAppList) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if apps, ok := list.(*platformv1alpha1.ManagedAppList); ok {
		apps.Items = append(apps.Items, c.ghost)
	}
	return nil
}

// A child that vanished between the List and the DELETE is not a child this pass
// removed, so it must not be announced as one. NotFound is already success here —
// what classifying it adds is silence: a `Deleted ManagedApp X` event for an
// object bosun never touched sends an operator looking for a removal that
// happened somewhere else, and repeats it on every pass a stale cache serves.
//
// The surviving child is the positive control. An assertion that nothing names
// the vanished one proves nothing unless the same drain shows the event a real
// deletion does emit.
func TestPaymentStackTeardownDoesNotAnnounceAChildThatWasAlreadyGone(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// Read before the deletion, so the stale entry carries the controller owner
	// reference phase one filters on and the zero deletionTimestamp that sends it
	// on to the DELETE.
	ghostName := stack.Name + "--worker"
	ghost := getApp(ctx, t, namespace, ghostName)

	// The ghost only exercises the branch under test if phase one still counts it
	// as owned. Pinned here because a ghost that stops passing that filter is
	// dropped before the DELETE, and the assertions below — one event, none naming
	// the ghost — all still hold, so the test would go green without ever reaching
	// the NotFound it guards.
	if ref := metav1.GetControllerOf(ghost); ref == nil || ref.UID != stack.UID {
		t.Fatalf("ghost %s controller owner reference = %v, want one with the stack's UID %s: "+
			"phase one filters on it, so a ghost without it never reaches the DELETE",
			ghostName, ref, stack.UID)
	}

	deleteChildManagedAppByHand(ctx, t, c, namespace, ghostName)
	if !appIsGone(ctx, t, namespace, ghostName) {
		t.Fatalf("ManagedApp %s survived the hand deletion, want it collected", ghostName)
	}

	// Drained so the events read below are this pass's, and the wrapper installed
	// only now so the pass above created the children through a truthful client.
	deleteStack(ctx, t, namespace, stack.Name)
	recordedEventMessages(t, recorder)
	reconciler.Client = staleManagedAppList{Client: reconciler.Client, ghost: *ghost}

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("teardown Reconcile: %v", err)
	}

	messages := recordedEventMessages(t, recorder)
	survivor := fmt.Sprintf("Deleted ManagedApp %s--api", stack.Name)
	if len(messages) != 1 || !strings.Contains(messages[0], survivor) {
		t.Fatalf("recorded events = %v, want exactly one containing %q: only the child this pass "+
			"actually removed may be announced", messages, survivor)
	}
	for _, message := range messages {
		if strings.Contains(message, ghostName) {
			t.Errorf("recorded event = %q, want no mention of %s: it was already gone when the DELETE was issued",
				message, ghostName)
		}
	}
}

// Phase two, which is one pass and not three: the moment no ManagedApp is left,
// the topics go, then the database, then the finalizer — all before the reconcile
// returns. Nothing gives a Topic or a Cluster a finalizer under this milestone,
// so an accepted DELETE is already out of etcd and there is no second wait to
// stage.
func TestPaymentStackTeardownRemovesTheTopicsAndDatabaseOnceNoManagedAppIsLeft(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	holdManagedApp(ctx, t, namespace, stack.Name+"--api")
	deleteStack(ctx, t, namespace, stack.Name)

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("first teardown Reconcile: %v", err)
	}

	// The held child is what the stack was waiting for. Released, it is collected
	// immediately — nothing else holds it — so the next pass sees phase one done.
	releaseManagedApp(ctx, t, namespace, stack.Name+"--api")
	if !appIsGone(ctx, t, namespace, stack.Name+"--api") {
		t.Fatalf("ManagedApp %s--api survived the release of %q, want it collected", stack.Name, testHoldFinalizer)
	}
	recordedEventMessages(t, recorder)
	*counts = writeCounts{}

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("second teardown Reconcile: %v", err)
	}

	if !thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, stack.Name+"--"+databaseChildSuffix) {
		t.Error("the CNPG Cluster still exists, want it deleted once no ManagedApp is left")
	}
	for _, topic := range stack.Spec.Messaging.Topics {
		if !thirdPartyObjectIsGone(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--"+topic.Name) {
			t.Errorf("Topic %s--%s still exists, want it deleted in the same pass", stack.Name, topic.Name)
		}
	}

	// The finalizer came off in that same pass, and the stack disappearing is that
	// removal seen from outside — the only signal `kubectl delete` waits on.
	if !stackIsGone(ctx, t, namespace, stack.Name) {
		t.Error("the PaymentStack still exists, want the finalizer removed in the pass that emptied the stack")
	}
	if counts.mutations != 1 {
		t.Errorf("writes on the finishing pass = %d, want exactly 1 (the finalizer removal, and no status)",
			counts.mutations)
	}

	// One Deleted event per child actually removed, and the database last: the
	// order the events arrive in is the order the deletes were issued in.
	messages := recordedEventMessages(t, recorder)
	if len(messages) != 3 {
		t.Fatalf("recorded events = %v, want three (two Topics and the Cluster)", messages)
	}
	for i, topic := range stack.Spec.Messaging.Topics {
		want := fmt.Sprintf("Deleted Topic %s--%s", stack.Name, topic.Name)
		if !strings.Contains(messages[i], want) {
			t.Errorf("event %d = %q, want it to report %q", i, messages[i], want)
		}
	}
	if want := fmt.Sprintf("Deleted Cluster %s--%s", stack.Name, databaseChildSuffix); !strings.Contains(messages[2], want) {
		t.Errorf("last event = %q, want it to report %q: the database is removed after the topics", messages[2], want)
	}
}

// The race that makes phase one list its children instead of reading the spec: a
// spec that shrinks and a stack that is deleted with no converge pass in between.
//
// Reading the spec, phase one never sees the app the spec stopped declaring, so it
// counts no living child, proceeds to phase two, and takes the database out from
// under a workload that is still running — the exact ordering failure the two
// phases exist to prevent. Owner-reference garbage collection does not rescue it:
// the cascade is unordered, so the Cluster and the pods go at the same time.
//
// Phase two is unchanged and still derives its names: spec.database is required and
// the suffix is a constant, so a Cluster orphan is unreachable.
func TestPaymentStackTeardownWaitsForAChildTheSpecNoLongerDeclares(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// No ManagedApp controller runs here, so the test's finalizer stands in for
	// bosun's own: the orphan really does sit in Terminating while the assertions
	// below look at what teardown did.
	orphan := stack.Name + "--worker"
	clusterName := stack.Name + "--" + databaseChildSuffix
	holdManagedApp(ctx, t, namespace, orphan)

	// The shrink and the delete, with nothing in between. A converge pass here would
	// have reaped the orphan already and the race would be gone.
	dropStackApp(ctx, t, namespace, stack.Name, "worker")
	deleteStack(ctx, t, namespace, stack.Name)
	recordedEventMessages(t, recorder)

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("first teardown Reconcile: %v", err)
	}

	t.Run("the child the spec no longer declares is deleted too", func(t *testing.T) {
		if got := getApp(ctx, t, namespace, orphan); got.DeletionTimestamp.IsZero() {
			t.Errorf("ManagedApp %s deletionTimestamp = nil, want phase one to have deleted it as well", orphan)
		}
		if !appIsGone(ctx, t, namespace, stack.Name+"--api") {
			t.Errorf("ManagedApp %s--api still exists, want the declared child deleted in the same pass", stack.Name)
		}
	})

	// The claim, and the one an unordered cascade gets wrong: the store outlives
	// everything that reads from it, including a workload the spec had stopped
	// declaring.
	t.Run("the database outlives the undeclared workload", func(t *testing.T) {
		for pass := 1; pass <= 2; pass++ {
			if thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, clusterName) {
				t.Fatalf("the CNPG Cluster is gone after teardown pass %d, want it kept while %s terminates",
					pass, orphan)
			}
			stored := getStack(ctx, t, namespace, stack.Name)
			if !slices.Contains(stored.Finalizers, paymentStackFinalizer) {
				t.Fatalf("PaymentStack finalizers after pass %d = %v, want them to still contain %q",
					pass, stored.Finalizers, paymentStackFinalizer)
			}
			if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
				t.Fatalf("teardown Reconcile %d: %v", pass+1, err)
			}
		}
	})

	t.Run("releasing the child finishes the teardown", func(t *testing.T) {
		releaseManagedApp(ctx, t, namespace, orphan)
		if !appIsGone(ctx, t, namespace, orphan) {
			t.Fatalf("ManagedApp %s survived the release of %q, want it collected", orphan, testHoldFinalizer)
		}

		if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
			t.Fatalf("finishing teardown Reconcile: %v", err)
		}

		if !thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, clusterName) {
			t.Error("the CNPG Cluster still exists, want it deleted once no ManagedApp is left")
		}
		for _, topic := range stack.Spec.Messaging.Topics {
			if !thirdPartyObjectIsGone(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--"+topic.Name) {
				t.Errorf("Topic %s--%s still exists, want it deleted in the same pass", stack.Name, topic.Name)
			}
		}
		if !stackIsGone(ctx, t, namespace, stack.Name) {
			t.Error("the PaymentStack still exists, want the finalizer removed once every child was collected")
		}
	})
}

// noMatchingKindDelete stands in for the cluster the README describes: a bare kind
// cluster where `make dev-install` applied bosun's own CRDs and neither
// CloudNativePG's nor Redpanda's. A DELETE of a kind the RESTMapper cannot resolve
// fails with *meta.NoKindMatchError, which is not an APIStatus at all — so
// apierrors.IsNotFound says nothing about it, and a teardown that classified it as
// a real error would return before removing the finalizer and leave the stack in
// Terminating for ever. The finalizer is already stored by then: ensureFinalizer
// runs before the first apply is attempted.
type noMatchingKindDelete struct {
	client.Client
}

func (c noMatchingKindDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if child, ok := obj.(*unstructured.Unstructured); ok {
		gvk := child.GroupVersionKind()
		return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// A kind the cluster does not serve cannot be holding an object, so phase two
// treats it as success and finishes. envtest installs both vendored CRDs, so the
// error is injected: a genuine no-match is unreachable against this control plane,
// and the case is reachable in one command against a real one.
func TestPaymentStackTeardownTreatsAnUninstalledThirdPartyKindAsSuccess(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// Phase one has to be behind us for phase two to be the thing under test.
	for _, app := range stack.Spec.Apps {
		deleteChildManagedAppByHand(ctx, t, c, namespace, stack.Name+"--"+app.Name)
	}
	deleteStack(ctx, t, namespace, stack.Name)
	recordedEventMessages(t, recorder)
	reconciler.Client = noMatchingKindDelete{Client: reconciler.Client}

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("teardown Reconcile: %v", err)
	}

	if !stackIsGone(ctx, t, namespace, stack.Name) {
		t.Error("the PaymentStack still exists, want the finalizer removed: a kind the cluster does not " +
			"serve cannot be holding a child")
	}
	// Nothing was removed, so nothing may be announced.
	if messages := recordedEventMessages(t, recorder); len(messages) != 0 {
		t.Errorf("recorded events = %v, want none: no child was actually deleted", messages)
	}
}

// A teardown that was interrupted has to converge, and the shape it converges
// from is "the children are already gone": a pass that deleted everything and
// then failed to remove the finalizer, or a process that restarted between the
// two, leaves exactly this. Every lookup is a NotFound, which is success, so one
// pass finishes the job.
//
// It is also the case that separates phase two's derived names from a list: phase
// two finds nothing here, and NotFound on a name it computed is the only way to
// tell "already gone" from "never existed" — a list would report an empty
// namespace either way.
func TestPaymentStackTeardownConvergesWhenEveryChildIsAlreadyGone(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, _ := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}
	deleteEveryChildByHand(ctx, t, c, stack)

	deleteStack(ctx, t, namespace, stack.Name)
	recordedReasons(t, recorder)

	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("teardown Reconcile: %v", err)
	}

	if !stackIsGone(ctx, t, namespace, stack.Name) {
		t.Error("the PaymentStack still exists, want a re-entered teardown to finish in one pass")
	}
	// Nothing was removed by this pass, so nothing may be announced by it.
	if reasons := recordedReasons(t, recorder); len(reasons) != 0 {
		t.Errorf("events on a pass that found every child already gone = %v, want none", reasons)
	}
}

// deleteEveryChildByHand removes all five children the way an operator with
// kubectl would, leaving the stack owning nothing. No child survives it: envtest
// runs no ManagedApp controller in the direct-invocation tests, so nothing puts a
// finalizer on one.
func deleteEveryChildByHand(
	ctx context.Context,
	t *testing.T,
	c client.Client,
	stack *platformv1alpha1.PaymentStack,
) {
	t.Helper()

	for _, app := range stack.Spec.Apps {
		deleteChildManagedAppByHand(ctx, t, c, stack.Namespace, stack.Name+"--"+app.Name)
	}
	for _, topic := range stack.Spec.Messaging.Topics {
		deleteThirdPartyObjectByHand(ctx, t, c, redpandaTopicGVK, stack.Namespace, stack.Name+"--"+topic.Name)
	}
	deleteThirdPartyObjectByHand(ctx, t, c, cnpgClusterGVK, stack.Namespace, stack.Name+"--"+databaseChildSuffix)
}

func deleteChildManagedAppByHand(ctx context.Context, t *testing.T, c client.Client, namespace, name string) {
	t.Helper()

	stub := &platformv1alpha1.ManagedApp{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	if err := c.Delete(ctx, stub); err != nil {
		t.Fatalf("delete child ManagedApp %s/%s by hand: %v", namespace, name, err)
	}
}

func deleteThirdPartyObjectByHand(
	ctx context.Context,
	t *testing.T,
	c client.Client,
	gvk schema.GroupVersionKind,
	namespace, name string,
) {
	t.Helper()

	child := &unstructured.Unstructured{}
	child.SetGroupVersionKind(gvk)
	child.SetNamespace(namespace)
	child.SetName(name)
	if err := c.Delete(ctx, child); err != nil {
		t.Fatalf("delete child %s %s/%s by hand: %v", gvk.Kind, namespace, name, err)
	}
}

// rejectingTopicDelete refuses to delete a Redpanda Topic the way an admission
// webhook or a stuck quota does — with a Forbidden that comes back identically
// for as long as the policy stands, which is what wedges a stack in Terminating
// rather than failing it once.
//
// Both topics are refused, because that is the only shape that produces a joined
// error, and the message reaching the recorder is the one place a newline can
// appear.
type rejectingTopicDelete struct {
	client.Client
}

func (c rejectingTopicDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if child, ok := obj.(*unstructured.Unstructured); ok && child.GroupVersionKind() == redpandaTopicGVK {
		return apierrors.NewForbidden(
			schema.GroupResource{Group: redpandaTopicGVK.Group, Resource: "topics"},
			child.GetName(),
			fmt.Errorf("denied by policy"))
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// A teardown that cannot finish keeps the finalizer, and says so on the object.
// The stack writes no status while terminating, so the event is the only thing an
// operator holding kubectl can read to find out why the stack will not go away.
//
// The finalizer assertion is what separates this from the wrong fix: a reconciler
// that emitted the warning and then released the stack would leave two Topics
// behind with no owner left to collect them — the garbage collector cascades from
// an owner, and the owner would be gone.
func TestPaymentStackTeardownKeepsTheFinalizerWhenATopicDeleteIsRejected(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)
	reconciler, recorder, counts := newPaymentStackReconciler(t)

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	if err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name); err != nil {
		t.Fatalf("creating Reconcile: %v", err)
	}

	// Phase one has to be behind us for phase two to be the thing under test.
	for _, app := range stack.Spec.Apps {
		deleteChildManagedAppByHand(ctx, t, c, namespace, stack.Name+"--"+app.Name)
	}

	deleteStack(ctx, t, namespace, stack.Name)

	// Drained so the event read below is this pass's, and the wrapper installed
	// only now so the finalizer this test needs was stored by an unobstructed pass.
	recordedEventMessages(t, recorder)
	*counts = writeCounts{}
	reconciler.Client = rejectingTopicDelete{Client: reconciler.Client}

	err := reconcileStackOnce(ctx, t, reconciler, namespace, stack.Name)
	if err == nil {
		t.Fatal("teardown Reconcile error = nil, want the rejected Topic deletes surfaced for backoff")
	}
	// Forbidden specifically, not merely non-nil: the error has to survive the
	// errors.Join and the wrapping with its API status intact, or a caller reading
	// it back cannot tell a policy rejection from a vanished object.
	if !apierrors.IsForbidden(err) {
		t.Errorf("teardown Reconcile error = %v, want a Forbidden from the refused Topic deletes", err)
	}

	stored := getStack(ctx, t, namespace, stack.Name)
	if !slices.Contains(stored.Finalizers, paymentStackFinalizer) {
		t.Errorf("PaymentStack finalizers = %v, want them to still contain %q: two Topics are still there",
			stored.Finalizers, paymentStackFinalizer)
	}
	if counts.mutations != 0 {
		t.Errorf("writes on a failed terminating pass = %d, want 0 (no finalizer removal and no status)",
			counts.mutations)
	}

	// The Cluster delete still ran: a joined teardown evaluates every child, so one
	// refusal cannot hide — or prevent — the rest of the pass.
	if !thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, stack.Name+"--"+databaseChildSuffix) {
		t.Error("the CNPG Cluster still exists, want the refused Topics not to have stopped it")
	}

	messages := recordedEventMessages(t, recorder)
	if len(messages) != 2 {
		t.Fatalf("recorded events = %v, want two: one Deleted for the Cluster and one flattened Warning", messages)
	}
	warning := messages[1]
	if !strings.HasPrefix(warning, corev1.EventTypeWarning+" "+eventReasonReconcileFailed) {
		t.Errorf("last event = %q, want a %s %s", warning, corev1.EventTypeWarning, eventReasonReconcileFailed)
	}
	if strings.Contains(warning, "\n") {
		t.Errorf("recorded event = %q, want no newline: kubectl describe renders events one per row", warning)
	}
	if !strings.Contains(warning, "; ") {
		t.Errorf("recorded event = %q, want the two joined delete failures separated by %q", warning, "; ")
	}
}

// The test the two-phase teardown exists for, and the only one that runs real
// controllers: both reconcilers in one manager, so the child ManagedApps carry
// bosun's own finalizer and really do sit in Terminating while their own teardown
// runs.
//
// A single-pass teardown passes every other test in this file and fails this one.
// It would take the stack's finalizer off while its children were still
// Terminating, so `kubectl delete paymentstack` returning would be a lie, and
// re-creating the stack under the same name would wedge: the API server does not
// resurrect a terminating object, so the new stack's ManagedApps would never
// appear. Owner-reference garbage collection does not rescue that — the owner is
// already gone, so there is nothing left to cascade from.
//
// It is confined to its own namespace via cache.Options so the running manager
// cannot see, or race, the objects the direct-invocation tests create.
func TestPaymentStackTeardownKeepsTheDatabaseWhileAManagedAppIsTerminating(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	// Name validation is a process-global registry in controller-runtime, so a
	// second manager in the same test binary (`go test -count=2`) would be rejected
	// for reusing a controller name. Production keeps the check.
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

	appReconciler := &controller.ManagedAppReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("managedapp-controller"),
	}
	if err := appReconciler.SetupWithManager(mgr); err != nil {
		t.Fatalf("set up the ManagedApp controller: %v", err)
	}
	stackReconciler := &controller.PaymentStackReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("paymentstack-controller"),
	}
	if err := stackReconciler.SetupWithManager(mgr); err != nil {
		t.Fatalf("set up the PaymentStack controller: %v", err)
	}

	// t.Context() is cancelled just before cleanups run, so the join below returns
	// once the manager has shut down — no leaked goroutine racing the next test.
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

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	clusterName := stack.Name + "--" + databaseChildSuffix
	waitUntil(ctx, t, "the stack's children exist", func(ctx context.Context) bool {
		for _, app := range stack.Spec.Apps {
			var child platformv1alpha1.ManagedApp
			key := types.NamespacedName{Namespace: namespace, Name: stack.Name + "--" + app.Name}
			if err := c.Get(ctx, key, &child); err != nil {
				return false
			}
			// The ManagedApp controller's own finalizer is what makes the wait below a
			// real one rather than a formality.
			if !slices.Contains(child.Finalizers, managedAppFinalizer) {
				return false
			}
		}
		return !thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, clusterName)
	})

	// Held so the terminating child cannot finish while the assertions below run:
	// what they check is a state that persists, not a window that has to be caught.
	held := stack.Name + "--api"
	holdManagedApp(ctx, t, namespace, held)

	deleteStack(ctx, t, namespace, stack.Name)

	// Phase one has run as far as it possibly can: the unheld child is collected,
	// and the held one is terminating and staying that way. Anything the stack was
	// going to do next, it has already had every chance to do.
	waitUntil(ctx, t, "the unheld ManagedApp is gone and the held one is terminating", func(ctx context.Context) bool {
		if !appIsGone(ctx, t, namespace, stack.Name+"--worker") {
			return false
		}
		var child platformv1alpha1.ManagedApp
		key := types.NamespacedName{Namespace: namespace, Name: held}
		if err := c.Get(ctx, key, &child); err != nil {
			return false
		}
		return !child.DeletionTimestamp.IsZero()
	})

	if thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, clusterName) {
		t.Error("the CNPG Cluster is gone while a child ManagedApp is still terminating: " +
			"the database has to outlive every app that talks to it")
	}
	for _, topic := range stack.Spec.Messaging.Topics {
		if thirdPartyObjectIsGone(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--"+topic.Name) {
			t.Errorf("Topic %s--%s is gone while a child ManagedApp is still terminating", stack.Name, topic.Name)
		}
	}
	stored := getStack(ctx, t, namespace, stack.Name)
	if !slices.Contains(stored.Finalizers, paymentStackFinalizer) {
		t.Errorf("PaymentStack finalizers = %v, want them to still contain %q at the same instant: "+
			"the delete must not return while a child is still terminating",
			stored.Finalizers, paymentStackFinalizer)
	}

	releaseManagedApp(ctx, t, namespace, held)

	// Nothing but watch events drives the rest. There is no RequeueAfter anywhere
	// in this controller, so if the child's Delete event did not wake the stack's
	// reconcile, this would sit here until the timeout.
	waitUntil(ctx, t, "the stack and everything it owned are gone", func(ctx context.Context) bool {
		if !stackIsGone(ctx, t, namespace, stack.Name) {
			return false
		}
		if !thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, clusterName) {
			return false
		}
		for _, topic := range stack.Spec.Messaging.Topics {
			if !thirdPartyObjectIsGone(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--"+topic.Name) {
				return false
			}
		}
		return true
	})

	// The counterpart to the Created/Converging assertion in the ManagedApp suite,
	// and the other half of what the fake recorder structurally cannot prove: an
	// action is dropped by events.FakeRecorder and rejected by the API server when
	// empty, so only a real broadcaster can show which exit an event came from.
	// Every Deleted event this namespace ever sees is a teardown's — no orphan is
	// reaped here — so the first match is as good as any.
	deleted := waitForEventReason(ctx, t, namespace, eventReasonDeleted)
	if deleted.Action != eventActionTearingDown {
		t.Errorf("Deleted event action = %q, want %q (the exit the pass took)",
			deleted.Action, eventActionTearingDown)
	}
}

// The defect a live cluster found, as a test: on the demo cluster every child of
// PaymentStack payments converged, but the CNPG Cluster went Ready 33 seconds
// after the last ManagedApp status event, and nothing was watching it. The stack
// sat at Ready=False/ChildNotReady naming that Cluster, with a frozen
// lastTransitionTime, until `kubectl wait` gave up at 600 s. deriveStackConditions
// was right every time it ran; it simply never ran again.
//
// So the order the children turn Ready in is the whole test. The ManagedApps go
// first, the stack settles on its Cluster as the offender, and only then do the
// Topics and — last — the Cluster acquire a status. Nothing but a watch on those
// two kinds can wake the loop after that, and the test writes nothing to the
// stack itself.
//
// It runs the PaymentStack reconciler alone. A ManagedApp controller in the same
// manager would reconcile the child apps and overwrite the Ready conditions this
// test fabricates on them, which is the state the stack has to be sitting in
// before the Cluster moves.
func TestPaymentStackBecomesReadyWhenItsDatabaseTurnsReadyLast(t *testing.T) {
	ctx := t.Context()
	c := envtestClient(t)
	namespace := newNamespace(ctx, t, c)

	// Namespace-scoped and name-validation-free for the reasons the teardown test
	// above gives: this manager must not see the objects the direct-invocation
	// tests create, and controller-runtime's name registry is process-global.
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

	stackReconciler := &controller.PaymentStackReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("paymentstack-controller"),
	}
	if err := stackReconciler.SetupWithManager(mgr); err != nil {
		t.Fatalf("set up the PaymentStack controller: %v", err)
	}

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

	stack := createStack(ctx, t, namespace, "", sampleStackSpec())
	clusterName := stack.Name + "--" + databaseChildSuffix
	waitUntil(ctx, t, "every child of the stack exists", func(ctx context.Context) bool {
		for _, app := range stack.Spec.Apps {
			var child platformv1alpha1.ManagedApp
			key := types.NamespacedName{Namespace: namespace, Name: stack.Name + "--" + app.Name}
			if err := c.Get(ctx, key, &child); err != nil {
				return false
			}
		}
		for _, topic := range stack.Spec.Messaging.Topics {
			if thirdPartyObjectIsGone(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--"+topic.Name) {
				return false
			}
		}
		return !thirdPartyObjectIsGone(ctx, t, c, cnpgClusterGVK, namespace, clusterName)
	})

	for _, app := range stack.Spec.Apps {
		markManagedAppReady(ctx, t, namespace, stack.Name+"--"+app.Name)
	}

	// The demo's frozen state, reproduced before anything else moves: the stack
	// names its Cluster and has stopped writing. The same resourceVersion twice in
	// a row is what "stopped" means here — a status write is itself a watch event
	// on the stack, so a status that has held still across a poll interval has no
	// pass left in flight that could pick up the writes below by accident.
	settledAt := ""
	waitUntil(ctx, t, "the stack settles at Ready=False naming its Cluster", func(ctx context.Context) bool {
		stored, ok := readStack(ctx, c, namespace, stack.Name)
		if !ok {
			settledAt = ""
			return false
		}
		ready := meta.FindStatusCondition(stored.Status.Conditions, platformv1alpha1.ConditionReady)
		if ready == nil || ready.Status != metav1.ConditionFalse ||
			ready.Reason != conditionReasonChildNotReady || !strings.Contains(ready.Message, clusterName) {
			settledAt = ""
			return false
		}
		settled := stored.ResourceVersion == settledAt
		settledAt = stored.ResourceVersion
		return settled
	})

	// The Cluster last, because it is the child the live run was waiting on: with
	// no watch on these two kinds, every write below lands in silence.
	for _, topic := range stack.Spec.Messaging.Topics {
		markThirdPartyObjectReady(ctx, t, c, redpandaTopicGVK, namespace, stack.Name+"--"+topic.Name)
	}
	markThirdPartyObjectReady(ctx, t, c, cnpgClusterGVK, namespace, clusterName)

	waitUntil(ctx, t, "the stack reports itself Ready without another write to it", func(ctx context.Context) bool {
		stored, ok := readStack(ctx, c, namespace, stack.Name)
		if !ok {
			return false
		}
		ready := meta.FindStatusCondition(stored.Status.Conditions, platformv1alpha1.ConditionReady)
		return ready != nil && ready.Status == metav1.ConditionTrue && ready.Reason == conditionReasonAvailable
	})
}

// readStack is getStack for a poll: a failed read is a "not yet", not a fatal, so
// the timeout is reported by the waitUntil that is actually waiting rather than
// by whichever Get happened to be in flight when the deadline passed.
func readStack(ctx context.Context, c client.Client, namespace, name string) (*platformv1alpha1.PaymentStack, bool) {
	var stack platformv1alpha1.PaymentStack
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := c.Get(ctx, key, &stack); err != nil {
		return nil, false
	}
	return &stack, true
}
