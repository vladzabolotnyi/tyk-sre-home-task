package hardening

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/utils/ptr"
)

// Undo removes changes made by Harden, except those someone has edited since, and returns what it removed.
func Undo(pod *corev1.PodSpec, changes []string) []string {
	work := &undoer{pod: pod, changes: changes}

	work.seccomp()

	for i := range pod.InitContainers {
		work.container(&pod.InitContainers[i])
	}

	for i := range pod.Containers {
		work.container(&pod.Containers[i])
	}

	return work.removed
}

type undoer struct {
	pod     *corev1.PodSpec
	changes []string
	removed []string
}

func (u *undoer) added(where, setting string) bool {
	return slices.Contains(u.changes, describe(where, setting))
}

func (u *undoer) remove(where, setting string) {
	u.removed = append(u.removed, describe(where, setting))
}

func (u *undoer) seccomp() {
	security := u.pod.SecurityContext
	if security == nil || security.SeccompProfile == nil || !u.added(wholePod, seccompDefault) ||
		security.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		return
	}

	security.SeccompProfile = nil

	u.remove(wholePod, seccompDefault)

	if equality.Semantic.DeepEqual(security, &corev1.PodSecurityContext{}) {
		u.pod.SecurityContext = nil
	}
}

func (u *undoer) container(container *corev1.Container) {
	u.resource(container, corev1.ResourceCPU)
	u.resource(container, corev1.ResourceMemory)

	if container.SecurityContext != nil {
		u.security(container)
	}
}

func (u *undoer) resource(container *corev1.Container, name corev1.ResourceName) {
	u.quantity(container.Name, &container.Resources.Limits, name, limitSetting)

	// Kubernetes would use a limit that someone else set as the request, which could be far too much.
	if _, limited := container.Resources.Limits[name]; limited {
		return
	}

	u.quantity(container.Name, &container.Resources.Requests, name, requestSetting)
}

func (u *undoer) quantity(
	where string, list *corev1.ResourceList, name corev1.ResourceName, setting quantitySetting,
) {
	value, isSet := (*list)[name]
	if !isSet || !u.added(where, setting(name, value)) {
		return
	}

	delete(*list, name)
	u.remove(where, setting(name, value))

	if len(*list) == 0 {
		*list = nil
	}
}

func (u *undoer) security(container *corev1.Container) {
	security := container.SecurityContext

	if !ptr.Deref(security.AllowPrivilegeEscalation, true) && u.added(container.Name, noEscalation) {
		security.AllowPrivilegeEscalation = nil

		u.remove(container.Name, noEscalation)
	}

	if ptr.Deref(security.RunAsNonRoot, false) && u.added(container.Name, nonRoot) {
		security.RunAsNonRoot = nil

		u.remove(container.Name, nonRoot)
	}

	u.capabilities(container)

	if equality.Semantic.DeepEqual(security, &corev1.SecurityContext{}) {
		container.SecurityContext = nil
	}
}

func (u *undoer) capabilities(container *corev1.Container) {
	capabilities := container.SecurityContext.Capabilities
	if capabilities == nil || !slices.Equal(capabilities.Drop, []corev1.Capability{dropAll}) ||
		!u.added(container.Name, dropsAll) {
		return
	}

	capabilities.Drop = nil

	u.remove(container.Name, dropsAll)

	if len(capabilities.Add) == 0 {
		container.SecurityContext.Capabilities = nil
	}
}
