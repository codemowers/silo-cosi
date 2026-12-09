package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/codemowers/silo-cosi/internal/driver"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	cosi "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	upstream "sigs.k8s.io/container-object-storage-interface/controller/pkg/reconciler"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func run() error {
	var namespace, probes, metrics string
	var leader, cosiController bool
	flag.StringVar(&namespace, "namespace", os.Getenv("POD_NAMESPACE"), "Namespace for administrator and private credential Secrets")
	flag.StringVar(&probes, "health-probe-bind-address", ":8081", "Health probe address")
	flag.StringVar(&metrics, "metrics-bind-address", "0", "Metrics address; 0 disables")
	flag.BoolVar(&leader, "leader-elect", true, "Enable leader election")
	flag.BoolVar(&cosiController, "cosi-controller", false, "Run the pinned upstream COSI claim/access controllers; disable if installed separately")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	if namespace == "" {
		return fmt.Errorf("--namespace or POD_NAMESPACE is required")
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return err
	}
	if err := cosi.AddToScheme(scheme); err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: metrics}, HealthProbeBindAddress: probes,
		LeaderElection: leader, LeaderElectionID: "silo-cosi.codemowers.io", LeaderElectionNamespace: namespace, LeaderElectionReleaseOnCancel: true,
		Client: client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
	})
	if err != nil {
		return err
	}
	if cosiController {
		if err := (&upstream.BucketClaimReconciler{Client: mgr.GetClient(), Scheme: scheme}).SetupWithManager(mgr); err != nil {
			return err
		}
		if err := (&upstream.BucketAccessReconciler{Client: mgr.GetClient(), Scheme: scheme}).SetupWithManager(mgr); err != nil {
			return err
		}
	}
	factory := driver.NewFactory(mgr.GetAPIReader(), namespace)
	if err := (&driver.BucketReconciler{Client: mgr.GetClient(), Factory: factory}).SetupWithManager(mgr); err != nil {
		return err
	}
	access := &driver.AccessReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Factory: factory, Namespace: namespace}
	if err := access.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := access.AddJanitor(mgr); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}

func main() {
	if err := run(); err != nil {
		ctrl.Log.Error(err, "driver stopped")
		os.Exit(1)
	}
}
