// Package metrics reports the state of our custom resources to Prometheus.
package metrics

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

const (
	readTimeout = 5 * time.Second

	statePending = "Pending"
)

// Collector counts the custom resources on every scrape, so the numbers survive a restart and cannot drift.
type Collector struct {
	reader     client.Reader
	isolations *prometheus.Desc
	warnings   *prometheus.Desc
	hardenings *prometheus.Desc
}

// NewCollector returns a Collector that reads the custom resources through the given reader.
func NewCollector(reader client.Reader) *Collector {
	return &Collector{
		reader: reader,
		isolations: prometheus.NewDesc("tyk_sre_isolations",
			"Workload isolations by the state of their network policy.", []string{"state"}, nil),
		warnings: prometheus.NewDesc("tyk_sre_isolations_with_warning",
			"Workload isolations that do not fully cover the pods they match.", nil, nil),
		hardenings: prometheus.NewDesc("tyk_sre_hardening_requests",
			"Workload hardening requests by mode and progress.", []string{"mode", "state"}, nil),
	}
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(descriptions chan<- *prometheus.Desc) {
	descriptions <- c.isolations

	descriptions <- c.warnings

	descriptions <- c.hardenings
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(metrics chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
	defer cancel()

	// Failing the scrape is safer than reporting zero active isolations.
	if err := c.collectIsolations(ctx, metrics); err != nil {
		metrics <- prometheus.NewInvalidMetric(c.isolations, err)
	}

	if err := c.collectHardenings(ctx, metrics); err != nil {
		metrics <- prometheus.NewInvalidMetric(c.hardenings, err)
	}
}

func (c *Collector) collectIsolations(ctx context.Context, metrics chan<- prometheus.Metric) error {
	var list srev1alpha1.WorkloadIsolationList
	if err := c.reader.List(ctx, &list); err != nil {
		return fmt.Errorf("list WorkloadIsolations: %w", err)
	}

	states := map[string]int{"Applied": 0, "Failed": 0, statePending: 0}
	warnings := 0

	for i := range list.Items {
		conditions := list.Items[i].Status.Conditions
		states[isolationState(conditions)]++

		if meta.IsStatusConditionTrue(conditions, srev1alpha1.ConditionWarning) {
			warnings++
		}
	}

	for state, count := range states {
		send(metrics, c.isolations, count, state)
	}

	send(metrics, c.warnings, warnings)

	return nil
}

func (c *Collector) collectHardenings(ctx context.Context, metrics chan<- prometheus.Metric) error {
	var list srev1alpha1.WorkloadHardeningList
	if err := c.reader.List(ctx, &list); err != nil {
		return fmt.Errorf("list WorkloadHardenings: %w", err)
	}

	type key struct{ mode, state string }

	counts := map[key]int{}

	for i := range list.Items {
		mode := list.Items[i].Spec.Mode
		counts[key{mode: string(mode), state: hardeningState(mode, list.Items[i].Status.Conditions)}]++
	}

	for labels, count := range counts {
		send(metrics, c.hardenings, count, labels.mode, labels.state)
	}

	return nil
}

func isolationState(conditions []metav1.Condition) string {
	applied := meta.FindStatusCondition(conditions, srev1alpha1.ConditionPolicyApplied)

	switch {
	case applied == nil:
		return statePending
	case applied.Status == metav1.ConditionTrue:
		return "Applied"
	default:
		return "Failed"
	}
}

func hardeningState(mode srev1alpha1.HardeningMode, conditions []metav1.Condition) string {
	progress := map[srev1alpha1.HardeningMode]string{
		srev1alpha1.ModePreview: srev1alpha1.ConditionPreviewed,
		srev1alpha1.ModeApply:   srev1alpha1.ConditionApplied,
		srev1alpha1.ModeUndo:    srev1alpha1.ConditionUndone,
	}

	if condition := meta.FindStatusCondition(conditions, progress[mode]); condition != nil {
		return condition.Reason
	}

	return statePending
}

func send(metrics chan<- prometheus.Metric, description *prometheus.Desc, count int, labels ...string) {
	metrics <- prometheus.MustNewConstMetric(description, prometheus.GaugeValue, float64(count), labels...)
}
