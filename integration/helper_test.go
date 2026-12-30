//go:build integration

package integration

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	apiwait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

const (
	appLabel      = "app"
	appImage      = "registry.k8s.io/e2e-test-images/agnhost:2.53"
	replicas      = 2
	maxNameLength = 20
)

func step(run func(*testing.T, *envconf.Config)) features.Func {
	return func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
		t.Helper()
		run(t, cfg)

		return ctx
	}
}

func newNamespace(t *testing.T, cfg *envconf.Config) string {
	t.Helper()

	namespace := &corev1.Namespace{
		Name: envconf.RandomName("it", maxNameLength),
		// `make clean` uses this label to find what an interrupted run left behind.
		Labels: map[string]string{"sre.tyk.io/integration-test": "true"},
	}
	deleteAfterTest(t, cfg, namespace)
	create(t, cfg, namespace)

	return namespace.Name
}

func newDeployment(namespace, name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		Namespace: namespace,
		Name:      name,
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(replicas)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{appLabel: name}},
			Template: podTemplate(name),
		},
	}
}

func newStatefulSet(namespace, name string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		Namespace: namespace,
		Name:      name,
		Spec: appsv1.StatefulSetSpec{
			Replicas: new(int32(replicas)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{appLabel: name}},
			Template: podTemplate(name),
		},
	}
}

func podTemplate(app string) corev1.PodTemplateSpec {
	labels := map[string]string{appLabel: app}

	return corev1.PodTemplateSpec{
		Labels: labels,
		Spec: corev1.PodSpec{
			// One pod per worker, so traffic is tested both within a node and between nodes.
			TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
				MaxSkew:           1,
				TopologyKey:       corev1.LabelHostname,
				WhenUnsatisfiable: corev1.DoNotSchedule,
				NodeTaintsPolicy:  new(corev1.NodeInclusionPolicyHonor),
				MatchLabelKeys:    []string{appsv1.DefaultDeploymentUniqueLabelKey},
				LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
			}},
			Containers: []corev1.Container{{
				Name:    appLabel,
				Image:   appImage,
				Command: []string{"/agnhost", "netexec"},
				ReadinessProbe: &corev1.Probe{
					PeriodSeconds: 1,
					HTTPGet:       &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(httpPort)},
				},
			}},
		},
	}
}

func create(t *testing.T, cfg *envconf.Config, obj k8s.Object) {
	t.Helper()

	err := cfg.Client().Resources().Create(t.Context(), obj)
	if err != nil {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

// Call this from Setup: a cleanup registered in a later step would already run when that step ends.
func deleteAfterTest(t *testing.T, cfg *envconf.Config, obj k8s.Object) {
	t.Helper()
	t.Cleanup(func() { remove(t, cfg, obj) })
}

func remove(t *testing.T, cfg *envconf.Config, obj k8s.Object) {
	t.Helper()

	// Cleanup functions run after the test's own context has ended.
	err := cfg.Client().Resources().Delete(context.WithoutCancel(t.Context()), obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("delete %T %s: %v", obj, obj.GetName(), err)
	}
}

func get(t *testing.T, cfg *envconf.Config, obj k8s.Object) {
	t.Helper()

	err := cfg.Client().Resources().Get(t.Context(), obj.GetName(), obj.GetNamespace(), obj)
	if err != nil {
		t.Fatalf("get %T %s: %v", obj, obj.GetName(), err)
	}
}

func poll(t *testing.T, condition apiwait.ConditionWithContextFunc) error {
	t.Helper()

	err := wait.For(condition, wait.WithContext(t.Context()), wait.WithImmediate(),
		wait.WithTimeout(waitTimeout), wait.WithInterval(waitInterval))
	if err != nil {
		return fmt.Errorf("gave up after %s: %w", waitTimeout, err)
	}

	return nil
}

func waitUntilGone(t *testing.T, cfg *envconf.Config, obj k8s.Object) {
	t.Helper()

	err := poll(t, conditions.New(cfg.Client().Resources()).ResourceDeleted(obj))
	if err != nil {
		t.Fatalf("%T %s still exists: %v", obj, obj.GetName(), err)
	}
}

func scaleTool(t *testing.T, cfg *envconf.Config, count int32) {
	t.Helper()

	tool := &appsv1.Deployment{Namespace: toolNamespace, Name: toolDeployment}
	patch := k8s.Patch{
		PatchType: "application/merge-patch+json",
		Data:      fmt.Appendf(nil, `{"spec":{"replicas":%d}}`, count),
	}

	err := cfg.Client().Resources().Patch(context.WithoutCancel(t.Context()), tool, patch)
	if err != nil {
		t.Fatalf("scale the tool to %d: %v", count, err)
	}
}

func readyPods(t *testing.T, cfg *envconf.Config, namespace, app string) []corev1.Pod {
	t.Helper()

	var ready []corev1.Pod

	err := poll(t, func(ctx context.Context) (bool, error) {
		var pods corev1.PodList

		listErr := cfg.Client().Resources(namespace).List(ctx, &pods, resources.WithLabelSelector(appLabel+"="+app))
		ready = slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool { return !isReady(&pod) })

		return listErr == nil && len(ready) == replicas, nil
	})
	if err != nil {
		t.Fatalf("%s/%s has %d ready pods, want %d: %v", namespace, app, len(ready), replicas, err)
	}

	return ready
}

func isReady(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// The metrics cover the whole cluster, so other requests can raise the count.
func wantCounted(t *testing.T, cfg *envconf.Config, metric string) {
	t.Helper()

	clientset, err := kubernetes.NewForConfig(cfg.Client().RESTConfig())
	if err != nil {
		t.Fatal(err)
	}

	pods, err := clientset.CoreV1().Pods(toolNamespace).List(t.Context(), metav1.ListOptions{
		LabelSelector: "control-plane=controller-manager", FieldSelector: "status.phase=Running",
	})
	if err != nil || len(pods.Items) == 0 {
		t.Fatalf("find the tool's pod: %d running, error %v", len(pods.Items), err)
	}

	metrics, err := clientset.CoreV1().Pods(toolNamespace).
		ProxyGet("http", pods.Items[0].Name, "8080", "/metrics", nil).DoRaw(t.Context())
	if err != nil {
		t.Fatalf("read metrics: %v", err)
	}

	if !regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(metric) + ` [1-9]`).Match(metrics) {
		t.Errorf("metric %s is missing or zero", metric)
	}
}
