package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

	reasonPartial     = "CompletedWithSkips"
	reasonNoWorkloads = "NoWorkloads"
	reasonBadSelector = "InvalidSelector"
)

var errRefused = errors.New("the API server refused the change")

func (r *WorkloadHardeningReconciler) apply(
	ctx context.Context, request *srev1alpha1.WorkloadHardening,
) (ctrl.Result, error) {
	applied := meta.FindStatusCondition(request.Status.Conditions, srev1alpha1.ConditionApplied)
	if applied != nil && applied.Reason != reasonInProgress {
		return ctrl.Result{}, nil
	}

	// Saved even after an error, so that status shows what went wrong.
	if err := errors.Join(r.takeStep(ctx, request), r.Status().Update(ctx, request)); err != nil {
		return ctrl.Result{}, fmt.Errorf("apply hardening: %w", err)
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

	report := nextReport(request)
	if report == nil {
		finishApply(request)

		return nil
	}

	setApplied(request, metav1.ConditionFalse, reasonInProgress, "Changing one workload at a time.")

	if report.Result == srev1alpha1.ResultRollingOut {
		return r.rollOut(ctx, request, report)
	}

	busy, err := r.isBusy(ctx, request, report)
	if err != nil {
		return err
	}

	if busy {
		setApplied(request, metav1.ConditionFalse, reasonInProgress, waitingForOther(report))

		return nil
	}

	return r.begin(ctx, request, report)
}

// Status can be edited by hand, so it must not lead to namespaces that were never requested.
func nextReport(request *srev1alpha1.WorkloadHardening) *srev1alpha1.WorkloadReport {
	for i := range request.Status.Workloads {
		if report := &request.Status.Workloads[i]; !slices.Contains(request.Spec.Namespaces, report.Namespace) {
			skip(report, "its namespace is not part of this request")
		}
	}

	if current := firstWith(&request.Status, srev1alpha1.ResultRollingOut); current != nil {
		return current
	}

	return firstWith(&request.Status, srev1alpha1.ResultPending)
}

// Two requests changing the same workload would both list the same settings as
// theirs, and undoing one would remove the settings of the other.
func (r *WorkloadHardeningReconciler) isBusy(
	ctx context.Context, request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
) (bool, error) {
	var requests srev1alpha1.WorkloadHardeningList
	if err := r.Live.List(ctx, &requests); err != nil {
		return false, fmt.Errorf("list other requests: %w", err)
	}

	return slices.ContainsFunc(requests.Items, func(other srev1alpha1.WorkloadHardening) bool {
		return other.UID != request.UID && slices.ContainsFunc(other.Status.Workloads,
			func(theirs srev1alpha1.WorkloadReport) bool {
				return theirs.Result == srev1alpha1.ResultRollingOut &&
					theirs.Kind == report.Kind && keyOf(&theirs) == keyOf(report)
			})
	}), nil
}

func waitingForOther(report *srev1alpha1.WorkloadReport) string {
	return fmt.Sprintf("Waiting for another request that is changing %s %s.", report.Kind, keyOf(report))
}

func finishApply(request *srev1alpha1.WorkloadHardening) {
	status := &request.Status
	skipped := countWith(status, srev1alpha1.ResultSkipped)
	summary := fmt.Sprintf("%d changed and stayed healthy, %d skipped, %d only reported, %d already compliant.",
		countWith(status, srev1alpha1.ResultHealthy), skipped, status.ToReport, status.Compliant)

	switch {
	case status.ToPatch+status.ToReport+status.Compliant == 0:
		setApplied(request, metav1.ConditionFalse, reasonNoWorkloads,
			"Nothing was changed: no workload matches. Check the namespaces and the selector.")
	case skipped > 0:
		setApplied(request, metav1.ConditionFalse, reasonPartial, summary)
	default:
		setApplied(request, metav1.ConditionTrue, reasonCompleted, summary)
	}
}

func countWith(status *srev1alpha1.WorkloadHardeningStatus, result srev1alpha1.RolloutResult) int {
	count := 0

	for i := range status.Workloads {
		if status.Workloads[i].Result == result {
			count++
		}
	}

	return count
}

func (r *WorkloadHardeningReconciler) queueWorkloads(
	ctx context.Context, request *srev1alpha1.WorkloadHardening,
) error {
	err := r.preview(ctx, request)
	if errors.Is(err, errBadSelector) {
		setApplied(request, metav1.ConditionFalse, reasonBadSelector, "Nothing was changed: "+err.Error())

		return nil
	}

	if err != nil {
		return err
	}

	if request.Status.ToPatch+request.Status.ToReport > int64(len(request.Status.Workloads)) {
		setApplied(request, metav1.ConditionFalse, reasonTooMany,
			"Nothing was changed: too many workloads for one request. Use fewer namespaces or a selector.")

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
	planned := *report
	planned.Changes, planned.Findings = plan.Changes, plan.Findings

	switch {
	case target.blocked != "":
		skip(report, target.blocked)
	case len(plan.Changes) == 0:
		skip(report, "nothing was missing any more")
	case sizeOf(&planned) > maxWorkloadBytes:
		skip(report, tooLargeToList)
	case !isRolledOut(target.object):
		skip(report, "it was not healthy before the change")
	default:
		report.Changes, report.Findings = plan.Changes, plan.Findings
		report.Result = srev1alpha1.ResultRollingOut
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
	missing := hardening.Harden(target.pod, &request.Spec.Defaults).Changes

	switch {
	case len(missing) == 0:
		return r.watch(ctx, request, report, &target)
	case r.timedOut(request, report):
		stop(request, report, "something keeps undoing the change")

		return nil
	case recordNew(report, missing):
		return nil
	default:
	}

	err = r.patch(ctx, original, &target, report)
	if errors.Is(err, errRefused) {
		stop(request, report, err.Error())

		return nil
	}

	if err != nil {
		setApplied(request, metav1.ConditionFalse, reasonInProgress, "Trying again: "+err.Error())
	}

	return err
}

// Undo can only remove what status lists, so a change must be saved there before it is made.
func recordNew(report *srev1alpha1.WorkloadReport, changes []string) bool {
	before := len(report.Changes)

	for _, change := range changes {
		if !slices.Contains(report.Changes, change) {
			report.Changes = append(report.Changes, change)
		}
	}

	return len(report.Changes) > before
}

func (r *WorkloadHardeningReconciler) watch(
	ctx context.Context, request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
	target *workload,
) error {
	r.startClock(report)

	pods, err := r.podsOf(ctx, target)
	if err != nil {
		return err
	}

	switch stable := r.isStable(report, target, pods); {
	case stable:
		report.Result = srev1alpha1.ResultHealthy
	case report.HealthySince == nil && r.timedOut(request, report):
		stop(request, report, notHealthy(request, target, pods))
	default:
	}

	return nil
}

func (r *WorkloadHardeningReconciler) isStable(
	report *srev1alpha1.WorkloadReport, target *workload, pods []corev1.Pod,
) bool {
	if !isRolledOut(target.object) || crashedSince(pods, r.Now().Add(-healthyFor)) {
		report.HealthySince = nil

		return false
	}

	if report.HealthySince == nil {
		report.HealthySince = new(metav1.NewTime(r.Now()))
	}

	return r.Now().Sub(report.HealthySince.Time) >= healthyFor
}

func notHealthy(request *srev1alpha1.WorkloadHardening, target *workload, pods []corev1.Pod) string {
	return fmt.Sprintf("not healthy after %ds%s", request.Spec.RolloutTimeoutSeconds, problemWith(target, pods))
}

func (r *WorkloadHardeningReconciler) timedOut(
	request *srev1alpha1.WorkloadHardening, report *srev1alpha1.WorkloadReport,
) bool {
	timeout := time.Duration(request.Spec.RolloutTimeoutSeconds) * time.Second

	return report.StartedAt != nil && r.Now().Sub(report.StartedAt.Time) > timeout
}

// Runs only once the workload has changed. Time during which the tool was down
// or could not make the change must not count as a failed rollout.
func (r *WorkloadHardeningReconciler) startClock(report *srev1alpha1.WorkloadReport) {
	if report.StartedAt == nil {
		report.StartedAt = new(metav1.NewTime(r.Now()))
	}
}

func (r *WorkloadHardeningReconciler) patch(
	ctx context.Context, original runtime.Object, target *workload, report *srev1alpha1.WorkloadReport,
) error {
	base, isObject := original.(client.Object)
	if !isObject {
		return fmt.Errorf("%w: %s", errNotPatchable, target.kind)
	}

	key := client.ObjectKeyFromObject(target.object)
	patch := client.StrategicMergeFrom(base, client.MergeFromWithOptimisticLock{})

	err := r.Patch(ctx, target.object, patch, client.FieldOwner(fieldOwner))
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
		return fmt.Errorf("%w: %w", errRefused, err)
	}

	if err != nil {
		return fmt.Errorf("patch %s %s: %w", target.kind, key, err)
	}

	r.startClock(report)
	logf.FromContext(ctx).Info("Changed workload", "kind", target.kind, "workload", key)

	return nil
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
		"Stopped at %s %s/%s: %s. To undo every change of this run, set mode to Undo. To undo only this one: %s",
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
	setCondition(request, srev1alpha1.ConditionApplied, conditionStatus, reason, message)
}

func setCondition(
	request *srev1alpha1.WorkloadHardening, name string,
	conditionStatus metav1.ConditionStatus, reason, message string,
) {
	meta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{
		Type:               name,
		Status:             conditionStatus,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: request.Generation,
	})
}
