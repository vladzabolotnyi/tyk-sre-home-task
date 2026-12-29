// Package controller contains the reconcilers that act on our custom resources.
package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

// WorkloadIsolationReconciler keeps the cluster in line with WorkloadIsolation objects.
type WorkloadIsolationReconciler struct {
	client.Client
}

// +kubebuilder:rbac:groups=sre.tyk.io,resources=workloadisolations,verbs=get;list;watch

// Reconcile brings the cluster in line with one WorkloadIsolation and is safe to repeat.
func (r *WorkloadIsolationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var isolation srev1alpha1.WorkloadIsolation
	if err := r.Get(ctx, req.NamespacedName, &isolation); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("get WorkloadIsolation: %w", err)
	}

	logf.FromContext(ctx).Info("Saw WorkloadIsolation", "generation", isolation.Generation)

	return ctrl.Result{}, nil
}

// SetupWithManager registers the controller and what it watches.
func (r *WorkloadIsolationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		For(&srev1alpha1.WorkloadIsolation{}).
		Named("workloadisolation").
		Complete(r)
	if err != nil {
		return fmt.Errorf("build controller: %w", err)
	}

	return nil
}
