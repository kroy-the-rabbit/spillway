package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	spillwayv1 "spillway/api/v1"
	spillwayv1alpha1 "spillway/api/v1alpha1"
	"spillway/internal/controller"
)

var version = "dev"

func main() {
	var (
		metricsAddr             string
		probeAddr               string
		enableLeaderElection    bool
		syncPeriod              time.Duration
		selfHealInterval        time.Duration
		orphanAuditInterval     time.Duration
		printVersion            bool
		protectedNamespaces     string
		requireNamespaceConsent bool
		allowForceAdopt         bool
		annotationDenyPrefixes  string
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", true, "Enable leader election for controller manager.")
	flag.DurationVar(&syncPeriod, "sync-period", 5*time.Minute, "Periodic resync interval.")
	flag.DurationVar(&selfHealInterval, "self-heal-interval", 45*time.Second, "Per-object self-heal fallback requeue interval (0 to disable).")
	flag.DurationVar(&orphanAuditInterval, "orphan-audit-interval", 0, "Periodic audit interval for deleting orphaned annotation-managed replicas (0 to disable).")
	flag.BoolVar(&printVersion, "version", false, "Print version and exit.")
	flag.StringVar(&protectedNamespaces, "protected-namespaces", "", "Comma-separated list of namespace names that wildcards never match and that otherwise need a matching accept-from annotation (default: kube-system).")
	flag.BoolVar(&requireNamespaceConsent, "require-namespace-consent", false, "Deny-by-default: namespaces must opt in via accept-from annotation to receive replicas.")
	flag.BoolVar(&allowForceAdopt, "allow-force-adopt", false, "Allow sources with force-adopt annotation to overwrite pre-existing unmanaged objects.")
	flag.StringVar(&annotationDenyPrefixes, "annotation-deny-prefixes", "", "Comma-separated annotation and label key prefixes never copied to replicas (overrides built-in defaults when set).")
	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	if printVersion {
		fmt.Println(version)
		return
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	ctrlOpts := controller.Options{
		RequireNamespaceConsent: requireNamespaceConsent,
		AllowForceAdopt:         allowForceAdopt,
	}
	if protectedNamespaces != "" {
		ctrlOpts.ProtectedNamespaces = controller.ParseProtectedNamespaces(protectedNamespaces)
	}
	if annotationDenyPrefixes != "" {
		ctrlOpts.AnnotationDenyPrefixes = controller.ParseAnnotationDenyPrefixes(annotationDenyPrefixes)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	// v1 is the storage version and the one the controller watches and writes.
	// v1alpha1 is registered too so the manager can decode either version;
	// the API server serves both with an identical schema (no conversion).
	utilruntime.Must(spillwayv1.AddToScheme(scheme))
	utilruntime.Must(spillwayv1alpha1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "spillway.spillway.kroy.io",
		// Nothing reads managedFields, and they can outweigh the data they describe.
		Cache: cache.Options{SyncPeriod: &syncPeriod, DefaultTransform: cache.TransformStripManagedFields()},
	})
	if err != nil {
		ctrl.Log.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err := (&controller.SecretReconciler{
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Log:                 ctrl.Log.WithName("controllers").WithName("secret"),
		Recorder:            mgr.GetEventRecorder("spillway"),
		SelfHealInterval:    selfHealInterval,
		OrphanAuditInterval: orphanAuditInterval,
		Opts:                ctrlOpts,
	}).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "unable to create secret controller")
		os.Exit(1)
	}

	if err := (&controller.ConfigMapReconciler{
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Log:                 ctrl.Log.WithName("controllers").WithName("configmap"),
		Recorder:            mgr.GetEventRecorder("spillway"),
		SelfHealInterval:    selfHealInterval,
		OrphanAuditInterval: orphanAuditInterval,
		Opts:                ctrlOpts,
	}).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "unable to create configmap controller")
		os.Exit(1)
	}

	if err := (&controller.ProfileReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Log:              ctrl.Log.WithName("controllers").WithName("profile"),
		Recorder:         mgr.GetEventRecorder("spillway"),
		SelfHealInterval: selfHealInterval,
		Opts:             ctrlOpts,
	}).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "unable to create profile controller")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		ctrl.Log.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		ctrl.Log.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	ctrl.Log.Info("starting spillway manager", "version", version)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		ctrl.Log.Error(err, "problem running manager")
		os.Exit(1)
	}
}
