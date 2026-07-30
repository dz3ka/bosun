// These tests exercise the PaymentStack API through the same real API server as
// the ManagedApp cases next door, and for the same reason: the behaviour under
// test — defaulting and validation from the kubebuilder markers — lives in the
// CRD schema the API server enforces, not in Go code. The control plane, the
// client and the skip-without-assets helper all come from the package's single
// TestMain in managedapp_envtest_test.go.
package v1alpha1_test

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// minimalStackSpec is a spec with every optional field left out, so whatever
// comes back from the server is exactly what the CRD's defaults put there.
func minimalStackSpec() platformv1alpha1.PaymentStackSpec {
	return platformv1alpha1.PaymentStackSpec{
		Apps: []platformv1alpha1.PaymentStackApp{{Name: "checkout", Image: "nginx:1.27"}},
		Messaging: platformv1alpha1.PaymentStackMessaging{
			ClusterRef: "payments",
			Topics:     []platformv1alpha1.PaymentStackTopic{{Name: "payment.authorized"}},
		},
	}
}

func newPaymentStack(spec platformv1alpha1.PaymentStackSpec) *platformv1alpha1.PaymentStack {
	return &platformv1alpha1.PaymentStack{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "bosun-test-",
			Namespace:    testNamespace,
		},
		Spec: spec,
	}
}

// createAndReadStack round-trips a stack through the API server and returns what
// the server stored, which is where defaulting becomes observable.
func createAndReadStack(ctx context.Context, t *testing.T, spec platformv1alpha1.PaymentStackSpec) platformv1alpha1.PaymentStack {
	t.Helper()
	c := envtestClient(t)

	created := newPaymentStack(spec)
	if err := c.Create(ctx, created); err != nil {
		t.Fatalf("create PaymentStack: %v", err)
	}

	var stored platformv1alpha1.PaymentStack
	if err := c.Get(ctx, client.ObjectKeyFromObject(created), &stored); err != nil {
		t.Fatalf("get PaymentStack %s: %v", created.Name, err)
	}
	return stored
}

// Every optional field on a PaymentStack is a defaulted pointer, so a stack that
// sets none of them must still come back fully populated: whoever builds the
// child objects dereferences these without a nil check, and that is only safe
// because the API server fills them in on write.
func TestPaymentStackDefaultsEveryOptionalField(t *testing.T) {
	stored := createAndReadStack(t.Context(), t, minimalStackSpec())

	app := stored.Spec.Apps[0]
	if app.Replicas == nil {
		t.Error("stored apps[0].replicas = nil, want the API server to have defaulted it to 1")
	} else if *app.Replicas != 1 {
		t.Errorf("stored apps[0].replicas = %d, want 1", *app.Replicas)
	}
	if app.Port == nil {
		t.Error("stored apps[0].port = nil, want the API server to have defaulted it to 8080")
	} else if *app.Port != 8080 {
		t.Errorf("stored apps[0].port = %d, want 8080", *app.Port)
	}

	if stored.Spec.Database.Instances == nil {
		t.Error("stored database.instances = nil, want the API server to have defaulted it to 1")
	} else if *stored.Spec.Database.Instances != 1 {
		t.Errorf("stored database.instances = %d, want 1", *stored.Spec.Database.Instances)
	}
	if stored.Spec.Database.StorageSize == nil {
		t.Error(`stored database.storageSize = nil, want the API server to have defaulted it to "1Gi"`)
	} else if *stored.Spec.Database.StorageSize != "1Gi" {
		t.Errorf("stored database.storageSize = %q, want %q", *stored.Spec.Database.StorageSize, "1Gi")
	}

	topic := stored.Spec.Messaging.Topics[0]
	if topic.Partitions == nil {
		t.Error("stored messaging.topics[0].partitions = nil, want the API server to have defaulted it to 1")
	} else if *topic.Partitions != 1 {
		t.Errorf("stored messaging.topics[0].partitions = %d, want 1", *topic.Partitions)
	}
	if topic.ReplicationFactor == nil {
		t.Error("stored messaging.topics[0].replicationFactor = nil, want the API server to have defaulted it to 1")
	} else if *topic.ReplicationFactor != 1 {
		t.Errorf("stored messaging.topics[0].replicationFactor = %d, want 1", *topic.ReplicationFactor)
	}
}

func TestPaymentStackRejectsSpecViolatingSchema(t *testing.T) {
	tests := []struct {
		name   string
		object func() client.Object
		// wantMessage, when set, is a substring the rejection must contain. It
		// is only worth asserting where the rule's own message is the thing
		// under test: a Pattern violation names the field and the regex on its
		// own, but a CEL rule's message is text this repo wrote, and a rule
		// that fires with the wrong explanation is a rule nobody can act on.
		wantMessage string
	}{
		{
			// An empty app list is the one shape that would otherwise produce a
			// stack with a database and topics and nothing to use them.
			name: "empty apps list violates MinItems",
			object: func() client.Object {
				spec := minimalStackSpec()
				spec.Apps = []platformv1alpha1.PaymentStackApp{}
				return newPaymentStack(spec)
			},
		},
		{
			// Messaging is required, not optional, so that creation, teardown
			// and status aggregation each have one shape instead of two. A
			// typed PaymentStack always marshals a messaging object, so only an
			// unstructured object can leave the key out and reach that rule.
			name:   "absent messaging block violates required",
			object: paymentStackWithoutMessaging,
		},
		{
			name: "app name that is not a DNS label violates Pattern",
			object: func() client.Object {
				spec := minimalStackSpec()
				spec.Apps[0].Name = "Checkout_API"
				return newPaymentStack(spec)
			},
		},
		{
			// Legal in Kafka, illegal as a Kubernetes object name — and the
			// topic's name becomes part of one. Rejecting it here is what lets
			// the operator use the name verbatim: a sanitiser would have to map
			// "Payments_v2" and "payments-v2" onto the same object.
			name: "topic name that is not a DNS subdomain violates Pattern",
			object: func() client.Object {
				spec := minimalStackSpec()
				spec.Messaging.Topics[0].Name = "Payments_v2"
				return newPaymentStack(spec)
			},
		},
		{
			// "1GB" is the plausible typo: a valid-looking size in the wrong
			// unit, which the database operator would reject much later.
			name: "storage size in the wrong unit violates Pattern",
			object: func() client.Object {
				spec := minimalStackSpec()
				size := "1GB"
				spec.Database.StorageSize = &size
				return newPaymentStack(spec)
			},
		},
		{
			// A zero size is the dangerous shape rather than the obviously
			// wrong one: it matches everything a size looks like, and the
			// quantity it parses to renders as "0", so the database operator
			// would be handed a volume request of nothing at all.
			name: "storage size of zero violates Pattern",
			object: func() client.Object {
				spec := minimalStackSpec()
				size := "0Gi"
				spec.Database.StorageSize = &size
				return newPaymentStack(spec)
			},
		},
		{
			// The same zero, spelled so that a pattern anchored only on the
			// unit would let it through. "0Gi" and "00Gi" both parse to a
			// quantity that renders as "0", so closing one spelling and not
			// the other closes nothing; this is the case that pins the
			// leading-digit half of the pattern rather than its unit half.
			name: "storage size with a leading zero violates Pattern",
			object: func() client.Object {
				spec := minimalStackSpec()
				size := "00Gi"
				spec.Database.StorageSize = &size
				return newPaymentStack(spec)
			},
		},
		{
			// MaxLength, not Pattern, is the rule under test here: 32 nines
			// followed by a unit satisfies the pattern in full, and the
			// quantity it parses to saturates at 9223372036854775807 rather
			// than failing, so a length bound is the only thing standing
			// between this spec and a volume request nobody asked for. No
			// wantMessage is asserted because the apiserver's "too long"
			// wording is version-dependent; the guard holds regardless,
			// since dropping MaxLength makes the create SUCCEED and the
			// assertion below is that it is rejected at all.
			name: "storage size long enough to saturate the quantity violates MaxLength",
			object: func() client.Object {
				spec := minimalStackSpec()
				size := strings.Repeat("9", 32) + "Gi"
				spec.Database.StorageSize = &size
				return newPaymentStack(spec)
			},
		},
		{
			// The doubled dash is the child-name separator (childName in
			// internal/controller), so a suffix carrying one is a suffix that can
			// straddle the joint: stack "payments--eu" with app "api" and stack
			// "payments" with app "eu--api" compose to the same child name, and
			// nothing downstream can tell them apart. The separator is only a
			// separator because this row is rejected here.
			name: "app name containing a doubled dash violates Pattern",
			object: func() client.Object {
				spec := minimalStackSpec()
				spec.Apps[0].Name = "eu--api"
				return newPaymentStack(spec)
			},
		},
		{
			// The same rule on the messaging side. A doubled dash is legal in a
			// Kafka topic name and legal in a DNS subdomain; it is bosun's naming
			// rule, not Kubernetes', that cannot survive it.
			name: "topic name containing a doubled dash violates Pattern",
			object: func() client.Object {
				spec := minimalStackSpec()
				spec.Messaging.Topics[0].Name = "eu--orders"
				return newPaymentStack(spec)
			},
		},
		{
			// Not a bosun rule at all — this is the API server's own DNS-1123
			// name validation, asserted because childName's injectivity argument
			// rests on it: the stack's name is the left operand of the joint, and
			// the argument that no doubled dash can straddle the joint holds only
			// because that operand ends in an alphanumeric. A stack named
			// "payments-" plus app "api" would compose "payments---api", where
			// the separator is no longer locatable. Nothing in this repo enforces
			// that premise, so it is measured rather than assumed.
			name: "stack name ending in a dash is rejected by the API server",
			object: func() client.Object {
				return &platformv1alpha1.PaymentStack{
					ObjectMeta: metav1.ObjectMeta{Name: "payments-", Namespace: testNamespace},
					Spec:       minimalStackSpec(),
				}
			},
		},
		{
			// Two apps with one name would collide on the object name derived
			// from it, so the second entry would silently overwrite the first
			// instead of adding anything.
			name: "duplicate app names violate the uniqueness rule",
			object: func() client.Object {
				spec := minimalStackSpec()
				spec.Apps = append(spec.Apps, platformv1alpha1.PaymentStackApp{
					Name:  spec.Apps[0].Name,
					Image: "nginx:1.28",
				})
				return newPaymentStack(spec)
			},
			wantMessage: "app names must be unique within the stack",
		},
		{
			// Same collision on the messaging side, with the same consequence:
			// one topic object where the spec asked for two.
			name: "duplicate topic names violate the uniqueness rule",
			object: func() client.Object {
				spec := minimalStackSpec()
				spec.Messaging.Topics = append(spec.Messaging.Topics, platformv1alpha1.PaymentStackTopic{
					Name: spec.Messaging.Topics[0].Name,
				})
				return newPaymentStack(spec)
			},
			wantMessage: "topic names must be unique within the stack",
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
			if tc.wantMessage != "" && !strings.Contains(err.Error(), tc.wantMessage) {
				t.Errorf("create error = %v, want it to mention %q", err, tc.wantMessage)
			}
		})
	}
}

// The uniqueness rules, the tightened size pattern and the doubled-dash ban are
// all written as "everything except", so each needs a case proving it does not
// over-reject the ordinary spec it was meant to leave alone.
func TestPaymentStackAcceptsSpecsTheSchemaAllows(t *testing.T) {
	tests := []struct {
		name string
		spec func() platformv1alpha1.PaymentStackSpec
	}{
		{
			name: "distinct app names",
			spec: func() platformv1alpha1.PaymentStackSpec {
				spec := minimalStackSpec()
				spec.Apps = append(spec.Apps, platformv1alpha1.PaymentStackApp{
					Name:  "ledger",
					Image: "nginx:1.28",
				})
				return spec
			},
		},
		{
			name: "distinct topic names",
			spec: func() platformv1alpha1.PaymentStackSpec {
				spec := minimalStackSpec()
				spec.Messaging.Topics = append(spec.Messaging.Topics,
					platformv1alpha1.PaymentStackTopic{Name: "payment.captured"})
				return spec
			},
		},
		{
			// The pattern that bans a doubled dash has to keep allowing a single
			// one: a hyphenated app name and a hyphenated topic suffix are the
			// ordinary spelling, and minimalStackSpec's "checkout" and
			// "payment.authorized" contain no dash at all, so without this row
			// the ban is unmeasured on the accepting side.
			name: "single-dash names in an app and a topic",
			spec: func() platformv1alpha1.PaymentStackSpec {
				spec := minimalStackSpec()
				spec.Apps[0].Name = "eu-api"
				spec.Messaging.Topics[0].Name = "payment.authorized-v2"
				return spec
			},
		},
		{
			name: "an explicit storage size",
			spec: func() platformv1alpha1.PaymentStackSpec {
				spec := minimalStackSpec()
				size := "10Gi"
				spec.Database.StorageSize = &size
				return spec
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// createAndReadStack fails the test on a rejected create, which is
			// the whole assertion here; reading it back also proves the server
			// stored the spec rather than pruning part of it.
			createAndReadStack(t.Context(), t, tc.spec())
		})
	}
}

func paymentStackWithoutMessaging() client.Object {
	stack := &unstructured.Unstructured{}
	stack.SetGroupVersionKind(platformv1alpha1.GroupVersion.WithKind("PaymentStack"))
	stack.SetNamespace(testNamespace)
	stack.SetGenerateName("bosun-test-")
	stack.Object["spec"] = map[string]any{
		"apps":     []any{map[string]any{"name": "checkout", "image": "nginx:1.27"}},
		"database": map[string]any{},
	}
	return stack
}
