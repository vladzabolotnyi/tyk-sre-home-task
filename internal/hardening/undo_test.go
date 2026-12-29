package hardening

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestUndoRestoresOriginalPod(t *testing.T) {
	t.Parallel()

	tests := map[string]corev1.PodSpec{
		"nothing set": {Containers: []corev1.Container{{Name: "app"}}},
		"non-root user and init container": {
			SecurityContext: &corev1.PodSecurityContext{RunAsUser: new(int64(1000))},
			InitContainers:  []corev1.Container{{Name: "setup"}},
			Containers:      []corev1.Container{{Name: "app"}},
		},
		"some settings of its own": {
			Containers: []corev1.Container{{
				Name:      "app",
				Resources: corev1.ResourceRequirements{Requests: memory("1Gi")},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:    new(int64(1000)),
					Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_BIND_SERVICE"}},
				},
			}},
		},
		"already hardened": {
			SecurityContext: &corev1.PodSecurityContext{
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name: "app", Resources: fullResources(),
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: new(false), RunAsNonRoot: new(true),
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{dropAll}},
				},
			}},
		},
	}

	for name, original := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pod := original.DeepCopy()
			changes := Harden(pod, defaults()).Changes

			if removed := Undo(pod, changes); len(removed) != len(changes) {
				t.Errorf("removed %v, want all of %v", removed, changes)
			}

			if !equality.Semantic.DeepEqual(pod, &original) {
				t.Errorf("pod = %+v, want %+v", pod, original)
			}
		})
	}
}

func TestUndoKeepsSettingsEditedSince(t *testing.T) {
	t.Parallel()

	pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}
	changes := Harden(pod, defaults()).Changes
	pod.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("2")
	pod.SecurityContext.SeccompProfile.Type = corev1.SeccompProfileTypeUnconfined

	Undo(pod, changes)

	if got := pod.Containers[0].Resources.Requests.Cpu().String(); got != "2" {
		t.Errorf("CPU request = %s, want the edited value 2", got)
	}

	if pod.SecurityContext == nil || pod.SecurityContext.SeccompProfile == nil {
		t.Error("the edited seccomp profile was removed")
	}
}

func TestUndoKeepsRequestBelowLimitSetSince(t *testing.T) {
	t.Parallel()

	pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}
	changes := Harden(pod, defaults()).Changes
	pod.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("8Gi")

	removed := Undo(pod, changes)

	if _, kept := pod.Containers[0].Resources.Requests[corev1.ResourceMemory]; !kept {
		t.Error("memory request was removed, so Kubernetes would request the whole 8Gi limit")
	}

	if slices.Contains(removed, "app: requests.memory=128Mi") {
		t.Error("the kept request was reported as removed")
	}
}
