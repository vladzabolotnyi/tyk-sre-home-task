//go:build integration

// Package integration tests the deployed tool on a kind cluster, with real pods, traffic and rollouts.
package integration

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	policyv1beta1 "sigs.k8s.io/network-policy-api/apis/v1beta1"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

const (
	toolNamespace  = "tyk-sre-tool-system"
	toolDeployment = "tyk-sre-tool-controller-manager"
	waitTimeout    = 2 * time.Minute
	waitInterval   = time.Second
)

var testEnv = env.New()

func TestMain(m *testing.M) {
	testEnv.Setup(connect, waitForTool)
	os.Exit(testEnv.Run(m))
}

func connect(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	// Name the context, so that the tests never touch whichever cluster is current.
	restConfig, err := config.GetConfigWithContext("kind-" + cmp.Or(os.Getenv("CLUSTER"), "tyk-sre"))
	if err != nil {
		return ctx, fmt.Errorf("find the kind cluster (run `make cluster deploy` first): %w", err)
	}

	err = errors.Join(srev1alpha1.AddToScheme(clientgoscheme.Scheme), policyv1beta1.Install(clientgoscheme.Scheme))
	if err != nil {
		return ctx, fmt.Errorf("register types: %w", err)
	}

	client, err := klient.New(restConfig)
	if err != nil {
		return ctx, fmt.Errorf("create client: %w", err)
	}

	cfg.WithClient(client)

	return ctx, nil
}

func waitForTool(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	available := conditions.New(cfg.Client().Resources()).DeploymentAvailable(toolDeployment, toolNamespace)

	err := wait.For(available, wait.WithContext(ctx), wait.WithTimeout(waitTimeout), wait.WithInterval(waitInterval))
	if err != nil {
		return ctx, fmt.Errorf("wait for the tool (run `make deploy` first): %w", err)
	}

	return ctx, nil
}
