package controller

import (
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
	for i := range pods {
		for j := range pods[i].Status.ContainerStatuses {
			last := pods[i].Status.ContainerStatuses[j].LastTerminationState.Terminated
			if last != nil && last.FinishedAt.After(since) {
				return true
			}
		}
	}

	return false
}

func waitingReason(pods []corev1.Pod) string {
	for i := range pods {
		for j := range pods[i].Status.ContainerStatuses {
			if waiting := pods[i].Status.ContainerStatuses[j].State.Waiting; waiting != nil {
				return " (pod " + pods[i].Name + ": " + waiting.Reason + ")"
			}
		}
	}

	return ""
}
