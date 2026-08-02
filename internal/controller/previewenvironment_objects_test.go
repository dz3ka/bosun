package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// samplePreviewEnvironmentUID is what the child's owner reference is actually
// resolved by; the golden document below quotes it, so it is a constant rather
// than a literal repeated in two places.
const samplePreviewEnvironmentUID = "3f8b21c4-9d07-4e6a-b512-6ac83f0d9e77"

// samplePreviewEnvironmentCreated is the creation timestamp every case below
// counts from. It carries a non-zero second so that a TTL arithmetic bug that
// truncated to the minute could not pass by coincidence.
var samplePreviewEnvironmentCreated = time.Date(2026, 8, 2, 10, 30, 17, 0, time.UTC)

// samplePreviewEnvironment returns an environment shaped like one read back from
// the API server: every optional field populated, because the CRD defaults them
// all server-side and the functions under test dereference those pointers
// without a nil check. Generation is deliberately neither 0 nor 1 so that a
// condition carrying the wrong ObservedGeneration cannot pass by coincidence.
func samplePreviewEnvironment() *platformv1alpha1.PreviewEnvironment {
	return &platformv1alpha1.PreviewEnvironment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pr-42",
			Namespace:         "previews",
			Generation:        5,
			UID:               samplePreviewEnvironmentUID,
			CreationTimestamp: metav1.NewTime(samplePreviewEnvironmentCreated),
		},
		Spec: platformv1alpha1.PreviewEnvironmentSpec{
			TTLMinutes: int32Ptr(60),
			Template:   samplePreviewTemplate(),
		},
	}
}

// samplePreviewTemplate is a PaymentStackSpec small enough to quote in full in
// the golden document below — one app, one topic — while still exercising every
// block a template has.
func samplePreviewTemplate() platformv1alpha1.PaymentStackSpec {
	return platformv1alpha1.PaymentStackSpec{
		Apps: []platformv1alpha1.PaymentStackApp{
			{Name: "checkout", Image: "nginx:1.27", Replicas: int32Ptr(2), Port: int32Ptr(9090)},
		},
		Database: platformv1alpha1.PaymentStackDatabase{
			Instances:   int32Ptr(1),
			StorageSize: stringPtr("5Gi"),
		},
		Messaging: platformv1alpha1.PaymentStackMessaging{
			ClusterRef: "previews-cluster",
			Topics: []platformv1alpha1.PaymentStackTopic{
				{Name: "payment.authorized", Partitions: int32Ptr(3), ReplicationFactor: int32Ptr(1)},
			},
		},
	}
}

// The third controller must not share a field manager with either of the first
// two. A managedFields entry is cluster-global and its manager name is
// effectively immutable (ADR-0013), so a name copied from a sibling would make
// two controllers' claims indistinguishable on any object both ever touch — and
// could not be separated afterwards without stranding every entry already
// recorded.
func TestTheThreeControllersUseDistinctFieldManagers(t *testing.T) {
	managers := map[string]string{
		"managedapp":         fieldManager,
		"paymentstack":       paymentStackFieldManager,
		"previewenvironment": previewEnvironmentFieldManager,
	}

	seen := make(map[string]string, len(managers))
	for controller, manager := range managers {
		if other, collided := seen[manager]; collided {
			t.Errorf("the %s and %s controllers both use field manager %q, want distinct names",
				other, controller, manager)
		}
		seen[manager] = controller
	}
}

// The expiry is derived from two fields the API server already stores, and
// recomputed on every call. The last two rows are the property that decision was
// made for: editing ttlMinutes on an existing environment moves the deadline,
// in both directions, with no other field touched. A stamped expiry would answer
// with whatever the TTL was when it was written, and the operator would collect
// an environment whose spec says it has hours left.
func TestExpiresAt(t *testing.T) {
	tests := []struct {
		name       string
		ttlMinutes int32
		created    time.Time
		want       time.Time
	}{
		{
			name:       "the default hour",
			ttlMinutes: 60,
			created:    samplePreviewEnvironmentCreated,
			want:       samplePreviewEnvironmentCreated.Add(time.Hour),
		},
		{
			name:       "the schema minimum",
			ttlMinutes: 1,
			created:    samplePreviewEnvironmentCreated,
			want:       samplePreviewEnvironmentCreated.Add(time.Minute),
		},
		{
			name:       "the schema maximum, a week",
			ttlMinutes: 10080,
			created:    samplePreviewEnvironmentCreated,
			want:       samplePreviewEnvironmentCreated.Add(7 * 24 * time.Hour),
		},
		{
			// The seconds in the creation timestamp survive: the deadline is an
			// instant, not a rounded minute.
			name:       "an odd creation second is carried through",
			ttlMinutes: 90,
			created:    time.Date(2026, 8, 2, 23, 59, 43, 0, time.UTC),
			want:       time.Date(2026, 8, 3, 1, 29, 43, 0, time.UTC),
		},
		{
			name:       "an edited ttlMinutes moves the deadline out",
			ttlMinutes: 120,
			created:    samplePreviewEnvironmentCreated,
			want:       samplePreviewEnvironmentCreated.Add(2 * time.Hour),
		},
		{
			name:       "an edited ttlMinutes moves the deadline in",
			ttlMinutes: 30,
			created:    samplePreviewEnvironmentCreated,
			want:       samplePreviewEnvironmentCreated.Add(30 * time.Minute),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := samplePreviewEnvironment()
			env.CreationTimestamp = metav1.NewTime(tc.created)
			env.Spec.TTLMinutes = int32Ptr(tc.ttlMinutes)

			if got := expiresAt(env); !got.Equal(tc.want) {
				t.Errorf("expiresAt() = %s, want %s", got.Format(time.RFC3339), tc.want.Format(time.RFC3339))
			}
		})
	}
}

// Editing the TTL on one environment must move that environment's deadline —
// the same object, read twice, answering differently because its spec changed.
// The table above varies the spec before the first call; this varies it between
// two calls, which is the shape a stamped expiry would actually get wrong.
func TestExpiresAtIsRecomputedAfterATTLEdit(t *testing.T) {
	env := samplePreviewEnvironment()

	before := expiresAt(env)
	env.Spec.TTLMinutes = int32Ptr(180)
	after := expiresAt(env)

	if want := before.Add(2 * time.Hour); !after.Equal(want) {
		t.Errorf("expiresAt() after editing ttlMinutes 60 -> 180 = %s, want %s",
			after.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

// The expiry boundary is expressed here exactly as the reconciler expresses it —
// `expiresAt(env).Sub(now) <= 0`, one subtraction against one instant per pass.
// There is no hasExpired or remainingTTL helper to test: both were one-line
// wrappers over this subtraction, and a wrapper that only ever has one caller
// hides which side of the boundary "exactly at" falls on. It falls on expired:
// the TTL is a length of time the environment is entitled to, so the instant it
// runs out is the first instant it is no longer entitled to.
func TestTheExpiryBoundary(t *testing.T) {
	env := samplePreviewEnvironment()
	deadline := samplePreviewEnvironmentCreated.Add(time.Hour)

	tests := []struct {
		name        string
		now         time.Time
		wantExpired bool
	}{
		{name: "a whole TTL before the deadline", now: samplePreviewEnvironmentCreated, wantExpired: false},
		{name: "one second before the deadline", now: deadline.Add(-time.Second), wantExpired: false},
		{name: "exactly at the deadline", now: deadline, wantExpired: true},
		{name: "one second after the deadline", now: deadline.Add(time.Second), wantExpired: true},
		{name: "long after the deadline", now: deadline.Add(72 * time.Hour), wantExpired: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			remaining := expiresAt(env).Sub(tc.now)

			if expired := remaining <= 0; expired != tc.wantExpired {
				t.Errorf("expiresAt(env).Sub(%s) = %s, so expired = %t, want %t",
					tc.now.Format(time.RFC3339), remaining, expired, tc.wantExpired)
			}
		})
	}
}

// previewStackName is the whole of the naming contract, so the two properties
// teardown depends on are stated directly rather than inferred from the golden
// document below: the composed shape, and injectivity — two environments whose
// names differ never derive one child name, which is what keeps a recomputed name
// from finding somebody else's stack.
func TestPreviewStackNameIsDerivedAndInjective(t *testing.T) {
	names := []string{"pr-42", "payments", "payments-eu", "a", "pr-42-stack", "x--y"}

	derived := make(map[string]string, len(names))
	for _, name := range names {
		env := samplePreviewEnvironment()
		env.Name = name

		got := previewStackName(env)
		if want := name + "--stack"; got != want {
			t.Errorf("previewStackName(%q) = %q, want %q", name, got, want)
		}
		// The collision this exists to prevent, stated as itself: the child never
		// takes the name of the environment that owns it, so a PreviewEnvironment
		// called "payments" cannot apply over the PaymentStack "payments" that
		// ArgoCD delivers into the same namespace.
		if got == name {
			t.Errorf("previewStackName(%q) = %q, want a name distinct from the environment's own", name, got)
		}
		if other, collided := derived[got]; collided {
			t.Errorf("environments %q and %q both derive the child name %q, want the rule injective",
				other, name, got)
		}
		derived[got] = name
	}
}

// The child's name is derived — the environment's own name, ADR-0024's doubled
// dash, and "stack" — and both the metadata.name and the app.kubernetes.io/name
// label carry the derived form, while the owner reference carries the undecorated
// one because that names the owner rather than the child. The whole document is
// asserted rather than a handful of fields, because under server-side apply an
// *absent* field is half the claim and only a full-document check fails on one
// that appeared.
func TestDesiredPaymentStackClaimsExactlyItsOwnFields(t *testing.T) {
	want := `{
		"kind": "PaymentStack",
		"apiVersion": "platform.bosun.dev/v1alpha1",
		"metadata": {
			"name": "pr-42--stack",
			"namespace": "previews",
			"labels": {
				"app.kubernetes.io/name": "pr-42--stack",
				"app.kubernetes.io/managed-by": "bosun"
			},
			"ownerReferences": [{
				"apiVersion": "platform.bosun.dev/v1alpha1",
				"kind": "PreviewEnvironment",
				"name": "pr-42",
				"uid": "` + samplePreviewEnvironmentUID + `",
				"controller": true,
				"blockOwnerDeletion": true
			}]
		},
		"spec": {
			"apps": [{
				"name": "checkout",
				"image": "nginx:1.27",
				"replicas": 2,
				"port": 9090
			}],
			"database": {
				"instances": 1,
				"storageSize": "5Gi"
			},
			"messaging": {
				"clusterRef": "previews-cluster",
				"topics": [{
					"name": "payment.authorized",
					"partitions": 3,
					"replicationFactor": 1
				}]
			}
		}
	}`

	checkAppliedFields(t, desiredPaymentStack(samplePreviewEnvironment()), want)
}

// The builder must not hand out pointers into the environment it read, or a
// caller mutating the child would silently rewrite the CR it came from — the
// same property the PaymentStack builders hold, and one an assignment of the
// template struct would quietly lose, since PaymentStackSpec is full of slices
// and pointers.
func TestDesiredPaymentStackSharesNoPointersWithTheEnvironment(t *testing.T) {
	env := samplePreviewEnvironment()
	stack := desiredPaymentStack(env)

	stack.Spec.Apps[0].Name = "rewritten"
	*stack.Spec.Database.Instances = 99

	if env.Spec.Template.Apps[0].Name != "checkout" {
		t.Errorf("template app name = %q after mutating the child, want %q unchanged",
			env.Spec.Template.Apps[0].Name, "checkout")
	}
	if *env.Spec.Template.Database.Instances != 1 {
		t.Errorf("template database instances = %d after mutating the child, want 1 unchanged",
			*env.Spec.Template.Database.Instances)
	}
}

func TestDerivePreviewEnvironmentConditions(t *testing.T) {
	env := samplePreviewEnvironment()

	tests := []struct {
		name                string
		stackConditions     []metav1.Condition
		ensureErr           error
		wantReady           metav1.ConditionStatus
		wantReadyReason     string
		wantProgressing     metav1.ConditionStatus
		wantProgressReason  string
		wantMessageContains string
	}{
		{
			name:            "the child stack is ready",
			stackConditions: readyConditions(),
			wantReady:       metav1.ConditionTrue,
			wantReadyReason: reasonAvailable,
			wantProgressing: metav1.ConditionFalse,
			// The expiry is quoted as an absolute instant, never as a countdown:
			// creation 10:30:17Z plus the default 60 minutes.
			wantProgressReason:  reasonAvailable,
			wantMessageContains: "2026-08-02T11:30:17Z",
		},
		{
			name:                "the child stack reports Ready=False",
			stackConditions:     notReadyConditions(),
			wantReady:           metav1.ConditionFalse,
			wantReadyReason:     reasonChildNotReady,
			wantProgressing:     metav1.ConditionTrue,
			wantProgressReason:  reasonChildNotReady,
			wantMessageContains: "is not ready",
		},
		{
			// A nil slice is "the child said nothing" — it has not been read yet,
			// or it has no status. That is not ready, which is the honest reading
			// of "nothing has told us it works", and it is worded differently from
			// Ready=False because a stack reporting False has an operator working
			// on it and a stack reporting nothing may have none.
			name:                "the child stack reports nothing",
			stackConditions:     nil,
			wantReady:           metav1.ConditionFalse,
			wantReadyReason:     reasonChildNotReady,
			wantProgressing:     metav1.ConditionTrue,
			wantProgressReason:  reasonChildNotReady,
			wantMessageContains: "reports no Ready condition",
		},
		{
			// Nothing is converging when the write that starts the convergence is
			// what failed, so Progressing is False here and only here.
			name:                "the child stack could not be ensured",
			stackConditions:     readyConditions(),
			ensureErr:           errors.New("apply the PaymentStack: connection refused"),
			wantReady:           metav1.ConditionFalse,
			wantReadyReason:     reasonReconcileFailed,
			wantProgressing:     metav1.ConditionFalse,
			wantProgressReason:  reasonReconcileFailed,
			wantMessageContains: "connection refused",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := derivePreviewEnvironmentConditions(env, tc.stackConditions, tc.ensureErr)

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
			if len(got) != 2 {
				// ADR-0010 caps the condition types at two; a third would be a
				// vocabulary this operator's clients were never told about.
				t.Errorf("derived %d conditions, want exactly 2", len(got))
			}
			for _, condition := range got {
				if condition.ObservedGeneration != env.Generation {
					t.Errorf("%s observedGeneration = %d, want %d",
						condition.Type, condition.ObservedGeneration, env.Generation)
				}
			}
			if !strings.Contains(ready.Message, tc.wantMessageContains) {
				t.Errorf("Ready message = %q, want it to contain %q", ready.Message, tc.wantMessageContains)
			}
		})
	}
}

// Expiry is narrated with an event and nothing else: an expired environment is
// deleted, and a condition on a deleted object has nobody left to read it
// (ADR-0019 already forbids a status write while a CR is terminating). So no
// condition this function derives may carry the reason — nor may it become a
// third condition type, which ADR-0010 caps at two.
func TestExpiredIsAnEventReasonAndNeverACondition(t *testing.T) {
	env := samplePreviewEnvironment()

	cases := map[string][]metav1.Condition{
		"ready":     derivePreviewEnvironmentConditions(env, readyConditions(), nil),
		"not ready": derivePreviewEnvironmentConditions(env, notReadyConditions(), nil),
		"silent":    derivePreviewEnvironmentConditions(env, nil, nil),
		"failed":    derivePreviewEnvironmentConditions(env, nil, errors.New("boom")),
	}
	for name, conditions := range cases {
		for _, condition := range conditions {
			if condition.Reason == reasonExpired {
				t.Errorf("the %s case derived a condition with reason %q, want it used only as an event reason",
					name, reasonExpired)
			}
			if condition.Type == reasonExpired {
				t.Errorf("the %s case derived a %q condition type, want only Ready and Progressing",
					name, reasonExpired)
			}
		}
	}
}
