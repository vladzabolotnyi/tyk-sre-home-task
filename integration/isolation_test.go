//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	policyv1beta1 "sigs.k8s.io/network-policy-api/apis/v1beta1"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

const policyChangeDelay = 3 * time.Second

func TestIsolationBlocksOnlyTheTwoWorkloads(t *testing.T) {
	t.Parallel()

	var (
		gateway, dashboard, reports, billing *appsv1.Deployment
		isolation                            *srev1alpha1.WorkloadIsolation
	)

	wantOthersOpen := func(t *testing.T, cfg *envconf.Config) {
		t.Helper()
		wantTraffic(t, cfg, open, gateway, reports)
		wantTraffic(t, cfg, open, gateway, billing)
		wantTraffic(t, cfg, open, billing, dashboard)
	}

	testEnv.Test(t, features.New("isolate and reconnect").
		Setup(step(func(t *testing.T, cfg *envconf.Config) {
			gateway = createApp(t, cfg, newNamespace(t, cfg), "gateway")
			dashboard = createApp(t, cfg, newNamespace(t, cfg), "dashboard")
			reports = createApp(t, cfg, dashboard.Namespace, "reports")
			billing = createApp(t, cfg, newNamespace(t, cfg), "billing")
			isolation = newIsolation(gateway, dashboard, "")
			deleteAfterTest(t, cfg, isolation)
		})).
		Assess("everything is connected at first", step(func(t *testing.T, cfg *envconf.Config) {
			wantTraffic(t, cfg, open, gateway, dashboard)
			wantTraffic(t, cfg, open, dashboard, gateway)
			wantOthersOpen(t, cfg)
		})).
		Assess("both directions are blocked", step(func(t *testing.T, cfg *envconf.Config) {
			create(t, cfg, isolation)
			wantTraffic(t, cfg, blocked, gateway, dashboard)
			wantTraffic(t, cfg, blocked, dashboard, gateway)
			wantCounted(t, cfg, `tyk_sre_isolations{state="Applied"}`)
		})).
		Assess("other traffic keeps working", step(func(t *testing.T, cfg *envconf.Config) {
			wantOthersOpen(t, cfg)
		})).
		Assess("replacement pods are blocked too", step(func(t *testing.T, cfg *envconf.Config) {
			for _, pod := range readyPods(t, cfg, dashboard.Namespace, dashboard.Name) {
				remove(t, cfg, &pod)
			}

			wantTraffic(t, cfg, blocked, gateway, dashboard)
			wantTraffic(t, cfg, blocked, dashboard, gateway)
		})).
		Assess("deleting the request reconnects them", step(func(t *testing.T, cfg *envconf.Config) {
			remove(t, cfg, isolation)
			wantTraffic(t, cfg, open, gateway, dashboard)
			wantTraffic(t, cfg, open, dashboard, gateway)
		})).
		Feature())
}

func TestRemovingOneOfTwoIsolationsKeepsTheBlock(t *testing.T) {
	t.Parallel()

	var (
		gateway, dashboard *appsv1.Deployment
		first, second      *srev1alpha1.WorkloadIsolation
	)

	testEnv.Test(t, features.New("overlapping isolations").
		Setup(step(func(t *testing.T, cfg *envconf.Config) {
			gateway = createApp(t, cfg, newNamespace(t, cfg), "gateway")
			dashboard = createApp(t, cfg, newNamespace(t, cfg), "dashboard")
			first = newIsolation(gateway, dashboard, "-first")
			second = newIsolation(gateway, dashboard, "-second")

			for _, isolation := range []*srev1alpha1.WorkloadIsolation{first, second} {
				deleteAfterTest(t, cfg, isolation)
				create(t, cfg, isolation)
				waitForCondition(t, cfg, isolation, srev1alpha1.ConditionPolicyApplied)
			}

			wantTraffic(t, cfg, blocked, gateway, dashboard)
		})).
		Assess("the second still blocks after the first is gone", step(func(t *testing.T, cfg *envconf.Config) {
			remove(t, cfg, first)
			waitUntilGone(t, cfg, policyOf(first))
			// Without this pause the check could pass only because the nodes still enforce the old policy.
			time.Sleep(policyChangeDelay)
			wantTraffic(t, cfg, blocked, gateway, dashboard)
		})).
		Assess("removing both reconnects them", step(func(t *testing.T, cfg *envconf.Config) {
			remove(t, cfg, second)
			wantTraffic(t, cfg, open, gateway, dashboard)
		})).
		Feature())
}

//nolint:paralleltest // Every other test needs the tool, so this one runs alone.
func TestIsolationDoesNotNeedTheToolToKeepWorking(t *testing.T) {
	var (
		gateway, dashboard *appsv1.Deployment
		isolation          *srev1alpha1.WorkloadIsolation
	)

	testEnv.Test(t, features.New("isolation while the tool is down").
		Setup(step(func(t *testing.T, cfg *envconf.Config) {
			gateway = createApp(t, cfg, newNamespace(t, cfg), "gateway")
			dashboard = createApp(t, cfg, newNamespace(t, cfg), "dashboard")
			isolation = newIsolation(gateway, dashboard, "")
			deleteAfterTest(t, cfg, isolation)
			create(t, cfg, isolation)
			wantTraffic(t, cfg, blocked, gateway, dashboard)

			t.Cleanup(func() { scaleTool(t, cfg, 1) })
			stopTool(t, cfg)
		})).
		Assess("the block holds", step(func(t *testing.T, cfg *envconf.Config) {
			wantTraffic(t, cfg, blocked, gateway, dashboard)
		})).
		Assess("it can still be turned off", step(func(t *testing.T, cfg *envconf.Config) {
			remove(t, cfg, isolation)
			wantTraffic(t, cfg, open, gateway, dashboard)
		})).
		Feature())
}

func TestIsolationWarnsAboutPodsOnTheNodeNetwork(t *testing.T) {
	t.Parallel()

	var (
		gateway, dashboard *appsv1.Deployment
		hostPod            *corev1.Pod
		isolation          *srev1alpha1.WorkloadIsolation
	)

	testEnv.Test(t, features.New("known gap: node network").
		Setup(step(func(t *testing.T, cfg *envconf.Config) {
			gateway = createApp(t, cfg, newNamespace(t, cfg), "gateway")
			dashboard = createApp(t, cfg, newNamespace(t, cfg), "dashboard")
			hostPod = createHostNetworkPod(t, cfg, gateway)
			isolation = newIsolation(gateway, dashboard, "")
			deleteAfterTest(t, cfg, isolation)
		})).
		Assess("status warns", step(func(t *testing.T, cfg *envconf.Config) {
			create(t, cfg, isolation)
			wantWarning(t, cfg, isolation, "1 matched pod(s) use the node's network")
			wantCounted(t, cfg, "tyk_sre_isolations_with_warning")
		})).
		Assess("the pod can still connect", step(func(t *testing.T, cfg *envconf.Config) {
			target := readyPods(t, cfg, dashboard.Namespace, dashboard.Name)[0]

			time.Sleep(policyChangeDelay)
			wantConnections(t, cfg, open, connection{hostPod, "tcp", address(target.Status.PodIP, httpPort)})
		})).
		Feature())
}

func TestIsolationWarnsAboutNodePorts(t *testing.T) {
	t.Parallel()

	var (
		gateway, dashboard *appsv1.Deployment
		nodePort           *corev1.Service
		isolation          *srev1alpha1.WorkloadIsolation
	)

	testEnv.Test(t, features.New("known gap: NodePort").
		Setup(step(func(t *testing.T, cfg *envconf.Config) {
			gateway = createApp(t, cfg, newNamespace(t, cfg), "gateway")
			dashboard = createApp(t, cfg, newNamespace(t, cfg), "dashboard")
			nodePort = newService(dashboard, "exposed", corev1.ServiceTypeNodePort)
			create(t, cfg, nodePort)

			// The tool counts pods only every 30 seconds, so they must exist before the request does.
			readyPods(t, cfg, gateway.Namespace, gateway.Name)
			readyPods(t, cfg, dashboard.Namespace, dashboard.Name)

			isolation = newIsolation(gateway, dashboard, "")
			deleteAfterTest(t, cfg, isolation)
		})).
		Assess("status names the Service", step(func(t *testing.T, cfg *envconf.Config) {
			create(t, cfg, isolation)
			wantWarning(t, cfg, isolation, nodePort.Namespace+"/"+nodePort.Name)
		})).
		Assess("the NodePort gets around the block", step(func(t *testing.T, cfg *envconf.Config) {
			wantTraffic(t, cfg, blocked, gateway, dashboard)

			source := readyPods(t, cfg, gateway.Namespace, gateway.Name)[0]
			port := int(nodePort.Spec.Ports[0].NodePort)
			wantConnections(t, cfg, open, connection{&source, "tcp", address(controlPlaneIP(t, cfg), port)})
		})).
		Feature())
}

func TestProtectedNamespacesAreRefused(t *testing.T) {
	t.Parallel()

	testEnv.Test(t, features.New("admission policy").
		Assess("isolating kube-system is refused", step(func(t *testing.T, cfg *envconf.Config) {
			isolation := newIsolation(newDeployment("it-anything", "gateway"), newDeployment("kube-system", "dns"), "")

			err := cfg.Client().Resources().Create(t.Context(), isolation)
			if err == nil {
				remove(t, cfg, isolation)
			}

			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "kube-system is protected") {
				t.Errorf("error = %v, want a refusal that names kube-system", err)
			}
		})).
		Feature())
}

func createApp(t *testing.T, cfg *envconf.Config, namespace, name string) *appsv1.Deployment {
	t.Helper()

	app := newDeployment(namespace, name)
	create(t, cfg, app)
	create(t, cfg, newService(app, name, corev1.ServiceTypeClusterIP))

	return app
}

func newService(app *appsv1.Deployment, name string, kind corev1.ServiceType) *corev1.Service {
	return &corev1.Service{
		Namespace: app.Namespace,
		Name:      name,
		Spec: corev1.ServiceSpec{
			Type:     kind,
			Selector: app.Spec.Selector.MatchLabels,
			Ports:    []corev1.ServicePort{{Port: httpPort}},
		},
	}
}

func createHostNetworkPod(t *testing.T, cfg *envconf.Config, app *appsv1.Deployment) *corev1.Pod {
	t.Helper()

	pod := &corev1.Pod{
		Namespace: app.Namespace,
		Name:      "on-node-network",
		Labels:    app.Spec.Selector.MatchLabels,
		Spec: corev1.PodSpec{
			HostNetwork: true,
			Containers:  []corev1.Container{{Name: appLabel, Image: appImage, Command: []string{"/agnhost", "pause"}}},
		},
	}
	create(t, cfg, pod)

	err := poll(t, conditions.New(cfg.Client().Resources()).PodReady(pod))
	if err != nil {
		t.Fatalf("pod on the node's network is not ready: %v", err)
	}

	return pod
}

func newIsolation(sideA, sideB *appsv1.Deployment, suffix string) *srev1alpha1.WorkloadIsolation {
	return &srev1alpha1.WorkloadIsolation{
		Name: sideA.Namespace + suffix,
		Spec: srev1alpha1.WorkloadIsolationSpec{
			A: srev1alpha1.WorkloadSelector{Namespace: sideA.Namespace, Selector: *sideA.Spec.Selector},
			B: srev1alpha1.WorkloadSelector{Namespace: sideB.Namespace, Selector: *sideB.Spec.Selector},
		},
	}
}

func policyOf(isolation *srev1alpha1.WorkloadIsolation) *policyv1beta1.ClusterNetworkPolicy {
	return &policyv1beta1.ClusterNetworkPolicy{Name: isolation.Name}
}

func waitForCondition(
	t *testing.T, cfg *envconf.Config, isolation *srev1alpha1.WorkloadIsolation, condition string,
) {
	t.Helper()

	err := poll(t, conditions.New(cfg.Client().Resources()).ResourceMatch(isolation, func(k8s.Object) bool {
		return meta.IsStatusConditionTrue(isolation.Status.Conditions, condition)
	}))
	if err != nil {
		t.Fatalf("%s is not true: %v, conditions: %+v", condition, err, isolation.Status.Conditions)
	}
}

func wantWarning(t *testing.T, cfg *envconf.Config, isolation *srev1alpha1.WorkloadIsolation, text string) {
	t.Helper()
	waitForCondition(t, cfg, isolation, srev1alpha1.ConditionWarning)

	message := meta.FindStatusCondition(isolation.Status.Conditions, srev1alpha1.ConditionWarning).Message
	if !strings.Contains(message, text) {
		t.Errorf("warning = %q, want it to contain %q", message, text)
	}
}

func stopTool(t *testing.T, cfg *envconf.Config) {
	t.Helper()
	scaleTool(t, cfg, 0)

	var pods corev1.PodList

	err := poll(t, func(ctx context.Context) (bool, error) {
		listErr := cfg.Client().Resources(toolNamespace).List(ctx, &pods)

		return listErr == nil && len(pods.Items) == 0, nil
	})
	if err != nil {
		t.Fatalf("the tool still has %d pods: %v", len(pods.Items), err)
	}
}

func controlPlaneIP(t *testing.T, cfg *envconf.Config) string {
	t.Helper()

	var nodes corev1.NodeList

	err := cfg.Client().Resources().List(t.Context(), &nodes,
		resources.WithLabelSelector("node-role.kubernetes.io/control-plane"))
	if err != nil || len(nodes.Items) == 0 {
		t.Fatalf("find the control plane: %d nodes, error %v", len(nodes.Items), err)
	}

	return nodes.Items[0].Status.Addresses[0].Address
}
