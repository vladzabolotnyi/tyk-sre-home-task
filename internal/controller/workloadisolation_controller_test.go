package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	policyv1beta1 "sigs.k8s.io/network-policy-api/apis/v1beta1"
	"sigs.k8s.io/yaml"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

const policyCRDFile = "policy.networking.k8s.io_clusternetworkpolicies.yaml"

var testClient client.Client

func TestMain(m *testing.M) {
	code, err := runWithAPIServer(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	os.Exit(code)
}

func runWithAPIServer(m *testing.M) (int, error) {
	policyAPI, err := exec.CommandContext(
		context.Background(), "go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/network-policy-api",
	).Output()
	if err != nil {
		return 0, fmt.Errorf("find policy CRD: %w", err)
	}

	scheme := runtime.NewScheme()

	err = errors.Join(clientgoscheme.AddToScheme(scheme), policyv1beta1.Install(scheme), srev1alpha1.AddToScheme(scheme))
	if err != nil {
		return 0, fmt.Errorf("build scheme: %w", err)
	}

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			"../../config/crd/bases",
			filepath.Join(strings.TrimSpace(string(policyAPI)), "config", "crd", "standard", policyCRDFile),
		},
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := env.Start()
	if err != nil {
		return 0, fmt.Errorf("start API server (run the tests with `make test`): %w", err)
	}

	testClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return 0, errors.Join(fmt.Errorf("create client: %w", err), env.Stop())
	}

	return m.Run(), env.Stop()
}

func TestReconcileCreatesOwnedPolicy(t *testing.T) {
	t.Parallel()

	isolation := createIsolation(t)
	createPod(t, isolation.Spec.A.Namespace, "gateway")
	createPod(t, isolation.Spec.B.Namespace, "dashboard")
	createPod(t, isolation.Spec.B.Namespace, "reports")

	mustReconcile(t, isolation)

	policy := getPolicy(t, isolation.Name)
	if !metav1.IsControlledBy(policy, isolation) {
		t.Error("policy is not owned by the isolation, so deleting the isolation would leave it behind")
	}

	mustGet(t, isolation)

	if isolation.Status.PodsA != 1 || isolation.Status.PodsB != 1 {
		t.Errorf("pods matched = %d and %d, want 1 and 1", isolation.Status.PodsA, isolation.Status.PodsB)
	}

	for _, condition := range []string{srev1alpha1.ConditionPolicyApplied, srev1alpha1.ConditionPodsMatched} {
		if !meta.IsStatusConditionTrue(isolation.Status.Conditions, condition) {
			t.Errorf("condition %s is not true: %+v", condition, isolation.Status.Conditions)
		}
	}

	if !meta.IsStatusConditionFalse(isolation.Status.Conditions, srev1alpha1.ConditionWarning) {
		t.Errorf("unexpected warning: %+v", isolation.Status.Conditions)
	}
}

func TestReconcileTwiceChangesNothing(t *testing.T) {
	t.Parallel()

	isolation := createIsolation(t)

	mustReconcile(t, isolation)
	mustGet(t, isolation)

	policyBefore, isolationBefore := getPolicy(t, isolation.Name).ResourceVersion, isolation.ResourceVersion

	mustReconcile(t, isolation)
	mustGet(t, isolation)

	if after := getPolicy(t, isolation.Name).ResourceVersion; after != policyBefore {
		t.Errorf("policy was rewritten: version %s became %s", policyBefore, after)
	}

	if isolation.ResourceVersion != isolationBefore {
		t.Errorf("isolation was rewritten: version %s became %s", isolationBefore, isolation.ResourceVersion)
	}
}

func TestReconcileRepairsPolicy(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*testing.T, *policyv1beta1.ClusterNetworkPolicy){
		"weakened": func(t *testing.T, policy *policyv1beta1.ClusterNetworkPolicy) {
			t.Helper()

			policy.Spec.Egress = nil
			must(t, testClient.Update(t.Context(), policy))
		},
		"deleted": func(t *testing.T, policy *policyv1beta1.ClusterNetworkPolicy) {
			t.Helper()
			must(t, testClient.Delete(t.Context(), policy))
		},
	}

	for name, damage := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			isolation := createIsolation(t)
			mustReconcile(t, isolation)
			damage(t, getPolicy(t, isolation.Name))
			mustReconcile(t, isolation)

			if got := len(getPolicy(t, isolation.Name).Spec.Egress); got != 1 {
				t.Errorf("egress rules after repair = %d, want 1", got)
			}
		})
	}
}

func TestReconcileLeavesForeignPolicyAlone(t *testing.T) {
	t.Parallel()

	isolation := createIsolation(t)
	foreign := buildPolicy(isolation)
	foreign.Spec.Priority = 500
	must(t, testClient.Create(t.Context(), foreign))

	mustReconcile(t, isolation)

	if got := getPolicy(t, isolation.Name).Spec.Priority; got != 500 {
		t.Errorf("foreign policy was changed: priority = %d, want 500", got)
	}

	mustGet(t, isolation)

	wantPolicyFailure(t, isolation, "PolicyNameTaken")
}

func TestReconcileReportsInvalidSelectorInsteadOfClaimingIsolation(t *testing.T) {
	t.Parallel()

	isolation := gatewayFromDashboard()
	isolation.Name = "invalid-selector"
	isolation.Spec.A.Selector.MatchLabels = map[string]string{"app": "not a valid value!"}
	must(t, testClient.Create(t.Context(), isolation))

	mustReconcile(t, isolation)
	wantPolicyFailure(t, isolation, "InvalidSelector")

	err := testClient.Get(t.Context(), client.ObjectKeyFromObject(isolation), &policyv1beta1.ClusterNetworkPolicy{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("error = %v, want no policy for a selector that cannot match", err)
	}
}

func TestReconcileReportsSelectorThatMatchesNothing(t *testing.T) {
	t.Parallel()

	isolation := createIsolation(t)
	createPod(t, isolation.Spec.A.Namespace, "gateway")

	mustReconcile(t, isolation)
	mustGet(t, isolation)

	if !meta.IsStatusConditionFalse(isolation.Status.Conditions, srev1alpha1.ConditionPodsMatched) {
		t.Errorf("PodsMatched should be false when side B has no pods: %+v", isolation.Status.Conditions)
	}

	wantWarning(t, isolation, "matches no pods")
}

func TestReconcileDoesNotRestorePolicyDuringDeletion(t *testing.T) {
	t.Parallel()

	isolation := createIsolation(t)
	mustReconcile(t, isolation)

	must(t, testClient.Delete(t.Context(), isolation, client.PropagationPolicy(metav1.DeletePropagationForeground)))
	must(t, testClient.Delete(t.Context(), getPolicy(t, isolation.Name)))
	mustReconcile(t, isolation)

	err := testClient.Get(t.Context(), client.ObjectKeyFromObject(isolation), &policyv1beta1.ClusterNetworkPolicy{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("policy came back while its isolation was being deleted: %v", err)
	}
}

func TestReconcileWarnsAboutPodsPolicyCannotIsolate(t *testing.T) {
	t.Parallel()

	isolation := createIsolation(t)
	createPod(t, isolation.Spec.A.Namespace, "gateway", func(pod *corev1.Pod) { pod.Spec.HostNetwork = true })
	createPod(t, isolation.Spec.B.Namespace, "dashboard")

	mustReconcile(t, isolation)
	wantWarning(t, isolation, "1 matched pod(s) use the node's network")
}

func TestReconcileWarnsAboutPodsReachableThroughNodes(t *testing.T) {
	t.Parallel()

	isolation := createIsolation(t)
	createPod(t, isolation.Spec.A.Namespace, "gateway", func(pod *corev1.Pod) {
		pod.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 8080}}
	})
	createPod(t, isolation.Spec.B.Namespace, "dashboard")

	for name, app := range map[string]string{"exposed": "dashboard", "unrelated": "other"} {
		must(t, testClient.Create(t.Context(), &corev1.Service{
			Name: name, Namespace: isolation.Spec.B.Namespace,
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeNodePort, Selector: map[string]string{"app": app},
				Ports: []corev1.ServicePort{{Port: 80}},
			},
		}))
	}

	mustReconcile(t, isolation)
	wantWarning(t, isolation, "hostPort of pod "+isolation.Spec.A.Namespace+"/gateway")
	wantWarning(t, isolation, "Service "+isolation.Spec.B.Namespace+"/exposed")

	warning := meta.FindStatusCondition(isolation.Status.Conditions, srev1alpha1.ConditionWarning)
	if strings.Contains(warning.Message, "unrelated") {
		t.Errorf("warning = %q, want no mention of a Service for other pods", warning.Message)
	}
}

func TestReconcileWarnsAboutPodsOnBothSides(t *testing.T) {
	t.Parallel()

	isolation := gatewayFromDashboard()
	isolation.Name = "both-sides"
	isolation.Spec.A.Namespace = createNamespace(t)
	isolation.Spec.B.Namespace = isolation.Spec.A.Namespace
	isolation.Spec.B.Selector.MatchLabels = map[string]string{"tier": "web"}
	must(t, testClient.Create(t.Context(), isolation))

	createPod(t, isolation.Spec.A.Namespace, "gateway", func(pod *corev1.Pod) { pod.Labels["tier"] = "web" })

	mustReconcile(t, isolation)
	wantWarning(t, isolation, "1 pod(s) match both sides")
}

func TestAPIServerProtectsSystemNamespaces(t *testing.T) {
	t.Parallel()

	earlier := newHardening(&srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{"kube-public"}})
	must(t, testClient.Create(t.Context(), earlier))
	installAdmissionPolicy(t)

	isolationA, isolationB := gatewayFromDashboard(), gatewayFromDashboard()
	isolationA.Spec.A.Namespace = "kube-system"
	isolationB.Spec.B.Namespace = "kube-system"

	hardening := newHardening(&srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{"tenant-a", "kube-system"}})

	requests := map[string]func() client.Object{
		"isolation side a": func() client.Object { return isolationA.DeepCopy() },
		"isolation side b": func() client.Object { return isolationB.DeepCopy() },
		"hardening":        func() client.Object { return hardening.DeepCopy() },
	}

	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantRefused(t, func(ctx context.Context) error {
				return testClient.Create(ctx, request(), client.DryRunAll)
			})
		})
	}

	t.Run("earlier preview switched to apply", func(t *testing.T) {
		t.Parallel()
		wantRefused(t, func(ctx context.Context) error {
			changed := earlier.DeepCopy()
			changed.Spec.Mode = srev1alpha1.ModeApply

			return testClient.Update(ctx, changed, client.DryRunAll)
		})
	})
}

func wantRefused(t *testing.T, request func(context.Context) error) {
	t.Helper()

	// The API server takes a moment to start enforcing a new admission policy.
	err := wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 20*time.Second, true,
		func(ctx context.Context) (bool, error) { return apierrors.IsInvalid(request(ctx)), nil })
	if err != nil {
		t.Errorf("touching a protected namespace was not refused: %v", err)
	}
}

func TestAPIServerRejectsUnsafeSpecs(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*srev1alpha1.WorkloadIsolationSpec){
		"empty selector":    func(spec *srev1alpha1.WorkloadIsolationSpec) { spec.A.Selector = metav1.LabelSelector{} },
		"missing namespace": func(spec *srev1alpha1.WorkloadIsolationSpec) { spec.B.Namespace = "" },
		"unknown operator": func(spec *srev1alpha1.WorkloadIsolationSpec) {
			spec.A.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{
				{Key: "tier", Operator: "in", Values: []string{"web"}},
			}
		},
		"invalid namespace": func(spec *srev1alpha1.WorkloadIsolationSpec) { spec.A.Namespace = "Tenant_A" },
		"identical sides":   func(spec *srev1alpha1.WorkloadIsolationSpec) { spec.B = *spec.A.DeepCopy() },
	}

	for name, damage := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			isolation := gatewayFromDashboard()
			damage(&isolation.Spec)

			if err := testClient.Create(t.Context(), isolation, client.DryRunAll); !apierrors.IsInvalid(err) {
				t.Errorf("error = %v, want the request to be rejected as invalid", err)
			}
		})
	}
}

func TestAPIServerRejectsEditingActiveIsolation(t *testing.T) {
	t.Parallel()

	isolation := createIsolation(t)
	isolation.Spec.B.Namespace = "somewhere-else"

	if err := testClient.Update(t.Context(), isolation); !apierrors.IsInvalid(err) {
		t.Errorf("error = %v, want the edit to be rejected as invalid", err)
	}
}

func installAdmissionPolicy(t *testing.T) {
	t.Helper()

	raw, err := os.ReadFile("../../config/admission/protected_namespaces.yaml")
	must(t, err)

	for document := range strings.SplitSeq(string(raw), "\n---\n") {
		object := &unstructured.Unstructured{}
		must(t, yaml.Unmarshal([]byte(document), object))
		must(t, testClient.Create(t.Context(), object))
	}
}

func wantPolicyFailure(t *testing.T, isolation *srev1alpha1.WorkloadIsolation, reason string) {
	t.Helper()
	mustGet(t, isolation)

	condition := meta.FindStatusCondition(isolation.Status.Conditions, srev1alpha1.ConditionPolicyApplied)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != reason {
		t.Errorf("condition = %+v, want False with reason %s", condition, reason)
	}
}

func wantWarning(t *testing.T, isolation *srev1alpha1.WorkloadIsolation, message string) {
	t.Helper()
	mustGet(t, isolation)

	warning := meta.FindStatusCondition(isolation.Status.Conditions, srev1alpha1.ConditionWarning)
	if warning == nil || warning.Status != metav1.ConditionTrue || !strings.Contains(warning.Message, message) {
		t.Errorf("warning = %+v, want one containing %q", warning, message)
	}
}

func createIsolation(t *testing.T) *srev1alpha1.WorkloadIsolation {
	t.Helper()

	isolation := gatewayFromDashboard()
	isolation.Name = ""
	isolation.GenerateName = "isolation-"
	isolation.Spec.A.Namespace = createNamespace(t)
	isolation.Spec.B.Namespace = createNamespace(t)
	must(t, testClient.Create(t.Context(), isolation))

	return isolation
}

func createNamespace(t *testing.T) string {
	t.Helper()

	namespace := &corev1.Namespace{GenerateName: "tenant-"}
	must(t, testClient.Create(t.Context(), namespace))

	return namespace.Name
}

func createPod(t *testing.T, namespace, app string, changes ...func(*corev1.Pod)) {
	t.Helper()

	pod := &corev1.Pod{
		Name:      app,
		Namespace: namespace,
		Labels:    map[string]string{"app": app},
		Spec:      corev1.PodSpec{Containers: []corev1.Container{{Name: app, Image: "unused"}}},
	}
	for _, change := range changes {
		change(pod)
	}

	must(t, testClient.Create(t.Context(), pod))
}

func getPolicy(t *testing.T, name string) *policyv1beta1.ClusterNetworkPolicy {
	t.Helper()

	policy := &policyv1beta1.ClusterNetworkPolicy{}
	must(t, testClient.Get(t.Context(), client.ObjectKey{Name: name}, policy))

	return policy
}

func reconcile(t *testing.T, isolation *srev1alpha1.WorkloadIsolation) error {
	t.Helper()

	reconciler := &WorkloadIsolationReconciler{Client: testClient}
	_, err := reconciler.Reconcile(context.WithoutCancel(t.Context()), ctrl.Request{Name: isolation.Name})

	return err
}

func mustReconcile(t *testing.T, isolation *srev1alpha1.WorkloadIsolation) {
	t.Helper()
	must(t, reconcile(t, isolation))
}

func mustGet(t *testing.T, isolation *srev1alpha1.WorkloadIsolation) {
	t.Helper()
	must(t, testClient.Get(t.Context(), client.ObjectKeyFromObject(isolation), isolation))
}

func must(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}
