// Command manager runs the SRE tool's controllers inside the cluster.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	policyv1beta1 "sigs.k8s.io/network-policy-api/apis/v1beta1"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
	"github.com/vladzabolotnyi/tyk-sre-home-task/internal/controller"
	"github.com/vladzabolotnyi/tyk-sre-home-task/internal/metrics"
)

// Shorter than the kubelet's default one second probe timeout.
const cacheSyncCheckTimeout = 500 * time.Millisecond

var errCacheNotSynced = errors.New("cluster state not loaded yet")

func main() {
	probeAddr := flag.String("health-probe-bind-address", ":8081", "Address for /healthz and /readyz.")
	metricsAddr := flag.String("metrics-bind-address", ":8080", "Address for /metrics, or 0 to turn it off.")
	leaderElect := flag.Bool("leader-elect", false, "Allow only one active instance at a time.")

	logOpts := zap.Options{}
	logOpts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&logOpts)))

	if err := run(ctrl.SetupSignalHandler(), *probeAddr, *metricsAddr, *leaderElect); err != nil {
		ctrl.Log.Error(err, "Manager stopped")
		os.Exit(1)
	}
}

func run(ctx context.Context, probeAddr, metricsAddr string, leaderElect bool) error {
	scheme := runtime.NewScheme()

	err := errors.Join(
		clientgoscheme.AddToScheme(scheme),
		policyv1beta1.Install(scheme),
		srev1alpha1.AddToScheme(scheme),
	)
	if err != nil {
		return fmt.Errorf("build scheme: %w", err)
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load cluster config: %w", err)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		HealthProbeBindAddress: probeAddr,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		LeaderElection:         leaderElect,
		LeaderElectionID:       "tyk-sre-tool.sre.tyk.io",
		// Safe because the process exits as soon as the manager stops.
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}

	err = addControllers(mgr)
	if err != nil {
		return err
	}

	if err = ctrlmetrics.Registry.Register(metrics.NewCollector(mgr.GetClient())); err != nil {
		return fmt.Errorf("register metrics: %w", err)
	}

	err = errors.Join(
		mgr.AddHealthzCheck("ping", healthz.Ping),
		mgr.AddReadyzCheck("cache-synced", cacheSynced(mgr.GetCache())),
	)
	if err != nil {
		return fmt.Errorf("add health checks: %w", err)
	}

	if err = mgr.Start(ctx); err != nil {
		return fmt.Errorf("run manager: %w", err)
	}

	return nil
}

func addControllers(mgr ctrl.Manager) error {
	isolation := &controller.WorkloadIsolationReconciler{Client: mgr.GetClient()}
	if err := isolation.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up WorkloadIsolation controller: %w", err)
	}

	hardening := &controller.WorkloadHardeningReconciler{
		Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Now: time.Now,
	}
	if err := hardening.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up WorkloadHardening controller: %w", err)
	}

	return nil
}

func cacheSynced(c cache.Cache) healthz.Checker {
	return func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), cacheSyncCheckTimeout)
		defer cancel()

		if !c.WaitForCacheSync(ctx) {
			return errCacheNotSynced
		}

		return nil
	}
}
