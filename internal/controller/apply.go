package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
	"github.com/vladzabolotnyi/tyk-sre-home-task/internal/hardening"
)

const (
	rolloutCheckInterval = 5 * time.Second

	// An app without a readiness probe counts as ready until the moment it crashes.
	healthyFor = 20 * time.Second

	fieldOwner = "tyk-sre-tool"

	reasonInProgress = "InProgress"
	reasonCompleted  = "Completed"
	reasonFailed     = "RolloutFailed"
	reasonTooMany    = "TooManyWorkloads"
)

func (r *WorkloadHardeningReconciler) apply(
	ctx context.Context, request *srev1alpha1.WorkloadHardening,
) (ctrl.Result, error) {
	applied := meta.FindStatusCondition(request.Status.Conditions, srev1alpha1.ConditionApplied)
	if applied != nil && applied.Reason != reasonInProgress {
		return ctrl.Result{}, nil
	}

	if err := r.takeStep(ctx, request); err != nil {
		return ctrl.Result{}, fmt.Errorf("apply hardening: %w", err)
	}

	if err := r.Status().Update(ctx, request); err != nil {
		return ctrl.Result{}, fmt.Errorf("save progress: %w", err)
	}

	return ctrl.Result{RequeueAfter: rolloutCheckInterval}, nil
}

func (r *WorkloadHardeningReconciler) takeStep(
	ctx context.Context,
	request *srev1alpha1.WorkloadHardening,
) error {
	if meta.FindStatusCondition(request.Status.Conditions, srev1alpha1.ConditionApplied) == nil {
		return r.queueWorkloads(ctx, request)
	}

	if current := firstWith(&request.Status, srev1alpha1.ResultRollingOut); current != nil {
		return r.rollOut(ctx, request, current)
	}

	if next := firstWith(&request.Status, srev1alpha1.ResultPending); next != nil {
		return r.begin(ctx, request, next)
	}

	setApplied(request, metav1.ConditionTrue, reasonCompleted, "Every change was applied and stayed healthy.")

	return nil
}

func (r *WorkloadHardeningReconciler) queueWorkloads(
	ctx context.Context, request *srev1alpha1.WorkloadHardening,
) error {
	if err := r.preview(ctx, request); err != nil {
		return err
	}

	if request.Status.ToPatch+request.Status.ToReport > maxReportedWorkloads {
		setApplied(request, metav1.ConditionFalse, reasonTooMany,
			fmt.Sprintf("Nothing was changed: one request can cover at most %d workloads.", maxReportedWorkloads))

		return nil
	}

	for i := range request.Status.Workloads {
		if report := &request.Status.Workloads[i]; report.Action == srev1alpha1.ActionPatch {
			report.Result = srev1alpha1.ResultPending
		}
	}

	setApplied(request, metav1.ConditionFalse, reasonInProgress, "Changing one workload at a time.")

	return nil
}

// Only records that the change is starting. The patch waits for the next step, so
// that a restart in between can never leave a changed workload unwatched.
func (r *WorkloadHardeningReconciler) begin(
	ctx context.Context, request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
) error {
	target, err := getPatchable(ctx, r.Live, report.Kind, keyOf(report))
	if apierrors.IsNotFound(err) {
		skip(report, "it was deleted before its turn")

		return nil
	}

	if err != nil {
		return err
	}

	plan := hardening.Harden(target.pod, &request.Spec.Defaults)

	switch {
	case target.blocked != "":
		skip(report, target.blocked)
	case len(plan.Changes) == 0:
		skip(report, "nothing was missing any more")
	case !isRolledOut(target.object):
		skip(report, "it was not healthy before the change")
	default:
		report.Changes, report.Findings = plan.Changes, plan.Findings
		report.Result = srev1alpha1.ResultRollingOut
		report.StartedAt = new(metav1.NewTime(r.Now()))
	}

	return nil
}

func (r *WorkloadHardeningReconciler) rollOut(
	ctx context.Context, request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
) error {
	target, err := getPatchable(ctx, r.Live, report.Kind, keyOf(report))
	if apierrors.IsNotFound(err) {
		skip(report, "it was deleted during the rollout")

		return nil
	}

	if err != nil {
		return err
	}

	original := target.object.DeepCopyObject()

	switch missing := len(hardening.Harden(target.pod, &request.Spec.Defaults).Changes) > 0; {
	case missing && r.timedOut(request, report):
		stop(request, report, "something keeps undoing the change")

		return nil
	case missing:
		return r.patch(ctx, request, report, original, target.object)
	default:
		return r.watch(ctx, request, report, &target)
	}
}

func (r *WorkloadHardeningReconciler) watch(
	ctx context.Context, request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
	target *workload,
) error {
	pods, err := r.podsOf(ctx, target)
	if err != nil {
		return err
	}

	switch {
	case isRolledOut(target.object) && !crashedSince(pods, r.Now().Add(-healthyFor)):
		r.confirmHealthy(report)
	case r.timedOut(request, report):
		stop(request, report, fmt.Sprintf("not healthy after %ds%s",
			request.Spec.RolloutTimeoutSeconds, waitingReason(pods)))
	default:
		report.HealthySince = nil
	}

	return nil
}

func (r *WorkloadHardeningReconciler) timedOut(
	request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
) bool {
	timeout := time.Duration(request.Spec.RolloutTimeoutSeconds) * time.Second

	return r.Now().Sub(report.StartedAt.Time) > timeout
}

func (r *WorkloadHardeningReconciler) patch(
	ctx context.Context, request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
	original runtime.Object, hardened client.Object,
) error {
	base, isObject := original.(client.Object)
	if !isObject {
		return fmt.Errorf("%w: %s", errNotPatchable, report.Kind)
	}

	patch := client.StrategicMergeFrom(base, client.MergeFromWithOptimisticLock{})

	err := r.Patch(ctx, hardened, patch, client.FieldOwner(fieldOwner))
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
		stop(request, report, "Kubernetes refused the change: "+err.Error())

		return nil
	}

	if err != nil {
		return fmt.Errorf("patch %s %s: %w", report.Kind, keyOf(report), err)
	}

	logf.FromContext(ctx).Info("Hardened workload",
		"kind", report.Kind, "workload", keyOf(report), "changes", report.Changes)

	return nil
}

func (r *WorkloadHardeningReconciler) confirmHealthy(report *srev1alpha1.WorkloadReport) {
	if report.HealthySince == nil {
		report.HealthySince = new(metav1.NewTime(r.Now()))
	}

	if r.Now().Sub(report.HealthySince.Time) >= healthyFor {
		report.Result = srev1alpha1.ResultHealthy
	}
}

func (r *WorkloadHardeningReconciler) podsOf(ctx context.Context, target *workload) ([]corev1.Pod, error) {
	var pods corev1.PodList

	err := r.Live.List(ctx, &pods, client.InNamespace(target.object.GetNamespace()),
		client.MatchingLabelsSelector{Selector: labels.SelectorFromSet(target.labels)})
	if err != nil {
		return nil, fmt.Errorf("list pods of %s: %w", target.object.GetName(), err)
	}

	return pods.Items, nil
}

func stop(request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport, reason string) {
	report.Result = srev1alpha1.ResultFailed
	report.Reason = reason

	for i := range request.Status.Workloads {
		if waiting := &request.Status.Workloads[i]; waiting.Result == srev1alpha1.ResultPending {
			skip(waiting, "the run stopped at an earlier failure")
		}
	}

	undo := fmt.Sprintf("kubectl -n %s rollout undo %s/%s",
		report.Namespace, strings.ToLower(report.Kind), report.Name)
	if report.Kind == kindStatefulSet {
		undo += ", then delete its broken pod, because a StatefulSet does not replace that by itself"
	}

	setApplied(request, metav1.ConditionFalse, reasonFailed, fmt.Sprintf(
		"Stopped at %s %s/%s: %s. To undo its change: %s",
		report.Kind, report.Namespace, report.Name, reason, undo))
}

func skip(report *srev1alpha1.WorkloadReport, reason string) {
	report.Result = srev1alpha1.ResultSkipped
	report.Reason = reason
}

func firstWith(
	status *srev1alpha1.WorkloadHardeningStatus, result srev1alpha1.RolloutResult,
) *srev1alpha1.WorkloadReport {
	for i := range status.Workloads {
		if status.Workloads[i].Result == result {
			return &status.Workloads[i]
		}
	}

	return nil
}

func keyOf(report *srev1alpha1.WorkloadReport) client.ObjectKey {
	return client.ObjectKey{Namespace: report.Namespace, Name: report.Name}
}

func setApplied(
	request *srev1alpha1.WorkloadHardening, conditionStatus metav1.ConditionStatus, reason, message string,
) {
	meta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{
		Type:               srev1alpha1.ConditionApplied,
		Status:             conditionStatus,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: request.Generation,
	})
}
