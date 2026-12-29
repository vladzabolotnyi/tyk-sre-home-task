// Package controller contains the reconcilers that act on our custom resources.
package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	policyv1beta1 "sigs.k8s.io/network-policy-api/apis/v1beta1"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

// Pods are not watched, so their counts in status can be this old.
const podCountRefresh = 30 * time.Second

var errPolicyNotOurs = errors.New("a ClusterNetworkPolicy with this name exists and belongs to something else")

// WorkloadIsolationReconciler keeps the cluster in line with WorkloadIsolation objects.
type WorkloadIsolationReconciler struct {
	client.Client
}

// +kubebuilder:rbac:groups=sre.tyk.io,resources=workloadisolations,verbs=get;list;watch
// +kubebuilder:rbac:groups=sre.tyk.io,resources=workloadisolations/status,verbs=update
// +kubebuilder:rbac:groups=sre.tyk.io,resources=workloadisolations/finalizers,verbs=update
// +kubebuilder:rbac:groups=policy.networking.k8s.io,resources=clusternetworkpolicies,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

// Reconcile brings the cluster in line with one WorkloadIsolation and is safe to repeat.
func (r *WorkloadIsolationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var isolation srev1alpha1.WorkloadIsolation
	if err := r.Get(ctx, req.NamespacedName, &isolation); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("get WorkloadIsolation: %w", err)
	}

	// Recreating the policy now would undo the garbage collector's cleanup.
	if !isolation.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	before := isolation.Status.DeepCopy()
	policyErr := r.ensurePolicy(ctx, &isolation)
	setPolicyApplied(&isolation, policyErr)
	podsErr := r.observePods(ctx, &isolation)

	var statusErr error
	if !equality.Semantic.DeepEqual(before, &isolation.Status) {
		statusErr = r.Status().Update(ctx, &isolation)
	}

	if err := errors.Join(policyErr, podsErr, statusErr); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile WorkloadIsolation: %w", err)
	}

	return ctrl.Result{RequeueAfter: podCountRefresh}, nil
}

// SetupWithManager registers the controller and what it watches.
func (r *WorkloadIsolationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		For(&srev1alpha1.WorkloadIsolation{}).
		Owns(&policyv1beta1.ClusterNetworkPolicy{}).
		Named("workloadisolation").
		Complete(r)
	if err != nil {
		return fmt.Errorf("build controller: %w", err)
	}

	return nil
}

func (r *WorkloadIsolationReconciler) ensurePolicy(
	ctx context.Context, isolation *srev1alpha1.WorkloadIsolation,
) error {
	desired := buildPolicy(isolation)
	policy := &policyv1beta1.ClusterNetworkPolicy{Name: desired.Name}

	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, policy, func() error {
		if policy.UID != "" && !metav1.IsControlledBy(policy, isolation) {
			return errPolicyNotOurs
		}

		policy.Spec = desired.Spec

		return controllerutil.SetControllerReference(isolation, policy, r.Scheme())
	})
	if err != nil {
		return fmt.Errorf("apply ClusterNetworkPolicy %q: %w", desired.Name, err)
	}

	if result != controllerutil.OperationResultNone {
		logf.FromContext(ctx).Info("Applied isolation policy", "result", result)
	}

	return nil
}

func (r *WorkloadIsolationReconciler) observePods(ctx context.Context, isolation *srev1alpha1.WorkloadIsolation) error {
	podsA, errA := r.activePods(ctx, &isolation.Spec.A)
	podsB, errB := r.activePods(ctx, &isolation.Spec.B)

	if err := errors.Join(errA, errB); err != nil {
		return err
	}

	isolation.Status.PodsA, isolation.Status.PodsB = int64(len(podsA)), int64(len(podsB))
	setPodsMatched(isolation)
	setWarning(isolation, podsA, podsB)

	return nil
}

func (r *WorkloadIsolationReconciler) activePods(
	ctx context.Context, workload *srev1alpha1.WorkloadSelector,
) ([]corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(&workload.Selector)
	if err != nil {
		return nil, fmt.Errorf("read selector: %w", err)
	}

	var pods corev1.PodList

	err = r.List(ctx, &pods, client.InNamespace(workload.Namespace), client.MatchingLabelsSelector{Selector: selector})
	if err != nil {
		return nil, fmt.Errorf("list pods in %q: %w", workload.Namespace, err)
	}

	return slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
	}), nil
}

func setPolicyApplied(isolation *srev1alpha1.WorkloadIsolation, err error) {
	condition := metav1.Condition{
		Type:               srev1alpha1.ConditionPolicyApplied,
		Status:             metav1.ConditionTrue,
		Reason:             "PolicyInPlace",
		ObservedGeneration: isolation.Generation,
		Message: "New connections are denied by policy. Connections that were already open may survive " +
			"until the affected pods restart.",
	}

	if err != nil {
		condition.Status = metav1.ConditionFalse
		condition.Reason = "PolicyFailed"
		condition.Message = err.Error()
	}

	if errors.Is(err, errPolicyNotOurs) {
		condition.Reason = "PolicyNameTaken"
	}

	meta.SetStatusCondition(&isolation.Status.Conditions, condition)
}

func setPodsMatched(isolation *srev1alpha1.WorkloadIsolation) {
	condition := metav1.Condition{
		Type:               srev1alpha1.ConditionPodsMatched,
		Status:             metav1.ConditionTrue,
		Reason:             "BothSidesMatch",
		ObservedGeneration: isolation.Generation,
		Message:            "Both selectors match at least one pod.",
	}

	if isolation.Status.PodsA == 0 || isolation.Status.PodsB == 0 {
		condition.Status = metav1.ConditionFalse
		condition.Reason = "NoPodsMatched"
		condition.Message = "At least one selector matches no pods. Check the namespaces and labels for typos."
	}

	meta.SetStatusCondition(&isolation.Status.Conditions, condition)
}

func setWarning(isolation *srev1alpha1.WorkloadIsolation, podsA, podsB []corev1.Pod) {
	var warnings []string

	if count := countHostNetwork(podsA) + countHostNetwork(podsB); count > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"%d matched pod(s) use the node's network and are NOT isolated, because network policies do not cover them.",
			count))
	}

	if count := countShared(podsA, podsB); count > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"%d pod(s) match both sides, so they are also cut off from each other.", count))
	}

	condition := metav1.Condition{
		Type:               srev1alpha1.ConditionWarning,
		Status:             metav1.ConditionFalse,
		Reason:             "NothingToReport",
		ObservedGeneration: isolation.Generation,
	}

	if len(warnings) > 0 {
		condition.Status = metav1.ConditionTrue
		condition.Reason = "NeedsAttention"
		condition.Message = strings.Join(warnings, " ")
	}

	meta.SetStatusCondition(&isolation.Status.Conditions, condition)
}

func countHostNetwork(pods []corev1.Pod) int {
	count := 0

	for i := range pods {
		if pods[i].Spec.HostNetwork {
			count++
		}
	}

	return count
}

func countShared(podsA, podsB []corev1.Pod) int {
	inA := make(map[types.UID]bool, len(podsA))
	for i := range podsA {
		inA[podsA[i].UID] = true
	}

	count := 0

	for i := range podsB {
		if inA[podsB[i].UID] {
			count++
		}
	}

	return count
}
