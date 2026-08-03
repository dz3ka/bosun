//go:build chaos

// The conformance suite (PRD F11): the operator's lifecycle driven against a
// real kind cluster, with failures injected into it and the manager itself
// running under the race detector.
//
// It exists because of what the tier below it cannot do. envtest starts etcd
// and kube-apiserver and nothing else — no kube-controller-manager, no
// scheduler, no kubelet — so no Deployment there ever becomes available, no pod
// ever runs, and every replica count and child status the envtest suites assert
// against is one a test wrote itself. Convergence, therefore, is the one claim
// no test in internal/controller can make. This suite makes it, on a cluster
// where a workload really is scheduled and really does report Ready.
//
// # The build tag is the mechanism
//
// `make test` is hardcoded to `go test -race -count=1 ./...` with no argument
// passthrough, so a package that must never run there cannot be excluded by a
// flag. //go:build chaos excludes it structurally: without the tag these files
// are not part of any package `./...` can see, and with the tag they cannot
// quietly do nothing. That second half is the reason for the tag rather than an
// environment-variable skip. internal/controller's envtest suites skip when
// KUBEBUILDER_ASSETS is unset, which is right for them — they share a `go test
// ./...` with cluster-free packages — but a chaos suite that skipped when there
// was no cluster would report success for having tested nothing, on the one run
// somebody asked for it explicitly. So the preconditions below fail, loudly and
// non-zero, and never skip.
//
// # Running it
//
// `make chaos-e2e`. The script behind it creates the cluster, installs the
// CRDs, builds bin/manager-race and runs this package with -tags chaos; the
// suite refuses to start if any of that is missing.
package chaos

import (
	"context"
	"debug/buildinfo"
	"fmt"
	"os"
	"runtime/debug"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// k8sClient talks to the cluster the way an operator's user would, and is
// uncached on purpose: an informer-backed client would make every assertion
// here a question about cache freshness rather than about what the operator did
// to the cluster. The manager under test keeps a cache of its own, which is
// precisely one of the things these scenarios are allowed to catch out.
var k8sClient client.Client

// runDir holds this run's manager logs. One directory for the run rather than
// one per test, because a scenario's log is worth reading after the scenario
// that wrote it has ended — a restart scenario leaves two.
var runDir string

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

// run owns everything with a lifetime longer than one scenario. TestMain cannot,
// because os.Exit skips deferred calls — the same split internal/controller's
// TestMain makes, for the same reason.
func run(m *testing.M) int {
	if err := checkPreconditions(); err != nil {
		fmt.Fprintf(os.Stderr, "chaos: %v\n", err)
		return 1
	}

	dir, err := os.MkdirTemp("", "bosun-chaos-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "chaos: create the run directory: %v\n", err)
		return 1
	}
	runDir = dir
	// Printed rather than cleaned up: these are the logs of a run that may have
	// just failed, and the failure message quotes a path a human has to be able
	// to open. The script's scratch directory goes away with the cluster.
	fmt.Fprintf(os.Stderr, "chaos: manager logs in %s\n", runDir)

	return m.Run()
}

// checkPreconditions turns every way this suite can be run against nothing into
// an error before the first scenario, and names the fix in each. They are
// errors and not skips: `go test -tags chaos` is never something anybody runs
// by accident, so there is no run of this package that legitimately proves
// nothing.
func checkPreconditions() error {
	if _, err := os.Stat(managerBinaryPath); err != nil {
		return fmt.Errorf("no race-built manager at %s (run `make chaos-e2e`, which builds it): %w",
			managerBinaryPath, err)
	}

	// The filename is not evidence. hack/chaos-e2e.sh rebuilds this binary every
	// run, but a hand-run `go test -tags chaos` against whatever is already on
	// disk is a sanctioned path (manager_test.go), and on it a stale bin/manager-
	// race from an older commit — or a copy of `make build`'s bin/manager under
	// the other name — satisfies the Stat above and then reports a green race
	// audit of a binary with no detector in it. The build settings the toolchain
	// stamps into the file are the one statement of this that cannot be wrong.
	info, err := buildinfo.ReadFile(managerBinaryPath)
	if err != nil {
		return fmt.Errorf("read the build settings of %s (run `make chaos-e2e`, which builds it): %w",
			managerBinaryPath, err)
	}
	if !builtWithRace(info) {
		return fmt.Errorf("%s was not built with -race, so this run would audit a binary that "+
			"cannot detect a race (run `make chaos-e2e`, which builds it with the detector)",
			managerBinaryPath)
	}

	cfg, err := config.GetConfig()
	if err != nil {
		return fmt.Errorf("no kubeconfig (run `make chaos-e2e`, which creates a cluster and points KUBECONFIG at it): %w", err)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add the built-in types to the scheme: %w", err)
	}
	if err := platformv1alpha1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add bosun's types to the scheme: %w", err)
	}

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("build a client for %s: %w", cfg.Host, err)
	}

	// One real request, against bosun's own kind: it proves the API server is
	// reachable *and* that the CRDs are installed, which are the two ways the
	// cluster can be there but useless.
	var apps platformv1alpha1.ManagedAppList
	if err := k8sClient.List(context.Background(), &apps); err != nil {
		return fmt.Errorf("list ManagedApps on %s (is the cluster up and are the CRDs installed?): %w",
			cfg.Host, err)
	}

	return nil
}

// builtWithRace reports whether a binary's recorded build settings say it was
// compiled with -race. `go build -race` stamps `-race=true` into them, and a
// build without the flag records nothing at all under that key — so an absent
// setting is "no", not "unknown".
func builtWithRace(info *debug.BuildInfo) bool {
	for _, setting := range info.Settings {
		if setting.Key == "-race" {
			return setting.Value == "true"
		}
	}
	return false
}

// TestAManagedAppConvergesOnARealCluster is the smoke test: the whole harness
// exercised end to end on the one claim that motivated this tier existing.
//
// A ManagedApp reaching Ready=True here means a Deployment was created, the
// kube-controller-manager made a ReplicaSet, the scheduler placed a pod, the
// kubelet pulled an image and started a container, the Deployment's
// availableReplicas caught up, and the operator observed all of that through
// its watch and wrote a status saying so. Not one link of that chain exists in
// envtest, where the same assertion would pass against a status a test typed in.
func TestAManagedAppConvergesOnARealCluster(t *testing.T) {
	startManager(t)
	ns := newScenarioNamespace(t)

	app := &platformv1alpha1.ManagedApp{
		ObjectMeta: metav1.ObjectMeta{Name: "smoke", Namespace: ns},
		Spec: platformv1alpha1.ManagedAppSpec{
			Image: workloadImage,
			// Stated rather than left to the CRD's default, because it is the
			// number the assertion is about: Ready means availableReplicas caught
			// up with this.
			Replicas: replicas(1),
		},
	}
	if err := k8sClient.Create(t.Context(), app); err != nil {
		t.Fatalf("create ManagedApp %s/%s: %v", ns, app.Name, err)
	}

	waitAppReady(t, ns, app.Name, appReadyTimeout)

	// The pod really is running, which is the half of "Ready" that lives outside
	// bosun's status: the operator derives Ready from the Deployment, and this
	// says the Deployment was not telling it a story. One pod, because the app
	// asked for one replica.
	var pods corev1.PodList
	if err := k8sClient.List(t.Context(), &pods, client.InNamespace(ns)); err != nil {
		t.Fatalf("list pods in %s: %v", ns, err)
	}
	running := 0
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodRunning {
			running++
		}
	}
	if running != 1 {
		t.Fatalf("running pods in %s = %d, want 1", ns, running)
	}
}

// replicas is the pointer-taking the API requires: every optional field in
// bosun's API is a pointer carrying a CRD default, so that "unset" and an
// explicit 0 are distinguishable.
func replicas(n int32) *int32 { return &n }
