package controller

import (
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

func TestApplyChangesOneWorkloadAtATime(t *testing.T) {
	t.Parallel()

	run := startRun(t, "first", "second")

	run.steps(3)
	run.wantHardened("first")
	run.wantUntouched("second")

	run.steps(3)
	run.wantUntouched("second")

	run.becomeHealthy("first")
	run.waitUntilTrusted()
	run.steps(3)
	run.wantHardened("second")

	run.becomeHealthy("second")
	run.waitUntilTrusted()
	run.steps(2)
	run.wantOutcome(reasonCompleted)
}

func TestApplyStopsAtFirstFailure(t *testing.T) {
	t.Parallel()

	run := startRun(t, "first", "second")

	run.steps(3)
	run.clock = run.clock.Add(time.Hour)
	run.steps(3)

	run.wantOutcome(reasonFailed)
	run.wantResult("first", srev1alpha1.ResultFailed)
	run.wantResult("second", srev1alpha1.ResultSkipped)
	run.wantUntouched("second")

	applied := meta.FindStatusCondition(run.request.Status.Conditions, srev1alpha1.ConditionApplied)
	if undo := "kubectl -n " + run.namespace + " rollout undo deployment/first"; !strings.Contains(applied.Message, undo) {
		t.Errorf("message = %q, want it to contain %q", applied.Message, undo)
	}
}

func TestApplyDoesNotTrustAppThatCrashesAfterStarting(t *testing.T) {
	t.Parallel()

	run := startRun(t, "crasher")
	run.steps(3)

	run.becomeHealthy("crasher")
	run.steps(1)
	run.becomeUnhealthy("crasher")
	run.waitUntilTrusted()
	run.wantResult("crasher", srev1alpha1.ResultRollingOut)

	run.becomeHealthy("crasher")
	run.steps(1)
	run.wantResult("crasher", srev1alpha1.ResultRollingOut)
}

func TestApplyNoticesCrashThatRestartedQuickly(t *testing.T) {
	t.Parallel()

	run := startRun(t, "flaky")
	run.steps(3)
	run.becomeHealthy("flaky")
	run.steps(1)

	run.clock = run.clock.Add(healthyFor + time.Second)
	createPod(t, run.namespace, "flaky")

	pod := &corev1.Pod{}
	must(t, testClient.Get(t.Context(), client.ObjectKey{Namespace: run.namespace, Name: "flaky"}, pod))

	crash := &corev1.ContainerStateTerminated{FinishedAt: metav1.NewTime(run.clock.Add(-2 * time.Second))}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "flaky", Ready: true, RestartCount: 1, Image: "unused", ImageID: "unused",
		LastTerminationState: corev1.ContainerState{Terminated: crash},
	}}
	must(t, testClient.Status().Update(t.Context(), pod))

	run.steps(1)
	run.wantResult("flaky", srev1alpha1.ResultRollingOut)
}

func TestApplySkipsWorkloadThatWasAlreadyUnhealthy(t *testing.T) {
	t.Parallel()

	run := startRun(t, "broken")
	run.becomeUnhealthy("broken")
	run.steps(3)

	run.wantResult("broken", srev1alpha1.ResultSkipped)
	run.wantUntouched("broken")
	run.steps(1)
	run.wantOutcome(reasonPartial)
}

func TestApplyNeverSharesWorkloadWithAnotherRequest(t *testing.T) {
	t.Parallel()

	first := startRun(t, "shared")
	second := *first
	second.request = newHardening(&srev1alpha1.WorkloadHardeningSpec{
		Mode: srev1alpha1.ModeApply, Namespaces: []string{first.namespace},
	})
	must(t, testClient.Create(t.Context(), second.request))

	first.steps(2)
	second.steps(3)
	second.wantResult("shared", srev1alpha1.ResultPending)

	first.steps(1)
	first.becomeHealthy("shared")
	first.waitUntilTrusted()
	second.steps(1)
	second.wantResult("shared", srev1alpha1.ResultSkipped)

	second.switchToUndo()
	second.steps(4)
	second.wantUndone(reasonCompleted)
	first.wantHardened("shared")
}

func TestApplyIgnoresForgedStatus(t *testing.T) {
	t.Parallel()

	run := startRun(t)
	victim := startRun(t, "victim")

	run.steps(1)
	run.request.Status.Workloads = []srev1alpha1.WorkloadReport{{
		Kind: kindDeployment, Namespace: victim.namespace, Name: "victim",
		Action: srev1alpha1.ActionPatch, Result: srev1alpha1.ResultRollingOut,
	}}
	must(t, testClient.Status().Update(t.Context(), run.request))

	run.steps(1)
	run.wantResult("victim", srev1alpha1.ResultSkipped)
	victim.wantUntouched("victim")
}

func TestApplyGivesUpWhenChangeKeepsBeingUndone(t *testing.T) {
	t.Parallel()

	run := startRun(t, "contested")
	run.steps(3)

	deployment := run.deployment("contested")
	deployment.Spec.Template.Spec = newDeployment(run.namespace, "contested").Spec.Template.Spec
	must(t, testClient.Update(t.Context(), deployment))

	run.clock = run.clock.Add(time.Hour)
	run.steps(1)
	run.wantOutcome(reasonFailed)
	run.wantUntouched("contested")
}

func TestApplyContinuesAfterLongPause(t *testing.T) {
	t.Parallel()

	run := startRun(t, "paused")
	run.steps(2)
	run.wantResult("paused", srev1alpha1.ResultRollingOut)
	run.wantUntouched("paused")

	run.clock = run.clock.Add(time.Hour)
	run.steps(1)
	run.wantHardened("paused")

	run.becomeHealthy("paused")
	run.waitUntilTrusted()
	run.wantResult("paused", srev1alpha1.ResultHealthy)
}

func TestApplyReportsInvalidSelector(t *testing.T) {
	t.Parallel()

	run := startRun(t, "app")
	run.request = newHardening(&srev1alpha1.WorkloadHardeningSpec{
		Mode: srev1alpha1.ModeApply, Namespaces: []string{run.namespace},
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "not a label value!"}},
	})
	must(t, testClient.Create(t.Context(), run.request))

	run.steps(3)
	run.wantOutcome(reasonBadSelector)
	run.wantUntouched("app")
}

func TestApplyRunsOnlyOnce(t *testing.T) {
	t.Parallel()

	run := startRun(t)
	run.steps(2)
	run.wantOutcome(reasonNoWorkloads)

	run.addHealthyDeployment("latecomer")
	run.steps(3)
	run.wantUntouched("latecomer")
}

func TestAPIServerRejectsGoingBackToPreview(t *testing.T) {
	t.Parallel()

	run := startRun(t)
	run.request.Spec.Mode = srev1alpha1.ModePreview

	if err := testClient.Update(t.Context(), run.request); !apierrors.IsInvalid(err) {
		t.Errorf("error = %v, want the change to be rejected as invalid", err)
	}
}

type hardeningRun struct {
	t         *testing.T
	namespace string
	request   *srev1alpha1.WorkloadHardening
	clock     time.Time
}

func startRun(t *testing.T, deployments ...string) *hardeningRun {
	t.Helper()

	run := &hardeningRun{t: t, namespace: createNamespace(t), clock: time.Now(), request: nil}
	for _, name := range deployments {
		run.addHealthyDeployment(name)
	}

	run.request = newHardening(&srev1alpha1.WorkloadHardeningSpec{
		Mode: srev1alpha1.ModeApply, Namespaces: []string{run.namespace},
	})
	must(t, testClient.Create(t.Context(), run.request))

	return run
}

func (run *hardeningRun) steps(count int) {
	run.t.Helper()

	reconciler := &WorkloadHardeningReconciler{
		Client: testClient, Live: testClient, Now: func() time.Time { return run.clock },
	}

	for range count {
		_, err := reconciler.Reconcile(run.t.Context(), ctrl.Request{Name: run.request.Name})
		must(run.t, err)
	}

	must(run.t, testClient.Get(run.t.Context(), client.ObjectKeyFromObject(run.request), run.request))
}

func (run *hardeningRun) waitUntilTrusted() {
	run.t.Helper()
	run.steps(1)
	run.clock = run.clock.Add(healthyFor + time.Second)
	run.steps(1)
}

func (run *hardeningRun) addHealthyDeployment(name string) {
	run.t.Helper()
	must(run.t, testClient.Create(run.t.Context(), newDeployment(run.namespace, name)))
	run.becomeHealthy(name)
}

func (run *hardeningRun) becomeHealthy(name string) {
	run.t.Helper()
	run.setAvailable(name, 1)
}

func (run *hardeningRun) becomeUnhealthy(name string) {
	run.t.Helper()
	run.setAvailable(name, 0)
}

func (run *hardeningRun) setAvailable(name string, available int32) {
	run.t.Helper()

	deployment := run.deployment(name)
	deployment.Status = appsv1.DeploymentStatus{
		ObservedGeneration: deployment.Generation,
		Replicas:           1, UpdatedReplicas: 1, ReadyReplicas: available, AvailableReplicas: available,
	}
	must(run.t, testClient.Status().Update(run.t.Context(), deployment))
}

func (run *hardeningRun) deployment(name string) *appsv1.Deployment {
	run.t.Helper()

	deployment := &appsv1.Deployment{}
	must(run.t, testClient.Get(run.t.Context(), client.ObjectKey{Namespace: run.namespace, Name: name}, deployment))

	return deployment
}

func (run *hardeningRun) wantHardened(name string) {
	run.t.Helper()

	if run.deployment(name).Spec.Template.Spec.Containers[0].SecurityContext == nil {
		run.t.Fatalf("%s was not hardened", name)
	}
}

func (run *hardeningRun) wantUntouched(name string) {
	run.t.Helper()

	if run.deployment(name).Spec.Template.Spec.Containers[0].SecurityContext != nil {
		run.t.Fatalf("%s was hardened too early", name)
	}
}

func (run *hardeningRun) wantResult(name string, want srev1alpha1.RolloutResult) {
	run.t.Helper()

	for i := range run.request.Status.Workloads {
		if report := &run.request.Status.Workloads[i]; report.Name == name {
			if report.Result != want {
				run.t.Fatalf("%s result = %s (%s), want %s", name, report.Result, report.Reason, want)
			}

			return
		}
	}

	run.t.Fatalf("%s is missing from status", name)
}

func (run *hardeningRun) wantOutcome(reason string) {
	run.t.Helper()

	applied := meta.FindStatusCondition(run.request.Status.Conditions, srev1alpha1.ConditionApplied)
	if applied == nil || applied.Reason != reason {
		run.t.Fatalf("applied = %+v, want reason %s", applied, reason)
	}
}
