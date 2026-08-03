//go:build chaos

// The scenarios about the two children that are themselves custom resources
// (S4, S5): a PaymentStack's ManagedApp, and a PreviewEnvironment's
// PaymentStack. Both edges are watched — paymentstack_controller.go's
// Owns(&ManagedApp{}) and previewenvironment_controller.go's
// Owns(&PaymentStack{}) — so both deletions are supposed to be repaired by a
// watch event and nothing else, exactly like owned_objects_test.go's Deployment
// and Service.
//
// What makes them a separate file is that the repair goes one level further
// down. Deleting a stack's ManagedApp deletes everything that ManagedApp owned;
// deleting an environment's PaymentStack takes that stack's ManagedApps, its
// Cluster and its Topic with it, through two of bosun's own finalizers. The
// claim is therefore about a subtree coming back, not an object.
//
// # Why neither scenario waits for a PaymentStack to be Ready
//
// It never will be. deriveStackConditions (paymentstack_objects.go) folds the
// CNPG Cluster and every Topic into stack readiness, and no CloudNativePG or
// Redpanda operator runs anywhere in this repository — the vendored CRDs make
// those objects creatable and nothing reconciles them, so they never acquire a
// status. Every PaymentStack here is permanently Ready=False, Progressing=True,
// reason ChildNotReady, and a scenario that waited for Ready=True would time out
// against a correctly behaving operator.
//
// S4 asserts the *offender* instead, which is a stronger observable than the
// boolean would have been: ChildNotReady is one reason for every child kind, so
// which child the stack is blaming is a question only the message answers. In
// steady state the stack blames its Cluster, because that is the first child in
// the traversal order that never reports. Delete the app and the blame moves to
// the app; heal the app and it moves back to the Cluster. That round trip is
// what proves the stack noticed both halves — a Ready=False that never moved
// would prove nothing at all.
package chaos

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// The kinds the offender messages name. Restated here rather than imported for
// the reason the condition reasons are (harness_test.go): internal/controller's
// constants are unexported, and what a client matches on is the string the API
// server stored.
const (
	managedAppKindName = "ManagedApp"
	cnpgClusterKind    = "Cluster"
)

// The suffixes childName composes a stack's children out of, with ADR-0024's
// doubled dash. databaseChildSuffix is "db" in paymentstack_objects.go and the
// child's name is stack + "--" + suffix; previewStackChildSuffix is "stack" in
// previewenvironment_objects.go and previewStackName composes it the same way.
const (
	stackDatabaseSuffix = "db"
	previewStackSuffix  = "stack"
)

func TestOwnedCustomResources(t *testing.T) {
	startManager(t)

	// S4. A child ManagedApp deleted out from under a live PaymentStack. The
	// recreation is the visible half; the assertion that matters is the offender
	// round trip described in the file comment above, because it is the only thing
	// that shows the *stack* reacting rather than the ManagedApp controller
	// rebuilding an object somebody else recreated.
	t.Run("ADeletedManagedAppComesBackUnderItsStack", func(t *testing.T) {
		ns := newScenarioNamespace(t)

		const stackName = "stack"
		const appName = "api"
		childApp := stackName + "--" + appName
		childDatabase := stackName + "--" + stackDatabaseSuffix

		stack := &platformv1alpha1.PaymentStack{
			ObjectMeta: metav1.ObjectMeta{Name: stackName, Namespace: ns},
			Spec: platformv1alpha1.PaymentStackSpec{
				Apps: []platformv1alpha1.PaymentStackApp{
					{Name: appName, Image: workloadImage, Replicas: replicas(1)},
				},
				// The topic is here because the API requires at least one, not
				// because anything below asserts on it: nothing reconciles a Topic in
				// this cluster, so it is one more child that will never report — and
				// it sits *after* the database in the offender traversal, so it can
				// never become the offender the assertions below steer by.
				Messaging: platformv1alpha1.PaymentStackMessaging{
					ClusterRef: "redpanda",
					Topics:     []platformv1alpha1.PaymentStackTopic{{Name: "payments"}},
				},
			},
		}
		if err := k8sClient.Create(t.Context(), stack); err != nil {
			t.Fatalf("create PaymentStack %s/%s: %v", ns, stackName, err)
		}

		waitAppReady(t, ns, childApp, appReadyTimeout)

		// The precondition, and the baseline the assertions below are a departure
		// from: with the app healthy, the first child that cannot report is the
		// Cluster, and the stack says so. Waited for rather than read once, because
		// the app going Ready and the stack's status catching up are two writes by
		// two controllers and the second trails the first.
		waitForStackOffender(t, ns, stackName, cnpgClusterKind, childDatabase, convergenceTimeout)

		app := &platformv1alpha1.ManagedApp{ObjectMeta: metav1.ObjectMeta{Name: childApp, Namespace: ns}}
		original := uidOf(t, app)

		// One clock for the whole recovery, subtracted from at each step, on
		// owned_objects_test.go's reasoning: the claim is about the round trip and
		// not about whichever of its four steps happens to be slow.
		start := time.Now()
		if err := k8sClient.Delete(t.Context(), app); err != nil {
			t.Fatalf("delete child ManagedApp %s/%s: %v", ns, childApp, err)
		}

		// (a) The stack notices. Not instant, and the delay is the interesting part:
		// the ManagedApp carries bosun's finalizer, so the DELETE only starts a
		// teardown, and until it finishes the stack keeps re-applying a terminating
		// object that still reports Ready=True from before. The blame moves when the
		// object is really gone and the pass after it re-creates one with no status.
		waitForStackOffender(t, ns, stackName, managedAppKindName, childApp,
			childCRRecoveryTimeout-time.Since(start))

		// (b) And a genuinely new object is there. The UID is the whole point: the
		// name is back the moment the stack applies over the terminating object, and
		// a name is not an object (harness_test.go's uidOf).
		waitFor(t, childCRRecoveryTimeout-time.Since(start),
			fmt.Sprintf("the child ManagedApp %s/%s to be recreated", ns, childApp),
			func(ctx context.Context) (bool, error) {
				var app platformv1alpha1.ManagedApp
				if err := getObject(ctx, ns, childApp, &app); err != nil {
					return false, err
				}
				return app.UID != "" && app.UID != original && app.DeletionTimestamp.IsZero(), nil
			})

		// (c) The subtree under it is rebuilt too — Ready here means a Deployment
		// was recreated, a pod was scheduled and its replicas came back.
		waitAppReady(t, ns, childApp, childCRRecoveryTimeout-time.Since(start))

		// (d) And the blame goes back where it started. This is the assertion the
		// scenario exists for: the stack is Ready=False at both ends, and only the
		// offender says whether the thing holding it back is the app that was
		// deleted or the Cluster that was never going to report.
		waitForStackOffender(t, ns, stackName, cnpgClusterKind, childDatabase,
			childCRRecoveryTimeout-time.Since(start))

		t.Logf("the stack's offender moved to %s and back to %s in %s of the %s budget",
			childApp, childDatabase, time.Since(start).Round(time.Second), childCRRecoveryTimeout)
	})

	// S5. A child PaymentStack deleted out from under a PreviewEnvironment: the
	// same edge one level up, and the deepest cascade this suite provokes — the
	// stack's own finalizer tears down its ManagedApps, its Cluster and its Topic
	// before the environment can put a new stack in their place.
	t.Run("ADeletedPaymentStackComesBackUnderItsEnvironment", func(t *testing.T) {
		ns := newScenarioNamespace(t)

		const envName = "preview"
		childStack := envName + "--" + previewStackSuffix

		env := &platformv1alpha1.PreviewEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: envName, Namespace: ns},
			Spec: platformv1alpha1.PreviewEnvironmentSpec{
				TTLMinutes: ttlMinutes(previewTTLMinutes),
				Template: platformv1alpha1.PaymentStackSpec{
					Apps: []platformv1alpha1.PaymentStackApp{
						{Name: "api", Image: workloadImage, Replicas: replicas(1)},
					},
					Messaging: platformv1alpha1.PaymentStackMessaging{
						ClusterRef: "redpanda",
						Topics:     []platformv1alpha1.PaymentStackTopic{{Name: "payments"}},
					},
				},
			},
		}
		if err := k8sClient.Create(t.Context(), env); err != nil {
			t.Fatalf("create PreviewEnvironment %s/%s: %v", ns, envName, err)
		}
		envUID := uidOf(t, env)

		stack := &platformv1alpha1.PaymentStack{ObjectMeta: metav1.ObjectMeta{Name: childStack, Namespace: ns}}
		waitFor(t, convergenceTimeout, fmt.Sprintf("the child PaymentStack %s/%s to be created", ns, childStack),
			func(ctx context.Context) (bool, error) {
				var stack platformv1alpha1.PaymentStack
				if err := getObject(ctx, ns, childStack, &stack); err != nil {
					return false, err
				}
				return stack.UID != "", nil
			})
		original := uidOf(t, stack)

		start := time.Now()
		if err := k8sClient.Delete(t.Context(), stack); err != nil {
			t.Fatalf("delete child PaymentStack %s/%s: %v", ns, childStack, err)
		}

		var recreated platformv1alpha1.PaymentStack
		waitFor(t, childCRRecoveryTimeout,
			fmt.Sprintf("the child PaymentStack %s/%s to be recreated", ns, childStack),
			func(ctx context.Context) (bool, error) {
				var stack platformv1alpha1.PaymentStack
				if err := getObject(ctx, ns, childStack, &stack); err != nil {
					return false, err
				}
				// Terminating is excluded explicitly: the environment applies over the
				// dying stack long before the garbage collector is finished with it,
				// and that patch restores the name without restoring the object.
				if stack.UID == "" || stack.UID == original || !stack.DeletionTimestamp.IsZero() {
					return false, nil
				}
				recreated = stack
				return true, nil
			})

		// The owner reference is the assertion, not a formality. A recreated child
		// whose controller reference was missing or stale would look perfectly
		// healthy and be an orphan: the garbage collector resolves owners by UID, so
		// the environment's own deletion — or its TTL expiring — would leave this
		// stack, its ManagedApps, its Cluster and its PVC behind for ever. That is
		// the leak previewenvironment_objects.go's whole naming argument is about.
		owner := metav1.GetControllerOf(&recreated)
		switch {
		case owner == nil:
			t.Fatalf("the recreated PaymentStack %s/%s has no controller owner reference; it is an orphan "+
				"that no environment deletion will ever collect: %+v", ns, childStack, recreated.OwnerReferences)
		case owner.Kind != "PreviewEnvironment" || owner.Name != envName:
			t.Errorf("the recreated PaymentStack %s/%s is controlled by %s/%s, want PreviewEnvironment/%s",
				ns, childStack, owner.Kind, owner.Name, envName)
		case owner.UID != envUID:
			t.Errorf("the recreated PaymentStack %s/%s names owner UID %s, want %s (the name is right and the "+
				"UID is stale, so the reference resolves to nothing)", ns, childStack, owner.UID, envUID)
		}
		if owner != nil && owner.APIVersion != platformv1alpha1.SchemeGroupVersion.String() {
			t.Errorf("the recreated PaymentStack %s/%s names owner apiVersion %q, want %q",
				ns, childStack, owner.APIVersion, platformv1alpha1.SchemeGroupVersion.String())
		}

		t.Logf("the child PaymentStack was recreated under its environment in %s of the %s budget",
			time.Since(start).Round(time.Second), childCRRecoveryTimeout)
	})
}

// previewTTLMinutes is the S5 environment's lifetime, and it is a fixture value
// rather than a suite budget, which is why it lives here and not beside the
// timeouts in harness_test.go.
//
// It is stated rather than left to the CRD's default (60) because the number is
// load-bearing in one direction: the environment controller's only RequeueAfter
// is its TTL expiry, and an expired environment deletes itself and everything
// under it. A TTL that ran out mid-scenario would tear down the very stack the
// assertions are waiting for, and the failure would read as a child that was
// never recreated. An hour against a three-minute budget is not a fine margin
// being cut, it is a lifetime long enough that expiry is not part of this
// scenario at all.
const previewTTLMinutes int32 = 60

// ttlMinutes is the same pointer-taking as replicas (chaos_test.go), named for
// the field it fills.
func ttlMinutes(n int32) *int32 { return &n }

// waitForStackOffender waits until the PaymentStack's ChildNotReady message
// names this child as the one holding it back.
//
// The empty string — the stack is Ready, or it failed for a reason of its own,
// or it has no status yet — is "not yet" rather than an error, because every
// caller here is waiting for a transition and all three of those are states the
// stack passes through on its way somewhere.
func waitForStackOffender(t *testing.T, ns, stack, kind, child string, timeout time.Duration) {
	t.Helper()

	waitFor(t, timeout,
		fmt.Sprintf("PaymentStack %s/%s to name %s %s as the child holding it back", ns, stack, kind, child),
		func(context.Context) (bool, error) {
			return offenderNames(stackOffender(t, ns, stack), kind, child), nil
		})
}

// offenderNames reports whether a stack's ChildNotReady message is about this
// child.
//
// Matched on the kind and the name and not on the whole sentence, because
// childNotReadyMessage (paymentstack_objects.go) has two wordings — "reports no
// Ready condition" for a child with no status at all, "is not ready" for one
// reporting Ready=False — and a child moves between them as it converges. Which
// of the two a poll happened to land on is not something these scenarios claim
// anything about; *which child* is, and that is the prefix.
func offenderNames(message, kind, child string) bool {
	return strings.HasPrefix(message, kind+" "+child+" ")
}
