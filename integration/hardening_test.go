//go:build integration

package integration

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

const (
	nonRootUser           = 1000
	rolloutTimeoutSeconds = 30
	// Exits as soon as hardening takes privileges away, like an app that needs them.
	serveUnlessHardened = "! grep -q NoNewPrivs:.1 /proc/self/status && exec /agnhost netexec"
)

func TestHardeningHealthyAppsAndUndo(t *testing.T) {
	t.Parallel()

	var (
		runsAsRoot *appsv1.Deployment
		runsAsUser *appsv1.StatefulSet
		hardening  *srev1alpha1.WorkloadHardening
	)

	testEnv.Test(t, features.New("harden and undo").
		Setup(step(func(t *testing.T, cfg *envconf.Config) {
			namespace := newNamespace(t, cfg)
			hardening = newHardening(namespace)
			deleteAfterTest(t, cfg, hardening)

			runsAsRoot = newDeployment(namespace, "runs-as-root")
			runsAsUser = newStatefulSet(namespace, "runs-as-user")
			runsAsUser.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To[int64](nonRootUser)}

			for _, app := range []k8s.Object{runsAsRoot, runsAsUser} {
				create(t, cfg, app)
				readyPods(t, cfg, namespace, app.GetName())
			}
		})).
		Assess("both apps are hardened and healthy", step(func(t *testing.T, cfg *envconf.Config) {
			create(t, cfg, hardening)
			waitForReason(t, cfg, hardening, srev1alpha1.ConditionApplied, "Completed")
			wantResults(t, hardening, map[string]srev1alpha1.RolloutResult{
				runsAsRoot.Name: srev1alpha1.ResultHealthy,
				runsAsUser.Name: srev1alpha1.ResultHealthy,
			})
		})).
		Assess("only the app with a non-root user must run as non-root", step(func(t *testing.T, cfg *envconf.Config) {
			root, user := runsAsRoot.DeepCopy(), runsAsUser.DeepCopy()
			get(t, cfg, root)
			get(t, cfg, user)

			if got := root.Spec.Template.Spec.Containers[0].SecurityContext.RunAsNonRoot; got != nil {
				t.Errorf("%s: runAsNonRoot = %t, want it left out", root.Name, *got)
			}

			if got := user.Spec.Template.Spec.Containers[0].SecurityContext.RunAsNonRoot; !ptr.Deref(got, false) {
				t.Errorf("%s: runAsNonRoot is not true", user.Name)
			}
		})).
		Assess("undo restores both", step(func(t *testing.T, cfg *envconf.Config) {
			undo(t, cfg, hardening)
			wantTemplate(t, cfg, runsAsRoot)
			wantTemplate(t, cfg, runsAsUser)
		})).
		Feature())
}

func TestHardeningStopsAtAnAppThatBreaks(t *testing.T) {
	t.Parallel()

	var (
		breaks, next *appsv1.Deployment
		hardening    *srev1alpha1.WorkloadHardening
	)

	testEnv.Test(t, features.New("stop at a failure and undo").
		Setup(step(func(t *testing.T, cfg *envconf.Config) {
			namespace := newNamespace(t, cfg)
			hardening = newHardening(namespace)
			deleteAfterTest(t, cfg, hardening)

			breaks = newDeployment(namespace, "a-breaks")
			breaks.Spec.Template.Spec.Containers[0].Command = []string{"sh", "-c", serveUnlessHardened}
			next = newDeployment(namespace, "b-next")

			for _, app := range []*appsv1.Deployment{breaks, next} {
				create(t, cfg, app)
				readyPods(t, cfg, namespace, app.Name)
			}
		})).
		Assess("the run stops and says which app failed", step(func(t *testing.T, cfg *envconf.Config) {
			create(t, cfg, hardening)
			waitForReason(t, cfg, hardening, srev1alpha1.ConditionApplied, "RolloutFailed")
			wantResults(t, hardening, map[string]srev1alpha1.RolloutResult{
				breaks.Name: srev1alpha1.ResultFailed,
				next.Name:   srev1alpha1.ResultSkipped,
			})
			wantCounted(t, cfg, `tyk_sre_hardening_requests{mode="Apply",state="RolloutFailed"}`)
		})).
		Assess("the old pods still serve and the next app is untouched", step(func(t *testing.T, cfg *envconf.Config) {
			current := breaks.DeepCopy()
			get(t, cfg, current)

			if got := current.Status.AvailableReplicas; got != replicas {
				t.Errorf("%s has %d available pods, want %d", current.Name, got, replicas)
			}

			wantTemplate(t, cfg, next)
		})).
		Assess("undo repairs the broken app and skips the untouched one", step(func(t *testing.T, cfg *envconf.Config) {
			undo(t, cfg, hardening)
			wantResults(t, hardening, map[string]srev1alpha1.RolloutResult{
				breaks.Name: srev1alpha1.ResultUndone,
				next.Name:   srev1alpha1.ResultSkipped,
			})
			wantTemplate(t, cfg, breaks)
			readyPods(t, cfg, breaks.Namespace, breaks.Name)
		})).
		Feature())
}

func newHardening(namespace string) *srev1alpha1.WorkloadHardening {
	return &srev1alpha1.WorkloadHardening{
		Name: namespace,
		Spec: srev1alpha1.WorkloadHardeningSpec{
			Mode:                  srev1alpha1.ModeApply,
			Namespaces:            []string{namespace},
			RolloutTimeoutSeconds: rolloutTimeoutSeconds,
		},
	}
}

func undo(t *testing.T, cfg *envconf.Config, hardening *srev1alpha1.WorkloadHardening) {
	t.Helper()

	patch := k8s.Patch{PatchType: "application/merge-patch+json", Data: []byte(`{"spec":{"mode":"Undo"}}`)}

	err := cfg.Client().Resources().Patch(t.Context(), hardening, patch)
	if err != nil {
		t.Fatalf("switch to undo: %v", err)
	}

	waitForReason(t, cfg, hardening, srev1alpha1.ConditionUndone, "Completed")
}

func waitForReason(
	t *testing.T, cfg *envconf.Config, hardening *srev1alpha1.WorkloadHardening, condition, want string,
) {
	t.Helper()

	err := poll(t, conditions.New(cfg.Client().Resources()).ResourceMatch(hardening, func(k8s.Object) bool {
		current := meta.FindStatusCondition(hardening.Status.Conditions, condition)

		return current != nil && current.Reason == want
	}))
	if err != nil {
		t.Fatalf("%s is not %s: %v, status: %+v", condition, want, err, hardening.Status)
	}
}

func wantResults(
	t *testing.T, hardening *srev1alpha1.WorkloadHardening, want map[string]srev1alpha1.RolloutResult,
) {
	t.Helper()

	got := map[string]srev1alpha1.RolloutResult{}
	for _, report := range hardening.Status.Workloads {
		got[report.Name] = report.Result
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("results (-want +got):\n%s", diff)
	}
}

func wantTemplate(t *testing.T, cfg *envconf.Config, original k8s.Object) {
	t.Helper()

	current, ok := original.DeepCopyObject().(k8s.Object)
	if !ok {
		t.Fatalf("%T is not a Kubernetes object", original)
	}

	get(t, cfg, current)

	if diff := cmp.Diff(template(t, original), template(t, current)); diff != "" {
		t.Errorf("%s changed (-original +current):\n%s", original.GetName(), diff)
	}
}

func template(t *testing.T, obj k8s.Object) corev1.PodTemplateSpec {
	t.Helper()

	switch app := obj.(type) {
	case *appsv1.Deployment:
		return app.Spec.Template
	case *appsv1.StatefulSet:
		return app.Spec.Template
	default:
		t.Fatalf("%T has no pod template", obj)

		return corev1.PodTemplateSpec{}
	}
}
