//go:build chaos

// The scenarios about the two kinds the ManagedApp controller Owns(): what the
// cluster does when one of them is deleted out from under the operator, and what
// it does when another manager claims a field of one.
//
// All three are watch-driven by construction. Nothing here touches the
// ManagedApp after it is created, so its generation never moves and no
// resync-on-the-parent can explain a repair — the only thing that can enqueue a
// reconcile is the Owns() watch on the child (managedapp_controller.go's
// SetupWithManager). That is the half envtest cannot show: its suites either
// call Reconcile by hand or, in the single test that runs a manager, assert the
// recreation of an object no kubelet ever ran.
//
// They are subtests of one parent so that they share a manager. Restarting the
// operator between scenarios would be free isolation nobody needs — the cache is
// cluster-wide and newScenarioNamespace already separates them — and it would
// quietly make each scenario a cold-start test rather than a steady-state one.
package chaos

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// foreignFieldManager is the competing writer's identity: a service mesh, an
// autoscaler or a hand-run `kubectl apply --server-side` all look like this to
// the API server. Deliberately not one of the names the envtest suites use
// ("rogue-operator", "mesh-injector") — managedFields entries are cluster-global
// and a shared name would make a failure ambiguous about which tier wrote it.
const foreignFieldManager = "chaos-foreign"

func TestOwnedObjects(t *testing.T) {
	startManager(t)

	// S1. The headline claim of PRD F11, and the reason convergenceTimeout is two
	// minutes: an owned Deployment is deleted and the app is Ready again inside
	// one budget, on a cluster where "Ready" means a pod was scheduled, an image
	// was pulled and a container came up.
	t.Run("ADeletedDeploymentComesBack", func(t *testing.T) {
		ns := newScenarioNamespace(t)
		app := createChaosApp(t, ns, "selfheal", platformv1alpha1.ManagedAppSpec{
			Image:    workloadImage,
			Replicas: replicas(1),
		})
		waitAppReady(t, ns, app.Name, appReadyTimeout)

		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: ns}}
		original := uidOf(t, dep)

		// The clock starts here and covers both waits below, because the claim is
		// about recovery and not about either of its halves: a run that recreated
		// the Deployment in five seconds and then took three minutes to get a pod
		// running has not made the two-minute claim. time.Since is subtracted
		// rather than a fresh budget handed to the second wait for exactly that
		// reason; if the first wait has already spent it all, the second fails
		// immediately, which is the honest outcome.
		start := time.Now()
		if err := k8sClient.Delete(t.Context(), dep); err != nil {
			t.Fatalf("delete owned Deployment %s/%s: %v", ns, app.Name, err)
		}

		// Both halves in one condition on purpose. The UID is what says a *new*
		// object exists rather than the one the garbage collector has not finished
		// removing (the envtest suite's waitForDeployment makes the same
		// distinction), and availableReplicas is what says the replacement is
		// carrying real pods — a claim only a cluster with a kubelet can make.
		waitFor(t, convergenceTimeout, "the owned Deployment to be recreated and its replicas to be available",
			func(ctx context.Context) (bool, error) {
				var dep appsv1.Deployment
				if err := getObject(ctx, ns, app.Name, &dep); err != nil {
					return false, err
				}
				return dep.UID != "" && dep.UID != original && dep.Status.AvailableReplicas >= 1, nil
			})

		// And the operator says so. Note what this does *not* prove on its own:
		// deleting a child does not touch the parent's generation, so a Ready=True
		// left over from before the delete satisfies waitAppReady's shape too. The
		// wait above is what carries the self-heal claim; this one is the claim
		// that the operator's account of the world agrees with it once the dust
		// settles, which is what a user reads.
		waitAppReady(t, ns, app.Name, convergenceTimeout-time.Since(start))

		t.Logf("recovered from the Deployment delete in %s of the %s budget",
			time.Since(start).Round(time.Second), convergenceTimeout)
	})

	// S2. The same shape on the other owned kind, plus the invariant ADR-0013
	// spends a whole section on: a recreated Service has to come back with the
	// exclusive port claim intact, because a Service that comes back with two
	// ports fails validation on every reconcile after it, forever.
	t.Run("ADeletedServiceComesBack", func(t *testing.T) {
		ns := newScenarioNamespace(t)
		// A port that is not the CRD's default (8080), so that what the assertions
		// below match is the number this app asked for and not a number that would
		// be there anyway.
		const appPort int32 = 9090
		app := createChaosApp(t, ns, "selfheal", platformv1alpha1.ManagedAppSpec{
			Image:    workloadImage,
			Replicas: replicas(1),
			Port:     servicePort(appPort),
		})
		waitAppReady(t, ns, app.Name, appReadyTimeout)

		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: ns}}
		original := uidOf(t, svc)

		start := time.Now()
		if err := k8sClient.Delete(t.Context(), svc); err != nil {
			t.Fatalf("delete owned Service %s/%s: %v", ns, app.Name, err)
		}

		var recreated corev1.Service
		waitFor(t, convergenceTimeout, "the owned Service to be recreated",
			func(ctx context.Context) (bool, error) {
				var svc corev1.Service
				if err := getObject(ctx, ns, app.Name, &svc); err != nil {
					return false, err
				}
				if svc.UID == "" || svc.UID == original {
					return false, nil
				}
				recreated = svc
				return true, nil
			})

		// ADR-0013's claim, field by field, as desiredService writes it
		// (managedapp_objects.go): exactly one port entry — the exclusivity, and
		// the thing servicePortsNeedPrune exists to keep true — carrying the app's
		// port, TCP as the other half of the list-map key, a targetPort equal to
		// the port, and no name. Unnamed is not an omission: a second port would
		// make a name required on every entry, so an unnamed port is what makes a
		// foreign addition invalid at the source rather than merely undesirable.
		if len(recreated.Spec.Ports) != 1 {
			t.Fatalf("recreated Service has %d ports, want exactly 1 (ADR-0013's exclusive claim): %+v",
				len(recreated.Spec.Ports), recreated.Spec.Ports)
		}
		port := recreated.Spec.Ports[0]
		if port.Port != appPort {
			t.Errorf("recreated Service port = %d, want %d (the app's spec.port)", port.Port, appPort)
		}
		if port.Protocol != corev1.ProtocolTCP {
			t.Errorf("recreated Service port protocol = %q, want %q (half of the list-map key bosun claims)",
				port.Protocol, corev1.ProtocolTCP)
		}
		if port.TargetPort != intstr.FromInt32(appPort) {
			t.Errorf("recreated Service targetPort = %v, want %v", port.TargetPort, intstr.FromInt32(appPort))
		}
		if port.Name != "" {
			t.Errorf("recreated Service port name = %q, want it unnamed (ADR-0013: the claim is "+
				"self-enforcing only while bosun's port has no name)", port.Name)
		}

		// Ready is a real assertion here rather than a formality: the failure mode
		// ADR-0013 describes is a Service the operator can no longer apply, and a
		// reconcile that fails writes Ready=False with reason ReconcileFailed
		// (managedapp_objects.go), so a wedged Service surfaces exactly here.
		waitAppReady(t, ns, app.Name, convergenceTimeout-time.Since(start))

		t.Logf("recovered from the Service delete in %s of the %s budget",
			time.Since(start).Round(time.Second), convergenceTimeout)
	})

	// S3. Not a deletion but a competing owner: another apply manager takes
	// spec.replicas, and the operator has to take it back — the value *and* the
	// ownership record.
	//
	// internal/controller asserts the forced hand-back already
	// (TestReconcileForcesReplicasBackFromAForeignApplyManager), but it calls
	// Reconcile itself, so what it proves is that the apply forces when it runs.
	// Whether anything runs it is the open question, and it is the whole question:
	// a foreign apply changes the *child*, so nothing but the Owns() watch turns
	// it into a reconcile. Below, nobody calls Reconcile.
	t.Run("AForeignApplyLosesReplicas", func(t *testing.T) {
		ns := newScenarioNamespace(t)
		const desired int32 = 1
		app := createChaosApp(t, ns, "contested", platformv1alpha1.ManagedAppSpec{
			Image:    workloadImage,
			Replicas: replicas(desired),
		})
		waitAppReady(t, ns, app.Name, appReadyTimeout)

		foreign := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": appsv1.SchemeGroupVersion.String(),
			"kind":       "Deployment",
			"metadata": map[string]any{
				"name":      app.Name,
				"namespace": ns,
			},
			// int64, not int32: unstructured content is JSON-shaped, and any other
			// integer width panics runtime.DeepCopyJSON.
			"spec": map[string]any{"replicas": int64(5)},
		}}
		mutateAsForeignManager(t, foreign, foreignFieldManager)

		// The precondition is read out of the apply's own response — which the
		// client unmarshals back into foreign — and not out of a fresh Get. A Get
		// would be racing the operator: the watch fires on the write above, and a
		// correction that beat the read would make this fail for having worked. The
		// response is what the API server stored at the instant of the write, so
		// this is a claim about the request that cannot be overtaken.
		if got := replicasOf(t, foreign); got != 5 {
			t.Fatalf("Deployment replicas in the foreign apply's response = %d, want 5 "+
				"(the hijack did not happen, so nothing below is a hand-back)", got)
		}
		if !creditsReplicas(t, foreign, foreignFieldManager) {
			t.Fatalf("managedFields does not credit %q with .spec.replicas after its apply; "+
				"there is no ownership for the operator to take back", foreignFieldManager)
		}

		// (a) The value comes back, with nothing but the watch to bring it.
		waitFor(t, convergenceTimeout,
			fmt.Sprintf("spec.replicas to be forced back to %d after the foreign apply", desired),
			func(ctx context.Context) (bool, error) {
				var dep appsv1.Deployment
				if err := getObject(ctx, ns, app.Name, &dep); err != nil {
					return false, err
				}
				return dep.Spec.Replicas != nil && *dep.Spec.Replicas == desired, nil
			})

		// (b) And the ownership with it. Read once rather than polled: force takes
		// the field in the same apply request that sets the value, so if the value
		// is back and the credit is not gone, no later request will fix it — the
		// operator would have written the number without owning it, and the next
		// foreign apply would take it straight back. That is the difference between
		// a corrected value and a resolved conflict.
		var settled appsv1.Deployment
		if err := getObject(t.Context(), ns, app.Name, &settled); err != nil {
			t.Fatalf("read the Deployment back after the hand-back: %v", err)
		}
		if creditsReplicas(t, &settled, foreignFieldManager) {
			t.Errorf("managedFields still credits %q with .spec.replicas; the value was corrected "+
				"but the field was not taken back", foreignFieldManager)
		}
	})
}

// createChaosApp creates a ManagedApp and returns it. Every scenario starts with
// one, and the two lines it saves are not the point: the point is that the spec
// a scenario states is the whole spec, with no fixture defaults folded in behind
// it, because most of these assertions are about a number the spec named.
func createChaosApp(t *testing.T, ns, name string, spec platformv1alpha1.ManagedAppSpec) *platformv1alpha1.ManagedApp {
	t.Helper()

	app := &platformv1alpha1.ManagedApp{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       spec,
	}
	if err := k8sClient.Create(t.Context(), app); err != nil {
		t.Fatalf("create ManagedApp %s/%s: %v", ns, name, err)
	}
	return app
}

// getObject reads one of an app's owned objects, treating "not there yet" as an
// empty object rather than an error, so a caller polling for a recreation can
// return (false, nil) on the same code path it uses for "there, but not what we
// are waiting for".
//
// Every other error is returned, because waitFor stops on one: an object whose
// kind is not in the scheme, or a namespace that is terminating, will not become
// true by asking again.
func getObject(ctx context.Context, ns, name string, obj client.Object) error {
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// replicasOf reads spec.replicas out of an unstructured Deployment. It exists
// for the one place a scenario has to read a value back from an apply response
// rather than from a typed Get.
func replicasOf(t *testing.T, obj *unstructured.Unstructured) int64 {
	t.Helper()

	replicas, found, err := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	if err != nil {
		t.Fatalf("read spec.replicas from %s %s/%s: %v",
			obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}
	if !found {
		t.Fatalf("no spec.replicas in %s %s/%s", obj.GetKind(), obj.GetNamespace(), obj.GetName())
	}
	return replicas
}

// creditsReplicas reports whether the API server records fieldManager as an
// owner of .spec.replicas on obj.
//
// This is the assertion server-side apply is actually about, and it is not the
// same question as "what is the value". A value can be right while the field
// belongs to somebody else — that is precisely the state a non-forcing apply
// leaves behind after a conflict is silently swallowed, and the state the next
// foreign write turns straight back into drift.
//
// Every entry for the manager is examined, not just the Apply-operation one:
// structured-merge-diff keys managers by name *and* operation (ADR-0013), so a
// claim that a name owns nothing has to be a claim about all of its entries. The
// entry usually vanishes outright once its last field is taken, which this
// reports as "does not credit" without needing to know which of the two
// disappearances happened.
func creditsReplicas(t *testing.T, obj client.Object, fieldManager string) bool {
	t.Helper()

	for _, entry := range obj.GetManagedFields() {
		if entry.Manager != fieldManager || entry.FieldsV1 == nil {
			continue
		}

		// The wire form of a managed field set is nested JSON objects whose keys
		// are the field names prefixed with "f:" — {"f:spec":{"f:replicas":{}}}.
		// There is no exported Go type for it (FieldsV1 carries raw bytes), so it
		// is walked as decoded JSON, the way `kubectl get -o json` shows it.
		// GetRawBytes rather than the .Raw field it reads: direct access is
		// deprecated, because the representation behind it is a build-tagged
		// choice in apimachinery and no longer guaranteed to be that field.
		var fields map[string]any
		if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields); err != nil {
			t.Fatalf("decode the managedFields entry of %q on %s/%s: %v",
				fieldManager, obj.GetNamespace(), obj.GetName(), err)
		}

		spec, ok := fields["f:spec"].(map[string]any)
		if !ok {
			continue
		}
		if _, ok := spec["f:replicas"]; ok {
			return true
		}
	}
	return false
}

// servicePort is the same pointer-taking as replicas (chaos_test.go), named for
// the field it fills so that a call site reading `Port: servicePort(9090)` says
// which number it is stating.
func servicePort(n int32) *int32 { return &n }
