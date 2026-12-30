package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
	"github.com/vladzabolotnyi/tyk-sre-home-task/internal/hardening"
)

const (
	tooLargeToList = "it has too many containers or settings to list, so check it by hand"

	previewRefresh = time.Minute

	maxReportedWorkloads = 500

	// Kubernetes cannot store an object above about 1.5 MB.
	maxReportBytes = 1 << 20

	// Stops one huge workload from using up the space of all the others.
	maxWorkloadBytes = 32 << 10
)

var (
	errUnknownMode = errors.New("unknown mode")
	errBadSelector = errors.New("the selector is invalid")
)

// WorkloadHardeningReconciler finds and fills in missing resource limits and security settings.
type WorkloadHardeningReconciler struct {
	client.Client

	// Live reads workloads directly from the API server, so no copy of them is kept in memory.
	Live client.Reader

	Now func() time.Time
}

// +kubebuilder:rbac:groups=sre.tyk.io,resources=workloadhardenings,verbs=get;list;watch
// +kubebuilder:rbac:groups=sre.tyk.io,resources=workloadhardenings/status,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets;replicasets,verbs=list
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets,verbs=get;patch
// +kubebuilder:rbac:groups=batch,resources=cronjobs;jobs,verbs=list

// Reconcile refreshes a preview, or takes the next small step of applying or undoing one.
func (r *WorkloadHardeningReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var request srev1alpha1.WorkloadHardening
	if err := r.Get(ctx, req.NamespacedName, &request); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("get WorkloadHardening: %w", err)
	}

	switch request.Spec.Mode {
	case srev1alpha1.ModeApply:
		return r.apply(ctx, &request)
	case srev1alpha1.ModeUndo:
		return r.undo(ctx, &request)
	case srev1alpha1.ModePreview:
		return r.refreshPreview(ctx, &request)
	default:
		return ctrl.Result{}, fmt.Errorf("%w: %s", errUnknownMode, request.Spec.Mode)
	}
}

// SetupWithManager registers the controller and what it watches.
func (r *WorkloadHardeningReconciler) SetupWithManager(mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		For(&srev1alpha1.WorkloadHardening{}).
		Named("workloadhardening").
		Complete(r)
	if err != nil {
		return fmt.Errorf("build controller: %w", err)
	}

	return nil
}

func (r *WorkloadHardeningReconciler) refreshPreview(
	ctx context.Context, request *srev1alpha1.WorkloadHardening,
) (ctrl.Result, error) {
	before := request.Status.DeepCopy()

	previewErr := r.preview(ctx, request)
	if errors.Is(previewErr, errBadSelector) {
		previewErr = nil
	}

	var statusErr error
	if !equality.Semantic.DeepEqual(before, &request.Status) {
		statusErr = r.Status().Update(ctx, request)
	}

	if err := errors.Join(previewErr, statusErr); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile WorkloadHardening: %w", err)
	}

	return ctrl.Result{RequeueAfter: previewRefresh}, nil
}

func (r *WorkloadHardeningReconciler) preview(ctx context.Context, request *srev1alpha1.WorkloadHardening) error {
	selection, err := r.selectWorkloads(ctx, &request.Spec)
	if err != nil {
		reason := "PreviewFailed"
		if errors.Is(err, errBadSelector) {
			reason = reasonBadSelector
		}

		setPreviewed(request, metav1.ConditionFalse, reason, err.Error())

		return err
	}

	status := &request.Status
	status.ToPatch, status.ToReport, status.Compliant, status.Workloads = 0, 0, 0, nil

	for i := range selection.workloads {
		addReport(status, reportOn(&selection.workloads[i], &request.Spec.Defaults))
	}

	var notes []string
	if len(selection.emptyNamespaces) > 0 {
		notes = append(notes, "No matching workloads in: "+strings.Join(selection.emptyNamespaces, ", ")+".")
	}

	if total, shown := len(status.Workloads), countThatFit(status.Workloads); shown < total {
		status.Workloads = status.Workloads[:shown]
		notes = append(notes, fmt.Sprintf("Showing %d of %d workloads. Use fewer namespaces to see the rest.",
			shown, total))
	}

	setPreviewed(request, metav1.ConditionTrue, "PreviewReady", strings.Join(notes, " "))

	return nil
}

type selection struct {
	workloads       []workload
	emptyNamespaces []string
}

func (r *WorkloadHardeningReconciler) selectWorkloads(
	ctx context.Context, spec *srev1alpha1.WorkloadHardeningSpec,
) (selection, error) {
	var selected selection

	matches, err := podSelector(spec)
	if err != nil {
		return selected, err
	}

	for _, namespace := range spec.Namespaces {
		workloads, err := listWorkloads(ctx, r.Live, namespace)
		if err != nil {
			return selection{}, err
		}

		workloads = slices.DeleteFunc(workloads, func(w workload) bool { return !matches.Matches(labels.Set(w.labels)) })
		if len(workloads) == 0 {
			selected.emptyNamespaces = append(selected.emptyNamespaces, namespace)
		}

		selected.workloads = append(selected.workloads, workloads...)
	}

	return selected, nil
}

func podSelector(spec *srev1alpha1.WorkloadHardeningSpec) (labels.Selector, error) {
	if spec.Selector == nil {
		return labels.Everything(), nil
	}

	selector, err := metav1.LabelSelectorAsSelector(spec.Selector)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBadSelector, err)
	}

	return selector, nil
}

func reportOn(target *workload, defaults *srev1alpha1.ResourceDefaults) *srev1alpha1.WorkloadReport {
	plan := hardening.Harden(target.pod, defaults)
	report := &srev1alpha1.WorkloadReport{
		Kind:      target.kind,
		Namespace: target.object.GetNamespace(),
		Name:      target.object.GetName(),
		Action:    srev1alpha1.ActionReport,
		Changes:   plan.Changes,
		Findings:  plan.Findings,
	}

	switch {
	case len(plan.Changes) == 0:
	case target.blocked != "":
		report.Reason = target.blocked
	default:
		report.Action = srev1alpha1.ActionPatch
		report.Risks = risksOf(target)
	}

	if sizeOf(report) > maxWorkloadBytes {
		report.Action, report.Reason = srev1alpha1.ActionReport, tooLargeToList
		report.Changes, report.Findings, report.Risks = nil, []string{tooLargeToList}, nil
	}

	return report
}

func countThatFit(reports []srev1alpha1.WorkloadReport) int {
	size := 0

	for i := range reports {
		size += sizeOf(&reports[i])
		if size > maxReportBytes || i == maxReportedWorkloads {
			return i
		}
	}

	return len(reports)
}

func sizeOf(report *srev1alpha1.WorkloadReport) int {
	raw, err := json.Marshal(report)
	if err != nil {
		return maxReportBytes
	}

	return len(raw)
}

func addReport(status *srev1alpha1.WorkloadHardeningStatus, report *srev1alpha1.WorkloadReport) {
	switch {
	case len(report.Changes) == 0 && len(report.Findings) == 0:
		status.Compliant++

		return
	case report.Action == srev1alpha1.ActionPatch:
		status.ToPatch++
	default:
		status.ToReport++
	}

	status.Workloads = append(status.Workloads, *report)
}

func setPreviewed(
	request *srev1alpha1.WorkloadHardening, conditionStatus metav1.ConditionStatus, reason, message string,
) {
	setCondition(request, srev1alpha1.ConditionPreviewed, conditionStatus, reason, message)
}
