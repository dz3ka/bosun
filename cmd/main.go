// Command manager runs the Bosun controller manager: it registers the platform
// scheme, starts the reconciler that turns a ManagedApp into a Deployment and a
// Service, the one that turns a PaymentStack into its ManagedApps, database and
// topics, and the one that runs a PreviewEnvironment's templated stack until its
// TTL elapses, and serves metrics and health probes. /readyz reports that it
// reached the API server and synced its cache.
package main

import (
	"log/slog"
	"os"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
	"github.com/dz3ka/bosun/internal/controller"
)

// Both endpoints bind to loopback: that, not an authn/authz filter, is M1's
// access control. The manager runs out-of-cluster under a developer's own
// kubeconfig, so nothing off-host can reach them, and a filter would need the
// ServiceAccount and RBAC an operator with no in-cluster identity does not have.
// They are constants rather than flags for the same reason: nothing yet runs
// this in a pod, where the bind address has to be reachable by the kubelet.
const (
	metricsAddr = "127.0.0.1:8080"
	probeAddr   = "127.0.0.1:8081"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(platformv1alpha1.AddToScheme(scheme))
}

func main() {
	// controller-runtime errors out if no logger is set within 30s of first use.
	ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
	})
	if err != nil {
		setupLog.Error(err, "Failed to build manager")
		os.Exit(1)
	}

	// The event recorder is built from the manager so events carry a reporting
	// controller and are batched through its shared broadcaster. GetEventRecorder,
	// not the deprecated GetEventRecorderFor: it hands back the events.k8s.io
	// recorder the three reconcilers take, and the manager starts the broadcaster
	// behind it on the first event, so there is nothing to start here.
	reconciler := &controller.ManagedAppReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("managedapp-controller"),
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to set up the ManagedApp controller")
		os.Exit(1)
	}

	// A second reconciler, wired the same way and in its own block. Neither
	// CloudNativePG's Cluster nor Redpanda's Topic is added to the scheme above:
	// the PaymentStack controller writes both as *unstructured.Unstructured, which
	// the client resolves through the RESTMapper rather than the scheme, so the
	// manager starts on a cluster where those CRDs are not installed at all.
	stackReconciler := &controller.PaymentStackReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("paymentstack-controller"),
	}
	if err := stackReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to set up the PaymentStack controller")
		os.Exit(1)
	}

	// A third reconciler, wired the same way and in its own block, plus the one
	// dependency neither of the others has: a clock. It is injected rather than
	// called directly because this is the only controller whose output depends on
	// the wall clock, and passing time.Now here is what lets its tests decide that
	// an hour has passed without spending one.
	previewReconciler := &controller.PreviewEnvironmentReconciler{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorder("previewenvironment-controller"),
		Now:      time.Now,
	}
	if err := previewReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to set up the PreviewEnvironment controller")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to register healthz check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to register readyz check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager", "metricsAddr", metricsAddr, "probeAddr", probeAddr)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}
