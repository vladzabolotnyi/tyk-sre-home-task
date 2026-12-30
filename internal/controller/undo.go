package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
	"github.com/vladzabolotnyi/tyk-sre-home-task/internal/hardening"
)

const (
	reasonUndoing = "Undoing"
	reasonUndone  = "Undone"
	reasonStuck   = "NeedsAttention"
)

func (r *WorkloadHardeningReconciler) undo(
	ctx context.Context, request *srev1alpha1.WorkloadHardening,
) (ctrl.Result, error) {
	undone := meta.FindStatusCondition(request.Status.Conditions, srev1alpha1.ConditionUndone)
	if undone != nil && undone.Reason == reasonCompleted {
		return ctrl.Result{}, nil
	}

	var stepErr error

	if undone == nil {
		queueUndo(request)
	} else {
		stepErr = r.takeUndoStep(ctx, request)
	}

	if err := errors.Join(stepErr, r.Status().Update(ctx, request)); err != nil {
		return ctrl.Result{}, fmt.Errorf("undo hardening: %w", err)
	}

	return ctrl.Result{RequeueAfter: rolloutCheckInterval}, nil
}

func queueUndo(request *srev1alpha1.WorkloadHardening) {
	reports := request.Status.Workloads

	// Apps that the change may have broken are restored first.
	slices.SortStableFunc(reports, func(a, b srev1alpha1.WorkloadReport) int {
		return undoOrder(a.Result) - undoOrder(b.Result)
	})

	for i := range reports {
		queueUndoOf(&reports[i])
	}

	setApplied(request, metav1.ConditionFalse, reasonUndoing, "The changes are being undone.")
	setUndone(request, metav1.ConditionFalse, reasonInProgress, "Restoring one workload at a time.")
}

func undoOrder(result srev1alpha1.RolloutResult) int {
	if result == srev1alpha1.ResultFailed || result == srev1alpha1.ResultRollingOut {
		return 0
	}

	return 1
}

func queueUndoOf(report *srev1alpha1.WorkloadReport) {
	if report.Result == srev1alpha1.ResultPending {
		skip(report, "it was never changed")

		return
	}

	mayBeBroken := undoOrder(report.Result) == 0
	if !mayBeBroken && report.Result != srev1alpha1.ResultHealthy {
		return
	}

	report.Reason = ""
	if mayBeBroken && report.Kind == kindStatefulSet {
		report.Reason = "if a pod stays broken, delete it: a StatefulSet does not replace it by itself"
	}

	report.Result = srev1alpha1.ResultPending
	report.StartedAt, report.HealthySince = nil, nil
}

func (r *WorkloadHardeningReconciler) takeUndoStep(
	ctx context.Context, request *srev1alpha1.WorkloadHardening,
) error {
	report := nextReport(request)
	if report == nil {
		setApplied(request, metav1.ConditionFalse, reasonUndone, "The changes were undone.")
		setUndone(request, metav1.ConditionTrue, reasonCompleted, fmt.Sprintf(
			"%d restored. Workloads marked Skipped were left as they are, for the reason given.",
			countWith(&request.Status, srev1alpha1.ResultUndone)))

		return nil
	}

	setUndone(request, metav1.ConditionFalse, reasonInProgress, "Restoring one workload at a time.")

	if report.Result == srev1alpha1.ResultRollingOut {
		return r.restore(ctx, request, report)
	}

	busy, err := r.isBusy(ctx, request, report)
	if err != nil {
		return err
	}

	if busy {
		setUndone(request, metav1.ConditionFalse, reasonInProgress, waitingForOther(report))

		return nil
	}

	report.Result = srev1alpha1.ResultRollingOut

	return nil
}

func (r *WorkloadHardeningReconciler) restore(
	ctx context.Context, request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
) error {
	target, err := getPatchable(ctx, r.Live, report.Kind, keyOf(report))
	if apierrors.IsNotFound(err) {
		skip(report, "it was deleted")

		return nil
	}

	if err != nil {
		return err
	}

	original := target.object.DeepCopyObject()

	switch removed := hardening.Undo(target.pod, report.Changes); {
	case len(removed) == 0:
		return r.watchRestored(ctx, request, report, &target)
	case r.timedOut(request, report):
		skip(report, "something keeps putting the settings back")

		return nil
	default:
	}

	err = r.patch(ctx, original, &target, report)
	if errors.Is(err, errRefused) {
		skip(report, err.Error())

		return nil
	}

	if err != nil {
		setUndone(request, metav1.ConditionFalse, reasonInProgress, "Trying again: "+err.Error())
	}

	return err
}

// Waits for as long as it takes. Giving up would leave the remaining workloads
// changed, and going on could take down one app after another.
func (r *WorkloadHardeningReconciler) watchRestored(
	ctx context.Context, request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
	target *workload,
) error {
	r.startClock(report)

	pods, err := r.podsOf(ctx, target)
	if err != nil {
		return err
	}

	hint := ""
	if target.blocked != "" {
		hint = ", and " + target.blocked
	}

	switch stable := r.isStable(report, target, pods); {
	case stable:
		report.Result, report.Reason = srev1alpha1.ResultUndone, ""
	case report.HealthySince == nil && r.timedOut(request, report):
		setUndone(request, metav1.ConditionFalse, reasonStuck, fmt.Sprintf(
			"Waiting for %s %s/%s: its changes were removed, but it is %s%s. The rest continues once it is healthy.",
			report.Kind, report.Namespace, report.Name, notHealthy(request, target, pods), hint))
	default:
	}

	return nil
}

func setUndone(
	request *srev1alpha1.WorkloadHardening, conditionStatus metav1.ConditionStatus, reason, message string,
) {
	setCondition(request, srev1alpha1.ConditionUndone, conditionStatus, reason, message)
}
