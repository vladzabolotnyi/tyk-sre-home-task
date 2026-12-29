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

var (
	errPolicyNotOurs   = errors.New("a ClusterNetworkPolicy with this name exists and belongs to something else")
	errInvalidSelector = errors.New("nothing is isolated, because a selector is invalid")
)

// WorkloadIsolationReconciler keeps the cluster in line with WorkloadIsolation objects.
type WorkloadIsolationReconciler struct {
	client.Client
}

// +kubebuilder:rbac:groups=sre.tyk.io,resources=workloadisolations,verbs=get;list;watch
// +kubebuilder:rbac:groups=sre.tyk.io,resources=workloadisolations/status,verbs=update
// +kubebuilder:rbac:groups=sre.tyk.io,resources=workloadisolations/finalizers,verbs=update
// +kubebuilder:rbac:groups=policy.networking.k8s.io,resources=clusternetworkpolicies,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=pods;services,verbs=list;watch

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
	isolateErr := r.isolate(ctx, &isolation)

	var statusErr error
	if !equality.Semantic.DeepEqual(before, &isolation.Status) {
		statusErr = r.Status().Update(ctx, &isolation)
	}

	if err := errors.Join(isolateErr, statusErr); err != nil {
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

func (r *WorkloadIsolationReconciler) isolate(ctx context.Context, isolation *srev1alpha1.WorkloadIsolation) error {
	policyErr := r.ensurePolicy(ctx, isolation)
	setPolicyApplied(isolation, policyErr)

	if errors.Is(policyErr, errInvalidSelector) {
		return nil
	}

	// Status reports this, and the next regular check is soon enough to try again.
	if errors.Is(policyErr, errPolicyNotOurs) {
		policyErr = nil
	}

	return errors.Join(policyErr, r.observePods(ctx, isolation))
}

func (r *WorkloadIsolationReconciler) ensurePolicy(
	ctx context.Context, isolation *srev1alpha1.WorkloadIsolation,
) error {
	if err := validateSelectors(&isolation.Spec); err != nil {
		return err
	}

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

	exposedA, errA := exposures(ctx, r.Client, isolation.Spec.A.Namespace, podsA)
	exposedB, errB := exposures(ctx, r.Client, isolation.Spec.B.Namespace, podsB)

	if err := errors.Join(errA, errB); err != nil {
		return err
	}

	isolation.Status.PodsA, isolation.Status.PodsB = int64(len(podsA)), int64(len(podsB))
	setPodsMatched(isolation)
	setWarning(isolation, podsA, podsB, slices.Concat(exposedA, exposedB))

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

	return slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool { return isFinished(&pod) }), nil
}

// Some mistakes get past the API server, and a policy with a broken selector
// would exist without blocking anything.
func validateSelectors(spec *srev1alpha1.WorkloadIsolationSpec) error {
	_, errA := metav1.LabelSelectorAsSelector(&spec.A.Selector)
	_, errB := metav1.LabelSelectorAsSelector(&spec.B.Selector)

	if err := errors.Join(errA, errB); err != nil {
		return fmt.Errorf("%w: %w", errInvalidSelector, err)
	}

	return nil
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

	if errors.Is(err, errInvalidSelector) {
		condition.Reason = "InvalidSelector"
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
		condition.Message = "At least one selector matches no pods. Check for typos, and for pods whose labels were changed."
	}

	meta.SetStatusCondition(&isolation.Status.Conditions, condition)
}

func setWarning(isolation *srev1alpha1.WorkloadIsolation, podsA, podsB []corev1.Pod, exposed []string) {
	var warnings []string

	if len(podsA) == 0 || len(podsB) == 0 {
		warnings = append(warnings, "At least one side matches no pods, so nothing is cut off yet.")
	}

	if len(exposed) > 0 {
		warnings = append(warnings, exposureWarning(exposed))
	}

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
