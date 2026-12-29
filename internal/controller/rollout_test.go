package controller

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCrashedSinceNoticesSidecar(t *testing.T) {
	t.Parallel()

	now := time.Now()
	crash := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.NewTime(now)}}
	pods := []corev1.Pod{{Status: corev1.PodStatus{
		InitContainerStatuses: []corev1.ContainerStatus{{Name: "sidecar", LastTerminationState: crash}},
	}}}

	if !crashedSince(pods, now.Add(-time.Second)) {
		t.Error("the sidecar's crash was missed")
	}

	if crashedSince(pods, now.Add(time.Second)) {
		t.Error("a crash before the change was counted")
	}
}

func TestProblemWithNamesCause(t *testing.T) {
	t.Parallel()

	overQuota := &appsv1.Deployment{Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Message: "exceeded quota"},
	}}}
	tests := map[string]corev1.PodStatus{
		" (pod app: no space)": {Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "no space"},
		}},
		" (pod app: OOMKilled)": {ContainerStatuses: []corev1.ContainerStatus{
			{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}}},
		}},
		" (pod app: container sidecar restarted after Error)": {InitContainerStatuses: []corev1.ContainerStatus{{
			Name: "sidecar",
			LastTerminationState: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"},
			},
		}}},
		" (exceeded quota)": {},
	}

	for want, status := range tests {
		t.Run(want, func(t *testing.T) {
			t.Parallel()

			pods := []corev1.Pod{{Name: "app", Status: status}}
			if got := problemWith(&workload{object: overQuota}, pods); got != want {
				t.Errorf("problem = %q, want %q", got, want)
			}
		})
	}
}

func TestRisksOfDeployment(t *testing.T) {
	t.Parallel()

	safe := newDeployment("any", "app")
	safe.Spec.MinReadySeconds = 5
	safe.Spec.Template.Spec.Containers[0].ReadinessProbe = &corev1.Probe{}

	if risks := risksOf(new(fromDeployment(safe))); len(risks) != 0 {
		t.Errorf("risks = %q, want none", risks)
	}

	hasty := safe.DeepCopy()
	hasty.Spec.MinReadySeconds = 0

	if risks := risksOf(new(fromDeployment(hasty))); len(risks) != 1 {
		t.Errorf("risks = %q, want only the missing minReadySeconds", risks)
	}
}
