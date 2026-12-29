package hardening

import (
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

const writableRoot = "app: can write to its root filesystem; check what it writes before setting readOnlyRootFilesystem"

func TestHardenAppWithUnknownUser(t *testing.T) {
	t.Parallel()

	pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}

	assertPlan(t, Harden(pod, defaults()), Plan{
		Changes: []string{
			"pod: seccompProfile=RuntimeDefault",
			"app: requests.cpu=100m",
			"app: limits.cpu=500m",
			"app: requests.memory=128Mi",
			"app: limits.memory=512Mi",
			"app: allowPrivilegeEscalation=false",
		},
		Findings: []string{
			"app: may run as root: no non-root user is declared, so runAsNonRoot could stop it from starting",
			"app: keeps the default capabilities, because an app running as root may need them",
			writableRoot,
		},
	})
}

func TestHardenAppWithNonRootUserSetOnPod(t *testing.T) {
	t.Parallel()

	pod := &corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: new(int64(1000))},
		Containers:      []corev1.Container{{Name: "app", Resources: fullResources()}},
	}

	assertPlan(t, Harden(pod, defaults()), Plan{
		Changes: []string{
			"pod: seccompProfile=RuntimeDefault",
			"app: allowPrivilegeEscalation=false",
			"app: runAsNonRoot=true",
			"app: capabilities.drop=ALL",
		},
		Findings: []string{writableRoot},
	})
}

func TestHardenRespectsContainerUserOverPodUser(t *testing.T) {
	t.Parallel()

	pod := &corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: new(int64(1000))},
		Containers: []corev1.Container{{
			Name:            "app",
			SecurityContext: &corev1.SecurityContext{RunAsUser: new(int64(0))},
		}},
	}
	Harden(pod, defaults())

	security := pod.Containers[0].SecurityContext
	if security.RunAsNonRoot != nil || security.Capabilities != nil {
		t.Errorf("a container that runs as root was given non-root settings: %+v", security)
	}
}

func TestHardenTwiceChangesNothing(t *testing.T) {
	t.Parallel()

	pod := &corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: new(int64(1000))},
		InitContainers:  []corev1.Container{{Name: "init"}},
		Containers:      []corev1.Container{{Name: "app"}},
	}
	Harden(pod, defaults())

	hardened := pod.DeepCopy()
	if again := Harden(pod, defaults()); len(again.Changes) > 0 {
		t.Errorf("second run still wants changes: %v", again.Changes)
	}

	if diff := cmp.Diff(hardened, pod); diff != "" {
		t.Errorf("second run changed the pod:\n%s", diff)
	}
}

func TestHardenKeepsExplicitSettings(t *testing.T) {
	t.Parallel()

	unconfined := &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined}
	tests := map[string]corev1.SecurityContext{
		"privileged":     {Privileged: new(true)},
		"adds SYS_ADMIN": {Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN"}}},
		"allows root":    {RunAsNonRoot: new(false), AllowPrivilegeEscalation: new(true)},
		"drops one capability": {
			AllowPrivilegeEscalation: new(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"CHOWN"}},
		},
		"turns seccomp off": {AllowPrivilegeEscalation: new(true), SeccompProfile: unconfined},
		"user set, root allowed": {
			RunAsUser: new(int64(1000)), RunAsNonRoot: new(false), AllowPrivilegeEscalation: new(true),
		},
	}

	for name, security := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app", SecurityContext: security.DeepCopy()}}}

			plan := Harden(pod, defaults())
			if diff := cmp.Diff(&security, pod.Containers[0].SecurityContext); diff != "" {
				t.Errorf("explicit settings were changed:\n%s", diff)
			}

			if len(plan.Findings) == 0 {
				t.Error("nothing was reported")
			}
		})
	}
}

func TestHardenKeepsResourcesConsistent(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		have, want corev1.ResourceRequirements
	}{
		"request above the default limit raises the limit": {
			have: corev1.ResourceRequirements{Requests: memory("1Gi")},
			want: corev1.ResourceRequirements{Requests: memory("1Gi"), Limits: memory("1Gi")},
		},
		"small limit without a request is left alone": {
			have: corev1.ResourceRequirements{Limits: memory("64Mi")},
			want: corev1.ResourceRequirements{Limits: memory("64Mi")},
		},
		"small request gets the default limit": {
			have: corev1.ResourceRequirements{Requests: memory("64Mi")},
			want: corev1.ResourceRequirements{Requests: memory("64Mi"), Limits: memory("512Mi")},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: test.have}}}
			Harden(pod, defaults())

			got := pod.Containers[0].Resources
			delete(got.Requests, corev1.ResourceCPU)
			delete(got.Limits, corev1.ResourceCPU)

			if diff := cmp.Diff(test.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("resources (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHardenReportsAccessToNode(t *testing.T) {
	t.Parallel()

	pod := &corev1.PodSpec{
		HostPID: true, HostNetwork: true,
		Volumes: []corev1.Volume{{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}},
		Containers: []corev1.Container{{
			Name: "app",
			SecurityContext: &corev1.SecurityContext{Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{dropAll}, Add: []corev1.Capability{"NET_BIND_SERVICE", "SYS_PTRACE"},
			}},
		}},
	}

	findings := Harden(pod, defaults()).Findings
	for _, want := range []string{
		"pod: shares the node's processes", "pod: shares the node's network",
		"pod: mounts / from the node", "app: adds capabilities: SYS_PTRACE",
	} {
		if !slices.Contains(findings, want) {
			t.Errorf("findings = %q, want %q", findings, want)
		}
	}
}

func TestHardenLeavesWindowsPodsAlone(t *testing.T) {
	t.Parallel()

	pod := &corev1.PodSpec{
		OS:         &corev1.PodOS{Name: corev1.Windows},
		Containers: []corev1.Container{{Name: "app"}},
	}
	before := pod.DeepCopy()
	Harden(pod, defaults())

	if diff := cmp.Diff(before, pod); diff != "" {
		t.Errorf("Windows pod was changed:\n%s", diff)
	}
}

func assertPlan(t *testing.T, got, want Plan) {
	t.Helper()

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("plan (-want +got):\n%s", diff)
	}
}

func defaults() *srev1alpha1.ResourceDefaults {
	return &srev1alpha1.ResourceDefaults{
		CPURequest:    resource.MustParse("100m"),
		CPULimit:      resource.MustParse("500m"),
		MemoryRequest: resource.MustParse("128Mi"),
		MemoryLimit:   resource.MustParse("512Mi"),
	}
}

func fullResources() corev1.ResourceRequirements {
	limits := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1"),
		corev1.ResourceMemory: resource.MustParse("1Gi"),
	}

	return corev1.ResourceRequirements{Requests: limits.DeepCopy(), Limits: limits}
}

func memory(quantity string) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(quantity)}
}
