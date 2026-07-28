// Command manager runs the Bosun controller manager. At M0 it registers the
// ManagedApp scheme and serves metrics and health probes; the reconcile loop
// arrives in M1, so a running manager proves only that it reached the API
// server and synced its cache — which is exactly what /readyz reports.
package main

import (
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	platformv1alpha1 "github.com/dz3ka/bosun/api/v1alpha1"
)

// Both endpoints bind to loopback: that, not an authn/authz filter, is M0's
// access control. Nothing off-host can reach them, and filtering would require
// the ServiceAccount and RBAC that an operator with no reconciler does not ship.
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
