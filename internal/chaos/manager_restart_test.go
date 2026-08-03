//go:build chaos

// The two scenarios whose subject is the operator's own process rather than the
// cluster's contents (S7, S8): an owned Deployment deleted with the manager
// being SIGKILLed at the same moment, and one deleted while it is not running at
// all.
//
// They are a file of their own, and not subtests of TestOwnedObjects, because
// they falsify that file's premise. Its scenarios share one manager on purpose —
// "restarting the operator between scenarios would be free isolation nobody
// needs" — and are watch-driven by construction. These two kill the manager on
// purpose, and S8 is specifically *not* watch-driven. Folding them in would have
// meant rewriting that header to say the opposite of what it says.
//
// # How the manager is owned here
//
// startManager binds the process's teardown to the test that called it, so the
// parent below owns one *managerProcess for the whole of TestManagerRestart and
// both subtests operate on that same value. restart lands in the receiver rather
// than returning a new one, which is what makes that possible: whatever a
// subtest did to the process, the parent's t.Cleanup kills whatever is running
// when the parent ends. Both subtests therefore *finish* with a live manager,
// which is the state every other test in this package assumes on entry — the
// suite's other top-level tests start managers of their own, and a scenario that
// left a corpse behind would break the next one's port bind rather than its own
// assertions.
//
// The one window where no manager is running at all is inside S8, between its
// kill and its restart. runningManager is nil for exactly that window (kill
// clears it), which is why nothing in it goes through waitFor: waitFor's folded
// liveness check treats nil as "nobody is watching, carry on", and a scenario
// that polled through its own deliberate outage would be asking a question with
// no operator to answer it.
//
// # Why two scenarios and not one
//
// S1 (owned_objects_test.go) already proves a delete is repaired by the watch.
// S8 removes the watch: the delete happens with nothing running, so no event is
// ever delivered to anyone, and the only thing that can notice is the informer's
// initial LIST when the manager comes back. That path does not exist in envtest,
// where every suite either calls Reconcile by hand or starts a manager before
// the damage. S7 is the same repair with the crash landing *during* it rather
// than before it.
package chaos

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

func TestManagerRestart(t *testing.T) {
	manager := startManager(t)

	// S7. The Deployment is deleted and the manager is killed in the next
	// statement, then restarted, and the app has to be Ready again inside the same
	// budget S1 gets — the crash buys the operator no extra time.
	//
	// The interrupt point is best-effort by construction, and this comment is the
	// honest statement of it rather than a caveat. Two statements cannot be
	// serialised against a reconcile running in another process: the kill may land
	// before the watch event is delivered, while the reconcile is mid-apply, or
	// after it has already finished, and nothing here can tell which happened.
	// What the scenario proves is therefore the union of those three — a manager
	// killed anywhere in that window comes back and converges — and not the
	// narrower "a half-finished apply is completed after a crash". Making the
	// interrupt deterministic would need a fault-injection hook inside the
	// reconciler, which is production code changed for a test's benefit; the
	// design review priced that and declined, and flagged this scenario as the
	// first to reconsider if the suite ever runs long.
	t.Run("AKillMidReconcileConvergesAfterARestart", func(t *testing.T) {
		ns := newScenarioNamespace(t)
		app := createChaosApp(t, ns, "interrupted", platformv1alpha1.ManagedAppSpec{
			Image:    workloadImage,
			Replicas: replicas(1),
		})
		waitAppReady(t, ns, app.Name, appReadyTimeout)

		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: ns}}
		original := uidOf(t, dep)

		// The clock covers the crash and the restart as well as the convergence,
		// which is what makes the budget a claim about recovery rather than about
		// the operator's speed once it is back: an outage is part of the outage.
		start := time.Now()
		if err := k8sClient.Delete(t.Context(), dep); err != nil {
			t.Fatalf("delete owned Deployment %s/%s: %v", ns, app.Name, err)
		}
		manager.restart(t)

		waitForDeploymentRebuild(t, ns, app.Name, original, convergenceTimeout-time.Since(start))
		waitAppReady(t, ns, app.Name, convergenceTimeout-time.Since(start))

		t.Logf("recovered from a delete plus a SIGKILL in %s of the %s budget",
			time.Since(start).Round(time.Second), convergenceTimeout)
	})

	// S8. The same delete, with the manager already dead when it happens. No watch
	// event is delivered to anything, because nothing is watching — the repair can
	// only come from the ManagedApp informer's initial LIST at startup, which
	// enqueues every ManagedApp it finds and so reconciles one whose child went
	// missing while nobody was looking.
	t.Run("ADeleteWhileTheManagerIsDownIsRepairedAtStartup", func(t *testing.T) {
		ns := newScenarioNamespace(t)
		app := createChaosApp(t, ns, "unobserved", platformv1alpha1.ManagedAppSpec{
			Image:    workloadImage,
			Replicas: replicas(1),
		})
		waitAppReady(t, ns, app.Name, appReadyTimeout)

		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: ns}}
		original := uidOf(t, dep)

		manager.kill(t)

		start := time.Now()
		if err := k8sClient.Delete(t.Context(), dep); err != nil {
			t.Fatalf("delete owned Deployment %s/%s with the manager down: %v", ns, app.Name, err)
		}

		// Read once, and deliberately not through waitFor: with no operator running
		// there is nothing to converge, so there is nothing to poll for. What this
		// catches is the run where the delete did not land — against which everything
		// below would pass without a repair having happened, because the Deployment
		// the assertions find would be the one that was never removed.
		var current appsv1.Deployment
		switch err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(dep), &current); {
		case apierrors.IsNotFound(err):
			// Gone, which is the ordinary outcome of a background deletion.
		case err != nil:
			t.Fatalf("read the Deployment back with the manager down: %v", err)
		case current.DeletionTimestamp.IsZero():
			t.Fatalf("Deployment %s/%s is still present and not terminating with the manager down; "+
				"the delete did not land, so nothing below would be a repair", ns, app.Name)
		}

		// The kill above already cleared the process, so this restart is only a
		// launch; it is spelled as a restart because what the scenario is doing is
		// bringing the same operator back, and because the parent has to be left
		// holding a live manager either way.
		manager.restart(t)

		waitForDeploymentRebuild(t, ns, app.Name, original, convergenceTimeout-time.Since(start))
		waitAppReady(t, ns, app.Name, convergenceTimeout-time.Since(start))

		t.Logf("repaired a delete the operator never saw in %s of the %s budget",
			time.Since(start).Round(time.Second), convergenceTimeout)
	})
}

// waitForDeploymentRebuild waits for an owned Deployment to be a *new* object
// carrying real pods, which is owned_objects_test.go's S1 condition and is
// shared here because both scenarios below make exactly that claim about exactly
// that object — the UID says the operator built a replacement rather than the
// garbage collector being slow, and availableReplicas says the replacement is
// carrying a workload a kubelet actually started.
func waitForDeploymentRebuild(t *testing.T, ns, name string, original types.UID, timeout time.Duration) {
	t.Helper()

	waitFor(t, timeout, "the owned Deployment to be recreated and its replicas to be available",
		func(ctx context.Context) (bool, error) {
			var dep appsv1.Deployment
			if err := getObject(ctx, ns, name, &dep); err != nil {
				return false, err
			}
			return dep.UID != "" && dep.UID != original && dep.Status.AvailableReplicas >= 1, nil
		})
}
