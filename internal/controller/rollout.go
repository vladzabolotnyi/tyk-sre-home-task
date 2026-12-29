package controller

import (
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type rolloutState struct {
	observedGeneration              int64
	wanted, total, updated, healthy int32
}

// Mirrors what `kubectl rollout status` waits for.
func isRolledOut(object client.Object) bool {
	state := stateOf(object)

	return state.observedGeneration >= object.GetGeneration() &&
		state.total == state.wanted && state.updated == state.wanted && state.healthy == state.wanted
}

func stateOf(object client.Object) rolloutState {
	switch owner := object.(type) {
	case *appsv1.Deployment:
		status := &owner.Status

		return rolloutState{
			observedGeneration: status.ObservedGeneration, wanted: ptr.Deref(owner.Spec.Replicas, 1),
			total: status.Replicas, updated: status.UpdatedReplicas, healthy: status.AvailableReplicas,
		}
	case *appsv1.StatefulSet:
		status := &owner.Status

		return rolloutState{
			observedGeneration: status.ObservedGeneration, wanted: ptr.Deref(owner.Spec.Replicas, 1),
			total: status.Replicas, updated: status.UpdatedReplicas, healthy: status.AvailableReplicas,
		}
	case *appsv1.DaemonSet:
		status := &owner.Status

		return rolloutState{
			observedGeneration: status.ObservedGeneration, wanted: status.DesiredNumberScheduled,
			total: status.DesiredNumberScheduled, updated: status.UpdatedNumberScheduled, healthy: status.NumberAvailable,
		}
	default:
		return rolloutState{observedGeneration: -1}
	}
}

// Catches a crash whose restart was too quick to show up in the replica counts.
func crashedSince(pods []corev1.Pod, since time.Time) bool {
	return slices.ContainsFunc(pods, func(pod corev1.Pod) bool {
		return slices.ContainsFunc(allContainers(&pod), func(status corev1.ContainerStatus) bool {
			last := status.LastTerminationState.Terminated

			return last != nil && last.FinishedAt.After(since)
		})
	})
}

// Includes init containers, because sidecars that keep running are declared there.
func allContainers(pod *corev1.Pod) []corev1.ContainerStatus {
	return slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses)
}

func problemWith(target *workload, pods []corev1.Pod) string {
	for i := range pods {
		if problem := podProblem(&pods[i]); problem != "" {
			return " (pod " + pods[i].Name + ": " + problem + ")"
		}
	}

	if deployment, isDeployment := target.object.(*appsv1.Deployment); isDeployment {
		return createProblem(deployment)
	}

	return ""
}

func createProblem(deployment *appsv1.Deployment) string {
	for i := range deployment.Status.Conditions {
		condition := &deployment.Status.Conditions[i]
		if condition.Type == appsv1.DeploymentReplicaFailure && condition.Status == corev1.ConditionTrue {
			return " (" + condition.Message + ")"
		}
	}

	return ""
}

func podProblem(pod *corev1.Pod) string {
	for i := range pod.Status.Conditions {
		condition := &pod.Status.Conditions[i]
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
			return condition.Message
		}
	}

	for _, status := range allContainers(pod) {
		if problem := containerProblem(&status); problem != "" {
			return problem
		}
	}

	return ""
}

func containerProblem(status *corev1.ContainerStatus) string {
	state, last := &status.State, status.LastTerminationState.Terminated

	switch {
	case state.Terminated != nil && state.Terminated.ExitCode != 0:
		return state.Terminated.Reason
	case state.Waiting != nil && state.Waiting.Reason != "PodInitializing" && state.Waiting.Reason != "ContainerCreating":
		return state.Waiting.Reason
	case last != nil && last.ExitCode != 0:
		return "container " + status.Name + " restarted after " + last.Reason
	default:
		return ""
	}
}

func risksOf(target *workload) []string {
	var risks []string

	switch owner := target.object.(type) {
	case *appsv1.Deployment:
		switch {
		case owner.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType:
			risks = append(risks, "all pods stop at once, so the app is down if the new version fails")
		case owner.Spec.MinReadySeconds == 0:
			risks = append(risks, "no minReadySeconds, so a new pod that is ready only for a moment can replace an old one")
		default:
		}
	case *appsv1.StatefulSet, *appsv1.DaemonSet:
		risks = append(risks, "each pod stops before its replacement starts, so one is missing if the new version fails")
	default:
	}

	hasProbe := func(container corev1.Container) bool { return container.ReadinessProbe != nil }
	if !slices.ContainsFunc(target.pod.Containers, hasProbe) {
		risks = append(risks, "no readiness probe, so every old pod may be gone before a crash is noticed")
	}

	return risks
}
