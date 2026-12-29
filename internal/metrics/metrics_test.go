package metrics

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

var errUnavailable = errors.New("API server unavailable")

func TestCollectorCountsRequestsByState(t *testing.T) {
	t.Parallel()

	collector := collectorFor(t,
		isolation("active", condition(srev1alpha1.ConditionPolicyApplied, metav1.ConditionTrue, "PolicyInPlace")),
		isolation("partial",
			condition(srev1alpha1.ConditionPolicyApplied, metav1.ConditionTrue, "PolicyInPlace"),
			condition(srev1alpha1.ConditionWarning, metav1.ConditionTrue, "NotFullyIsolated")),
		isolation("broken", condition(srev1alpha1.ConditionPolicyApplied, metav1.ConditionFalse, "PolicyFailed")),
		hardening("failed", srev1alpha1.ModeApply,
			condition(srev1alpha1.ConditionPreviewed, metav1.ConditionTrue, "PreviewReady"),
			condition(srev1alpha1.ConditionApplied, metav1.ConditionFalse, "RolloutFailed")),
		hardening("undone", srev1alpha1.ModeUndo,
			condition(srev1alpha1.ConditionApplied, metav1.ConditionFalse, "Undone"),
			condition(srev1alpha1.ConditionUndone, metav1.ConditionTrue, "Completed")),
		hardening("new", srev1alpha1.ModePreview),
	)

	want := `
# HELP tyk_sre_hardening_requests Workload hardening requests by mode and progress.
# TYPE tyk_sre_hardening_requests gauge
tyk_sre_hardening_requests{mode="Apply",state="RolloutFailed"} 1
tyk_sre_hardening_requests{mode="Preview",state="Pending"} 1
tyk_sre_hardening_requests{mode="Undo",state="Completed"} 1
# HELP tyk_sre_isolations Workload isolations by the state of their network policy.
# TYPE tyk_sre_isolations gauge
tyk_sre_isolations{state="Applied"} 2
tyk_sre_isolations{state="Failed"} 1
tyk_sre_isolations{state="Pending"} 0
# HELP tyk_sre_isolations_with_warning Workload isolations that do not fully cover the pods they match.
# TYPE tyk_sre_isolations_with_warning gauge
tyk_sre_isolations_with_warning 1
`
	if err := testutil.CollectAndCompare(collector, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

func TestCollectorFailsScrapeWhenStateIsUnknown(t *testing.T) {
	t.Parallel()

	if err := testutil.CollectAndCompare(NewCollector(brokenReader{}), strings.NewReader("")); err == nil {
		t.Error("scrape succeeded, so an outage would look like zero isolations")
	}
}

type brokenReader struct{ client.Reader }

func (brokenReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errUnavailable
}

func collectorFor(t *testing.T, objects ...client.Object) *Collector {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := srev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	return NewCollector(fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build())
}

func isolation(name string, conditions ...metav1.Condition) *srev1alpha1.WorkloadIsolation {
	return &srev1alpha1.WorkloadIsolation{
		Name: name, Status: srev1alpha1.WorkloadIsolationStatus{Conditions: conditions},
	}
}

func hardening(
	name string, mode srev1alpha1.HardeningMode, conditions ...metav1.Condition,
) *srev1alpha1.WorkloadHardening {
	return &srev1alpha1.WorkloadHardening{
		Name:   name,
		Spec:   srev1alpha1.WorkloadHardeningSpec{Mode: mode},
		Status: srev1alpha1.WorkloadHardeningStatus{Conditions: conditions},
	}
}

func condition(name string, status metav1.ConditionStatus, reason string) metav1.Condition {
	return metav1.Condition{Type: name, Status: status, Reason: reason}
}
