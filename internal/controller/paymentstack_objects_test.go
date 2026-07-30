package controller

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// sampleStackUID is what an owner reference is actually resolved by; the golden
// documents below quote it, so it is a constant rather than a literal repeated
// in each of them.
const sampleStackUID = "7c1d5a90-2b3e-4f18-8a55-0d9e6c4b7f21"

// sampleStack returns a PaymentStack shaped like one read back from the API
// server: every optional field is populated, because the CRD defaults them all
// server-side and the builders below dereference those pointers without a nil
// check. Generation is deliberately neither 0 nor 1 so that a condition carrying
// the wrong ObservedGeneration cannot pass by coincidence.
func sampleStack() *platformv1alpha1.PaymentStack {
	return &platformv1alpha1.PaymentStack{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "paystack",
			Namespace:  "payments",
			Generation: 7,
			UID:        sampleStackUID,
		},
		Spec: platformv1alpha1.PaymentStackSpec{
			Apps: []platformv1alpha1.PaymentStackApp{
				{Name: "checkout", Image: "nginx:1.27", Replicas: int32Ptr(3), Port: int32Ptr(9090)},
				{Name: "ledger", Image: "nginx:1.28", Replicas: int32Ptr(1), Port: int32Ptr(8080)},
			},
			Database: platformv1alpha1.PaymentStackDatabase{
				Instances:   int32Ptr(2),
				StorageSize: stringPtr("10Gi"),
			},
			Messaging: platformv1alpha1.PaymentStackMessaging{
				ClusterRef: "payments-cluster",
				Topics: []platformv1alpha1.PaymentStackTopic{
					{Name: "payment.authorized", Partitions: int32Ptr(6), ReplicationFactor: int32Ptr(3)},
					{Name: "payment.captured", Partitions: int32Ptr(1), ReplicationFactor: int32Ptr(1)},
				},
			},
		},
	}
}

// stringPtr mirrors int32Ptr next door: StorageSize is a *string because the
// CRD defaults it, and the pointer is what a fixture has to populate.
func stringPtr(s string) *string { return &s }

// The two controllers must not share a field manager. A managedFields entry is
// cluster-global and its manager name is effectively immutable (ADR-0013), so a
// name copied from the ManagedApp controller would make the two controllers'
// claims indistinguishable on any object both ever touch — and could not be
// separated afterwards without stranding every entry already recorded.
func TestTheTwoControllersUseDistinctFieldManagers(t *testing.T) {
	if paymentStackFieldManager == fieldManager {
		t.Errorf("paymentStackFieldManager = %q, want it distinct from the ManagedApp controller's %q",
			paymentStackFieldManager, fieldManager)
	}
}

func TestChildName(t *testing.T) {
	stack := sampleStack()

	tests := []struct {
		name   string
		suffix string
		want   string
	}{
		{name: "an app suffix", suffix: "checkout", want: "paystack--checkout"},
		{name: "the database suffix", suffix: "db", want: "paystack--db"},
		{name: "a dotted topic suffix is not rewritten", suffix: "payment.authorized", want: "paystack--payment.authorized"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := childName(stack, tc.suffix); got != tc.want {
				t.Errorf("childName(%q) = %q, want %q", tc.suffix, got, tc.want)
			}
		})
	}
}

// Injectivity is the property teardown depends on: every child is found by
// deriving its name from the spec, never by listing and guessing, so two
// distinct (stack, suffix) pairs must never collide. The pairs vary the stack's
// name as well as the suffix, because the collision that got shipped was
// *across* stacks and a single-stack table could not see it: with a single dash,
// stack "payments" with app "eu-api" and stack "payments-eu" with app "api" both
// derived "payments-eu-api", so the second stack's apply silently took over the
// first stack's child — same field manager, ForceOwnership, no conflict to
// report — and either stack's teardown then deleted the other's workload.
// Truncation or hashing would break the same property, and this test is what
// fails if any of it is ever reintroduced.
//
// Two mechanisms, one contract, and each is measured where it lives. This test
// proves the *joint* is unambiguous: given clean operands, no two distinct pairs
// compose to the same name. It cannot prove anything about dirty ones — a stack
// "payments--eu" with app "api" and a stack "payments" with app "eu--api" still
// compose to the same "payments--eu--api" no matter what this function does,
// because the doubled dash straddling the joint is indistinguishable from the
// joint. Those pairs are excluded from the table on purpose: what rules them out
// is the *schema*, and the rows that prove it are the rejecting rows in
// api/v1alpha1/paymentstack_envtest_test.go, where the tightened patterns on
// spec.apps[].name and spec.messaging.topics[].name make a doubled dash in a
// suffix unrepresentable. So the operands stay clean by pattern and the joint
// stays unambiguous by this function; loosen either pattern and the separator
// here stops separating even though nothing in this file names it.
func TestChildNameIsInjectiveOverDistinctStackSuffixPairs(t *testing.T) {
	type pair struct{ stack, suffix string }

	pairs := []pair{
		{stack: "paystack", suffix: "db"},
		{stack: "paystack", suffix: "checkout"},
		{stack: "paystack", suffix: "checkout-eu"},
		{stack: "paystack", suffix: "payment.authorized"},
		{stack: "paystack", suffix: "payment.authorised"},
		// Long enough that any truncation to a DNS label or a label-value limit
		// would fold these two together.
		{stack: "paystack", suffix: strings.Repeat("a", 60) + "-one"},
		{stack: "paystack", suffix: strings.Repeat("a", 60) + "-two"},
		// The shipped collision, in the app suffix space and then the topic one:
		// a single dash folded each of these two pairs into one child name, and
		// both stacks are legal both before and after the fix.
		{stack: "payments", suffix: "eu-api"},
		{stack: "payments-eu", suffix: "api"},
		{stack: "payments", suffix: "eu-orders"},
		{stack: "payments-eu", suffix: "orders"},
	}

	seen := make(map[string]pair, len(pairs))
	for _, tc := range pairs {
		stack := sampleStack()
		stack.Name = tc.stack

		name := childName(stack, tc.suffix)
		if other, collided := seen[name]; collided {
			t.Errorf("childName(%q, %q) and childName(%q, %q) both = %q, want distinct names",
				other.stack, other.suffix, tc.stack, tc.suffix, name)
		}
		seen[name] = tc
	}
}

func TestDesiredManagedAppClaimsExactlyItsOwnFields(t *testing.T) {
	want := `{
		"kind": "ManagedApp",
		"apiVersion": "platform.bosun.dev/v1alpha1",
		"metadata": {
			"name": "paystack--checkout",
			"namespace": "payments",
			"labels": {
				"app.kubernetes.io/name": "paystack--checkout",
				"app.kubernetes.io/managed-by": "bosun"
			},
			"ownerReferences": [{
				"apiVersion": "platform.bosun.dev/v1alpha1",
				"kind": "PaymentStack",
				"name": "paystack",
				"uid": "` + sampleStackUID + `",
				"controller": true,
				"blockOwnerDeletion": true
			}]
		},
		"spec": {
			"image": "nginx:1.27",
			"replicas": 3,
			"port": 9090
		}
	}`

	stack := sampleStack()
	checkAppliedFields(t, desiredManagedApp(stack, stack.Spec.Apps[0]), want)
}

// An explicit zero is a legal desired state — scale the app to nothing without
// removing it from the stack — so it has to reach the child rather than being
// mistaken for an unset pointer.
func TestDesiredManagedAppCarriesAnExplicitZeroReplicas(t *testing.T) {
	stack := sampleStack()
	stack.Spec.Apps[0].Replicas = int32Ptr(0)

	app := desiredManagedApp(stack, stack.Spec.Apps[0])
	if app.Spec.Replicas == nil {
		t.Fatal("child .spec.replicas = nil, want an explicit 0")
	}
	if *app.Spec.Replicas != 0 {
		t.Errorf("child .spec.replicas = %d, want 0", *app.Spec.Replicas)
	}
}

// The builders must not hand out pointers into the stack they read, or a caller
// mutating a child would silently rewrite the CR it came from.
func TestDesiredManagedAppSharesNoPointersWithTheStack(t *testing.T) {
	stack := sampleStack()
	app := desiredManagedApp(stack, stack.Spec.Apps[0])

	if app.Spec.Replicas == stack.Spec.Apps[0].Replicas {
		t.Error("child .spec.replicas aliases the stack's pointer, want a copy")
	}
	if app.Spec.Port == stack.Spec.Apps[0].Port {
		t.Error("child .spec.port aliases the stack's pointer, want a copy")
	}
}

func TestDesiredCNPGClusterClaimsExactlyItsOwnFields(t *testing.T) {
	// No bootstrap, no monitoring, no postgresql block: the operator claims the
	// sizing a stack owner chose and leaves everything else to CloudNativePG's
	// own defaulting.
	want := `{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind": "Cluster",
		"metadata": {
			"name": "paystack--db",
			"namespace": "payments",
			"labels": {
				"app.kubernetes.io/name": "paystack--db",
				"app.kubernetes.io/managed-by": "bosun"
			},
			"ownerReferences": [{
				"apiVersion": "platform.bosun.dev/v1alpha1",
				"kind": "PaymentStack",
				"name": "paystack",
				"uid": "` + sampleStackUID + `",
				"controller": true,
				"blockOwnerDeletion": true
			}]
		},
		"spec": {
			"instances": 2,
			"storage": {"size": "10Gi"}
		}
	}`

	checkAppliedFields(t, desiredCNPGCluster(sampleStack()), want)
}

func TestDesiredTopicClaimsExactlyItsOwnFields(t *testing.T) {
	// clusterRef carries only a name: group and kind default on the topic API's
	// side, and its own CEL rule rejects a group carrying a version suffix, so
	// the safest claim is the one that does not spell them out at all.
	want := `{
		"apiVersion": "cluster.redpanda.com/v1alpha2",
		"kind": "Topic",
		"metadata": {
			"name": "paystack--payment.authorized",
			"namespace": "payments",
			"labels": {
				"app.kubernetes.io/name": "paystack--payment.authorized",
				"app.kubernetes.io/managed-by": "bosun"
			},
			"ownerReferences": [{
				"apiVersion": "platform.bosun.dev/v1alpha1",
				"kind": "PaymentStack",
				"name": "paystack",
				"uid": "` + sampleStackUID + `",
				"controller": true,
				"blockOwnerDeletion": true
			}]
		},
		"spec": {
			"cluster": {"clusterRef": {"name": "payments-cluster"}},
			"overwriteTopicName": "payment.authorized",
			"partitions": 6,
			"replicationFactor": 3
		}
	}`

	stack := sampleStack()
	checkAppliedFields(t, desiredTopic(stack, stack.Spec.Messaging.Topics[0]), want)
}

// overwriteTopicName is set unconditionally, never only when it differs from
// metadata.name. childName always prefixes the stack's name, so the object name
// can never be the Kafka name; a conditional would therefore be dead code that
// looks live, and a stack renamed around it would silently rename the topic in
// the broker.
func TestDesiredTopicAlwaysSetsOverwriteTopicName(t *testing.T) {
	tests := []struct {
		name      string
		topicName string
		wantName  string
	}{
		{name: "a dotted topic name", topicName: "payment.authorized", wantName: "paystack--payment.authorized"},
		{name: "a topic name that already reads like the object name", topicName: "payments", wantName: "paystack--payments"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stack := sampleStack()
			stack.Spec.Messaging.Topics[0].Name = tc.topicName

			topic := desiredTopic(stack, stack.Spec.Messaging.Topics[0])
			if got := topic.GetName(); got != tc.wantName {
				t.Errorf("metadata.name = %q, want %q", got, tc.wantName)
			}

			got, found, err := unstructured.NestedString(topic.Object, "spec", "overwriteTopicName")
			if err != nil {
				t.Fatalf("reading spec.overwriteTopicName: %v", err)
			}
			if !found {
				t.Fatal("spec.overwriteTopicName is absent, want it set on every topic")
			}
			if got != tc.topicName {
				t.Errorf("spec.overwriteTopicName = %q, want %q", got, tc.topicName)
			}
		})
	}
}

// A builder that produced a map the unstructured rules reject — an int32 or a
// map[string]string anywhere in it — would panic on the first DeepCopy the
// client performs, long after this package returned. DeepCopy is the cheapest
// way to make that failure land here instead.
func TestUnstructuredChildrenSurviveADeepCopy(t *testing.T) {
	stack := sampleStack()

	children := map[string]*unstructured.Unstructured{
		"Cluster": desiredCNPGCluster(stack),
		"Topic":   desiredTopic(stack, stack.Spec.Messaging.Topics[0]),
	}
	for kind, child := range children {
		t.Run(kind, func(t *testing.T) {
			copied := child.DeepCopy()
			if !reflect.DeepEqual(copied.Object, child.Object) {
				t.Errorf("DeepCopy() changed the object, want an identical copy")
			}
		})
	}
}

func TestUnstructuredConditions(t *testing.T) {
	tests := []struct {
		name   string
		status map[string]any
		want   []metav1.Condition
	}{
		{
			name:   "an object with no status at all",
			status: nil,
			want:   nil,
		},
		{
			name:   "a status without a conditions list",
			status: map[string]any{"instances": int64(2)},
			want:   nil,
		},
		{
			name:   "an empty conditions list",
			status: map[string]any{"conditions": []any{}},
			want:   []metav1.Condition{},
		},
		{
			name: "conditions the third-party operator wrote",
			status: map[string]any{"conditions": []any{
				map[string]any{
					"type":               "Ready",
					"status":             "True",
					"reason":             "ClusterIsReady",
					"message":            "cluster is serving",
					"observedGeneration": int64(4),
					"lastTransitionTime": "2026-07-30T10:00:00Z",
				},
				map[string]any{
					"type":   "ContinuousArchiving",
					"status": "False",
					"reason": "Disabled",
				},
			}},
			want: []metav1.Condition{
				{
					Type:               "Ready",
					Status:             metav1.ConditionTrue,
					Reason:             "ClusterIsReady",
					Message:            "cluster is serving",
					ObservedGeneration: 4,
					// .Local() because that is what metav1.Time.UnmarshalJSON
					// does with an RFC 3339 string, and reflect.DeepEqual on a
					// time.Time compares its location too.
					LastTransitionTime: metav1.NewTime(time.Date(2026, 7, 30, 10, 0, 0, 0, time.UTC).Local()),
				},
				{
					Type:   "ContinuousArchiving",
					Status: metav1.ConditionFalse,
					Reason: "Disabled",
				},
			},
		},
		{
			// A condition this operator cannot read is a condition it does not
			// have, which is already the not-ready case.
			name: "an entry that is not a condition object is skipped",
			status: map[string]any{"conditions": []any{
				"not an object",
				map[string]any{"type": "Ready", "status": "True", "reason": "ClusterIsReady"},
			}},
			want: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "ClusterIsReady"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "postgresql.cnpg.io/v1",
				"kind":       "Cluster",
			}}
			if tc.status != nil {
				u.Object["status"] = tc.status
			}

			got := unstructuredConditions(u)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("unstructuredConditions() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// readyConditions is the child status shorthand the table below reads as "this
// child is ready".
func readyConditions() []metav1.Condition {
	return []metav1.Condition{{
		Type:   platformv1alpha1.ConditionReady,
		Status: metav1.ConditionTrue,
		Reason: reasonAvailable,
	}}
}

func notReadyConditions() []metav1.Condition {
	return []metav1.Condition{{
		Type:   platformv1alpha1.ConditionReady,
		Status: metav1.ConditionFalse,
		Reason: reasonChildNotReady,
	}}
}

// allChildrenReady returns the map a fully converged sampleStack() produces, so
// each case below only has to say how it differs from that.
func allChildrenReady(stack *platformv1alpha1.PaymentStack) map[string][]metav1.Condition {
	children := map[string][]metav1.Condition{
		childConditionKey(cnpgClusterGVK.Kind, childName(stack, "db")): readyConditions(),
	}
	for _, app := range stack.Spec.Apps {
		children[childConditionKey(managedAppKind, childName(stack, app.Name))] = readyConditions()
	}
	for _, topic := range stack.Spec.Messaging.Topics {
		children[childConditionKey(redpandaTopicGVK.Kind, childName(stack, topic.Name))] = readyConditions()
	}
	return children
}

func TestDeriveStackConditions(t *testing.T) {
	stack := sampleStack()

	// Messages are asserted only by the offending child's object name. The
	// wording around it is for a human reading kubectl describe and is free to
	// change; which child is named is the behaviour under test.
	tests := []struct {
		name                string
		children            func() map[string][]metav1.Condition
		ensureErr           error
		wantReady           metav1.ConditionStatus
		wantReadyReason     string
		wantProgressing     metav1.ConditionStatus
		wantProgressReason  string
		wantMessageContains string
		wantMessageOmits    string
	}{
		{
			name:               "every child ready",
			children:           func() map[string][]metav1.Condition { return allChildrenReady(stack) },
			wantReady:          metav1.ConditionTrue,
			wantReadyReason:    reasonAvailable,
			wantProgressing:    metav1.ConditionFalse,
			wantProgressReason: reasonAvailable,
		},
		{
			// D4: a child with no Ready condition counts as not ready. Nothing
			// has reported yet on the pass right after creation, which is
			// exactly this shape.
			name:                "no child has reported any condition yet",
			children:            func() map[string][]metav1.Condition { return map[string][]metav1.Condition{} },
			wantReady:           metav1.ConditionFalse,
			wantReadyReason:     reasonChildNotReady,
			wantProgressing:     metav1.ConditionTrue,
			wantProgressReason:  reasonChildNotReady,
			wantMessageContains: "paystack--checkout",
		},
		{
			name: "a child reporting Ready=False",
			children: func() map[string][]metav1.Condition {
				children := allChildrenReady(stack)
				children[childConditionKey(managedAppKind, childName(stack, "ledger"))] = notReadyConditions()
				return children
			},
			wantReady:           metav1.ConditionFalse,
			wantReadyReason:     reasonChildNotReady,
			wantProgressing:     metav1.ConditionTrue,
			wantProgressReason:  reasonChildNotReady,
			wantMessageContains: "paystack--ledger",
		},
		{
			// The traversal order is the spec's, not the map's: apps, then the
			// database, then the topics. Ranging the map instead would name
			// either of these two at random and flap the message — and the
			// status write — between otherwise identical reconciles.
			name: "two unready children in different kinds names the spec-earlier one",
			children: func() map[string][]metav1.Condition {
				children := allChildrenReady(stack)
				children[childConditionKey(managedAppKind, childName(stack, "ledger"))] = notReadyConditions()
				delete(children, childConditionKey(cnpgClusterGVK.Kind, childName(stack, "db")))
				return children
			},
			wantReady:           metav1.ConditionFalse,
			wantReadyReason:     reasonChildNotReady,
			wantProgressing:     metav1.ConditionTrue,
			wantProgressReason:  reasonChildNotReady,
			wantMessageContains: "paystack--ledger",
			wantMessageOmits:    "paystack--db",
		},
		{
			name: "an unready topic when everything before it is ready",
			children: func() map[string][]metav1.Condition {
				children := allChildrenReady(stack)
				delete(children, childConditionKey(redpandaTopicGVK.Kind, childName(stack, "payment.captured")))
				return children
			},
			wantReady:           metav1.ConditionFalse,
			wantReadyReason:     reasonChildNotReady,
			wantProgressing:     metav1.ConditionTrue,
			wantProgressReason:  reasonChildNotReady,
			wantMessageContains: "paystack--payment.captured",
		},
		{
			// Nothing is converging when the write that starts the convergence
			// is what failed, so Progressing is False here and only here.
			name:                "the children could not be ensured",
			children:            func() map[string][]metav1.Condition { return allChildrenReady(stack) },
			ensureErr:           errors.New("apply the Cluster: connection refused"),
			wantReady:           metav1.ConditionFalse,
			wantReadyReason:     reasonReconcileFailed,
			wantProgressing:     metav1.ConditionFalse,
			wantProgressReason:  reasonReconcileFailed,
			wantMessageContains: "connection refused",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := deriveStackConditions(stack, tc.children(), tc.ensureErr)

			ready := findCondition(t, got, platformv1alpha1.ConditionReady)
			progressing := findCondition(t, got, platformv1alpha1.ConditionProgressing)

			if ready.Status != tc.wantReady {
				t.Errorf("Ready status = %q, want %q", ready.Status, tc.wantReady)
			}
			if ready.Reason != tc.wantReadyReason {
				t.Errorf("Ready reason = %q, want %q", ready.Reason, tc.wantReadyReason)
			}
			if progressing.Status != tc.wantProgressing {
				t.Errorf("Progressing status = %q, want %q", progressing.Status, tc.wantProgressing)
			}
			if progressing.Reason != tc.wantProgressReason {
				t.Errorf("Progressing reason = %q, want %q", progressing.Reason, tc.wantProgressReason)
			}
			for _, condition := range got {
				if condition.ObservedGeneration != stack.Generation {
					t.Errorf("%s observedGeneration = %d, want %d",
						condition.Type, condition.ObservedGeneration, stack.Generation)
				}
			}
			if tc.wantMessageContains != "" && !strings.Contains(ready.Message, tc.wantMessageContains) {
				t.Errorf("Ready message = %q, want it to name %q", ready.Message, tc.wantMessageContains)
			}
			if tc.wantMessageOmits != "" && strings.Contains(ready.Message, tc.wantMessageOmits) {
				t.Errorf("Ready message = %q, want it not to name %q", ready.Message, tc.wantMessageOmits)
			}
		})
	}
}

// An app and a topic are allowed to share a name — "payments" is both a valid DNS
// label and a valid Kafka topic, and no CEL rule forbids the overlap — so their
// two children are two distinct objects with the same name. Keyed by name alone
// they collided in one map entry, and the offender message then named whichever
// kind the derivation happened to ask about first: a ready Topic could vouch for a
// ManagedApp that was not ready, and vice versa. Both directions are checked,
// because a key that dropped the *name* instead would pass the first case alone.
func TestDeriveStackConditionsSeparatesTwoKindsSharingAName(t *testing.T) {
	stack := sampleStack()
	stack.Spec.Apps = []platformv1alpha1.PaymentStackApp{
		{Name: "payments", Image: "nginx:1.27", Replicas: int32Ptr(1), Port: int32Ptr(8080)},
	}
	stack.Spec.Messaging.Topics = []platformv1alpha1.PaymentStackTopic{
		{Name: "payments", Partitions: int32Ptr(1), ReplicationFactor: int32Ptr(1)},
	}
	shared := childName(stack, "payments")

	tests := []struct {
		name        string
		unready     string
		wantMessage string
	}{
		{
			name:        "the app is not ready and the topic is",
			unready:     managedAppKind,
			wantMessage: "ManagedApp " + shared + " is not ready",
		},
		{
			name:        "the topic is not ready and the app is",
			unready:     redpandaTopicGVK.Kind,
			wantMessage: "Topic " + shared + " is not ready",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			children := allChildrenReady(stack)
			children[childConditionKey(tc.unready, shared)] = notReadyConditions()

			ready := findCondition(t, deriveStackConditions(stack, children, nil), platformv1alpha1.ConditionReady)

			if ready.Status != metav1.ConditionFalse {
				t.Errorf("Ready status = %q, want %q", ready.Status, metav1.ConditionFalse)
			}
			if ready.Message != tc.wantMessage {
				t.Errorf("Ready message = %q, want %q", ready.Message, tc.wantMessage)
			}
		})
	}
}

// findCondition fails the test rather than returning a nil the caller would
// dereference; both conditions are set on every branch, so a missing one is a
// bug in the derivation, not a case to handle.
func findCondition(t *testing.T, conditions []metav1.Condition, conditionType string) metav1.Condition {
	t.Helper()

	for _, condition := range conditions {
		if condition.Type == conditionType {
			return condition
		}
	}
	t.Fatalf("no %s condition in %v", conditionType, conditions)
	return metav1.Condition{}
}
