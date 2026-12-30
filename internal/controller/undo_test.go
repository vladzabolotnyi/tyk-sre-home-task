package controller

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

func TestUndoRestoresOneWorkloadAtATime(t *testing.T) {
	t.Parallel()

	run := startRun(t, "first", "second")
	original := run.deployment("first").Spec.Template
	run.applyTo("first", "second")

	run.switchToUndo()
	run.steps(3)
	run.wantUntouched("first")
	run.wantHardened("second")

	run.steps(3)
	run.wantHardened("second")

	run.becomeHealthy("first")
	run.waitUntilTrusted()
	run.wantResult("first", srev1alpha1.ResultUndone)
	run.steps(2)
	run.wantUntouched("second")

	run.becomeHealthy("second")
	run.waitUntilTrusted()
	run.steps(1)
	run.wantUndone(reasonCompleted)
	run.wantOutcome(reasonUndone)

	if restored := run.deployment("first").Spec.Template; !equality.Semantic.DeepEqual(restored, original) {
		t.Errorf("template = %+v, want %+v", restored, original)
	}
}

func TestUndoStartsWithAppThatBroke(t *testing.T) {
	t.Parallel()

	run := startRun(t, "a-fine", "b-broken", "c-untouched")
	run.applyTo("a-fine")
	run.steps(2)
	run.wantHardened("b-broken")
	run.clock = run.clock.Add(time.Hour)
	run.steps(1)
	run.wantResult("b-broken", srev1alpha1.ResultFailed)

	run.switchToUndo()
	run.steps(3)
	run.wantUntouched("b-broken")
	run.wantHardened("a-fine")
	run.wantResult("c-untouched", srev1alpha1.ResultSkipped)
}

func TestUndoWaitsForUnhealthyAppInsteadOfGivingUp(t *testing.T) {
	t.Parallel()

	run := startRun(t, "first", "second")
	run.applyTo("first", "second")
	run.switchToUndo()
	run.steps(3)
	run.clock = run.clock.Add(time.Hour)
	run.steps(3)
	run.wantUndone(reasonStuck)
	run.wantHardened("second")

	run.becomeHealthy("first")
	run.waitUntilTrusted()
	run.steps(2)
	run.wantUndone(reasonInProgress)
	run.wantUntouched("second")
}

func TestUndoContinuesAfterLongPause(t *testing.T) {
	t.Parallel()

	run := startRun(t, "paused")
	run.applyTo("paused")
	run.switchToUndo()
	run.steps(2)
	run.wantResult("paused", srev1alpha1.ResultRollingOut)
	run.wantHardened("paused")

	run.clock = run.clock.Add(time.Hour)
	run.steps(1)
	run.wantUntouched("paused")

	run.becomeHealthy("paused")
	run.waitUntilTrusted()
	run.wantResult("paused", srev1alpha1.ResultUndone)
}

func TestUndoInterruptsRunningApply(t *testing.T) {
	t.Parallel()

	run := startRun(t, "first", "second")
	run.steps(3)
	run.wantHardened("first")

	run.switchToUndo()
	run.steps(3)
	run.wantUntouched("first")
	run.wantUntouched("second")
	run.wantResult("second", srev1alpha1.ResultSkipped)
}

func TestUndoKeepsLaterEdits(t *testing.T) {
	t.Parallel()

	run := startRun(t, "tuned")
	run.applyTo("tuned")

	tuned := run.deployment("tuned")
	tuned.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
	must(t, testClient.Update(t.Context(), tuned))

	run.switchToUndo()
	run.steps(3)
	run.wantUntouched("tuned")

	limits := run.deployment("tuned").Spec.Template.Spec.Containers[0].Resources.Limits
	if got := limits.Memory().String(); got != "2Gi" {
		t.Errorf("memory limit = %s, want the later edit 2Gi", got)
	}
}

func TestUndoRestoresPausedAppAndWaitsForIt(t *testing.T) {
	t.Parallel()

	run := startRun(t, "paused")
	run.applyTo("paused")

	paused := run.deployment("paused")
	paused.Spec.Paused = true
	must(t, testClient.Update(t.Context(), paused))

	run.switchToUndo()
	run.steps(3)
	run.wantUntouched("paused")

	run.clock = run.clock.Add(time.Hour)
	run.steps(1)
	run.wantUndone(reasonStuck)
}

func TestApplyRecordsNewChangesBeforeMakingThem(t *testing.T) {
	t.Parallel()

	run := startRun(t, "growing")
	run.steps(2)

	growing := run.deployment("growing")
	growing.Spec.Template.Spec.Containers = append(growing.Spec.Template.Spec.Containers,
		corev1.Container{Name: "sidecar", Image: "unused"})
	must(t, testClient.Update(t.Context(), growing))

	run.steps(1)
	run.wantUntouched("growing")
	run.steps(1)
	run.wantHardened("growing")

	run.switchToUndo()
	run.steps(3)

	if sidecar := run.deployment("growing").Spec.Template.Spec.Containers[1]; sidecar.SecurityContext != nil {
		t.Errorf("sidecar security context = %+v, want it undone", sidecar.SecurityContext)
	}
}

func TestAPIServerRejectsUndoOfRequestThatWasNeverApplied(t *testing.T) {
	t.Parallel()

	created := newHardening(&srev1alpha1.WorkloadHardeningSpec{
		Mode: srev1alpha1.ModeUndo, Namespaces: []string{"default"},
	})
	if err := testClient.Create(t.Context(), created); !apierrors.IsInvalid(err) {
		t.Errorf("create error = %v, want it rejected as invalid", err)
	}

	previewed := newHardening(&srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{"default"}})
	must(t, testClient.Create(t.Context(), previewed))
	previewed.Spec.Mode = srev1alpha1.ModeUndo

	if err := testClient.Update(t.Context(), previewed); !apierrors.IsInvalid(err) {
		t.Errorf("update error = %v, want it rejected as invalid", err)
	}
}

func (run *hardeningRun) applyTo(names ...string) {
	run.t.Helper()
	run.steps(1)

	for _, name := range names {
		run.steps(2)
		run.wantHardened(name)
		run.becomeHealthy(name)
		run.waitUntilTrusted()
		run.wantResult(name, srev1alpha1.ResultHealthy)
	}
}

func (run *hardeningRun) switchToUndo() {
	run.t.Helper()

	run.request.Spec.Mode = srev1alpha1.ModeUndo
	must(run.t, testClient.Update(run.t.Context(), run.request))
}

func (run *hardeningRun) wantUndone(reason string) {
	run.t.Helper()

	undone := meta.FindStatusCondition(run.request.Status.Conditions, srev1alpha1.ConditionUndone)
	if undone == nil || undone.Reason != reason {
		run.t.Fatalf("undone = %+v, want reason %s", undone, reason)
	}
}
