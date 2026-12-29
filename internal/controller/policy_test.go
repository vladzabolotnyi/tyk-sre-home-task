package controller

import (
	"os"
	"testing"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	policyv1beta1 "sigs.k8s.io/network-policy-api/apis/v1beta1"
	"sigs.k8s.io/yaml"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

func TestBuildPolicyMatchesHandwrittenPolicy(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../../demo/isolation-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}

	var want policyv1beta1.ClusterNetworkPolicy
	if err = yaml.UnmarshalStrict(raw, &want); err != nil {
		t.Fatal(err)
	}

	got := buildPolicy(gatewayFromDashboard())

	if diff := cmp.Diff(withoutRuleNames(&want), withoutRuleNames(got)); diff != "" {
		t.Errorf("policy spec differs (-handwritten +built):\n%s", diff)
	}
}

func TestBuildPolicyIsNamedAfterIsolation(t *testing.T) {
	t.Parallel()

	if got := buildPolicy(gatewayFromDashboard()).Name; got != "contain-gateway" {
		t.Errorf("policy name = %q, want %q", got, "contain-gateway")
	}
}

func gatewayFromDashboard() *srev1alpha1.WorkloadIsolation {
	return &srev1alpha1.WorkloadIsolation{
		Name: "contain-gateway",
		Spec: srev1alpha1.WorkloadIsolationSpec{
			A: srev1alpha1.WorkloadSelector{
				Namespace: "tenant-a",
				Selector:  metav1.LabelSelector{MatchLabels: map[string]string{"app": "gateway"}},
			},
			B: srev1alpha1.WorkloadSelector{
				Namespace: "tenant-b",
				Selector:  metav1.LabelSelector{MatchLabels: map[string]string{"app": "dashboard"}},
			},
		},
	}
}

func withoutRuleNames(policy *policyv1beta1.ClusterNetworkPolicy) *policyv1beta1.ClusterNetworkPolicySpec {
	spec := policy.Spec.DeepCopy()
	for i := range spec.Ingress {
		spec.Ingress[i].Name = ""
	}

	for i := range spec.Egress {
		spec.Egress[i].Name = ""
	}

	return spec
}
