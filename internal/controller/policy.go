package controller

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	policyv1beta1 "sigs.k8s.io/network-policy-api/apis/v1beta1"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

// The lowest number wins, so no other Admin policy can outrank an isolation.
const isolationPriority = 0

func buildPolicy(isolation *srev1alpha1.WorkloadIsolation) *policyv1beta1.ClusterNetworkPolicy {
	podsB := namespacedPod(&isolation.Spec.B)

	return &policyv1beta1.ClusterNetworkPolicy{
		Name: isolation.Name,
		Spec: policyv1beta1.ClusterNetworkPolicySpec{
			Tier:     policyv1beta1.AdminTier,
			Priority: isolationPriority,
			Subject:  policyv1beta1.ClusterNetworkPolicySubject{Pods: namespacedPod(&isolation.Spec.A)},
			Ingress: []policyv1beta1.ClusterNetworkPolicyIngressRule{{
				Name:   "deny-from-b",
				Action: policyv1beta1.ClusterNetworkPolicyRuleActionDeny,
				From:   []policyv1beta1.ClusterNetworkPolicyIngressPeer{{Pods: podsB}},
			}},
			Egress: []policyv1beta1.ClusterNetworkPolicyEgressRule{{
				Name:   "deny-to-b",
				Action: policyv1beta1.ClusterNetworkPolicyRuleActionDeny,
				To:     []policyv1beta1.ClusterNetworkPolicyEgressPeer{{Pods: podsB}},
			}},
		},
	}
}

func namespacedPod(workload *srev1alpha1.WorkloadSelector) *policyv1beta1.NamespacedPod {
	return &policyv1beta1.NamespacedPod{
		NamespaceSelector: metav1.LabelSelector{
			MatchLabels: map[string]string{corev1.LabelMetadataName: workload.Namespace},
		},
		PodSelector: *workload.Selector.DeepCopy(),
	}
}
