// Package hardening decides which safety settings a pod is missing and fills in the safe ones.
package hardening

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

const (
	dropAll corev1.Capability = "ALL"

	wholePod = "pod"

	seccompDefault = "seccompProfile=RuntimeDefault"
	noEscalation   = "allowPrivilegeEscalation=false"
	nonRoot        = "runAsNonRoot=true"
	dropsAll       = "capabilities.drop=ALL"
)

// Plan describes what Harden changed and what it left for a person to judge.
type Plan struct {
	Changes  []string
	Findings []string
}

// Harden fills in missing settings on the pod and never overrides one that is already set.
func Harden(pod *corev1.PodSpec, defaults *srev1alpha1.ResourceDefaults) Plan {
	work := &hardener{pod: pod, defaults: defaults}

	if pod.OS != nil && pod.OS.Name == corev1.Windows {
		work.finding(wholePod, "runs on Windows, where these settings do not apply")

		return work.plan
	}

	if pod.Resources != nil {
		work.finding(wholePod, "sets resources for the whole pod, so container resources were not checked")
	}

	work.nodeAccess()
	work.seccomp()

	for i := range pod.InitContainers {
		work.container(&pod.InitContainers[i])
	}

	for i := range pod.Containers {
		work.container(&pod.Containers[i])
	}

	return work.plan
}

type hardener struct {
	pod      *corev1.PodSpec
	defaults *srev1alpha1.ResourceDefaults
	plan     Plan
}

func (h *hardener) change(where, setting string) {
	h.plan.Changes = append(h.plan.Changes, describe(where, setting))
}

func (h *hardener) finding(where, problem string) {
	h.plan.Findings = append(h.plan.Findings, describe(where, problem))
}

func (h *hardener) nodeAccess() {
	for shared, isShared := range map[string]bool{
		"network": h.pod.HostNetwork, "processes": h.pod.HostPID, "IPC": h.pod.HostIPC,
	} {
		if isShared {
			h.finding(wholePod, "shares the node's "+shared)
		}
	}

	for i := range h.pod.Volumes {
		if source := h.pod.Volumes[i].HostPath; source != nil {
			h.finding(wholePod, "mounts "+source.Path+" from the node")
		}
	}

	slices.Sort(h.plan.Findings)
}

func (h *hardener) seccomp() {
	if profile := h.podSecurity().SeccompProfile; profile != nil {
		h.reportUnconfined(wholePod, profile)

		return
	}

	inheritsFromPod := func(container corev1.Container) bool {
		return container.SecurityContext == nil || container.SecurityContext.SeccompProfile == nil
	}
	if !slices.ContainsFunc(slices.Concat(h.pod.InitContainers, h.pod.Containers), inheritsFromPod) {
		return
	}

	if h.pod.SecurityContext == nil {
		h.pod.SecurityContext = &corev1.PodSecurityContext{}
	}

	h.pod.SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	h.change(wholePod, seccompDefault)
}

func (h *hardener) container(container *corev1.Container) {
	if h.pod.Resources == nil {
		h.resource(container, corev1.ResourceCPU, &h.defaults.CPURequest, &h.defaults.CPULimit)
		h.resource(container, corev1.ResourceMemory, &h.defaults.MemoryRequest, &h.defaults.MemoryLimit)
	}

	if container.SecurityContext == nil {
		container.SecurityContext = &corev1.SecurityContext{}
	}

	h.security(container)

	if equality.Semantic.DeepEqual(container.SecurityContext, &corev1.SecurityContext{}) {
		container.SecurityContext = nil
	}
}

func (h *hardener) resource(container *corev1.Container, name corev1.ResourceName, request, limit *resource.Quantity) {
	// With a limit and no request, Kubernetes already uses the limit as the request.
	if _, hasLimit := container.Resources.Limits[name]; hasLimit {
		return
	}

	newLimit := *limit

	if existing, hasRequest := container.Resources.Requests[name]; !hasRequest {
		setQuantity(&container.Resources.Requests, name, *request)
		h.change(container.Name, requestSetting(name, *request))
	} else if existing.Cmp(newLimit) > 0 {
		newLimit = existing
	}

	setQuantity(&container.Resources.Limits, name, newLimit)
	h.change(container.Name, limitSetting(name, newLimit))
}

func (h *hardener) security(container *corev1.Container) {
	if ptr.Deref(container.SecurityContext.Privileged, false) {
		h.finding(container.Name, "is privileged, which gives it full access to the node")

		return
	}

	if container.SecurityContext.SeccompProfile != nil {
		h.reportUnconfined(container.Name, container.SecurityContext.SeccompProfile)
	}

	h.privilegeEscalation(container)
	h.nonRoot(container)
	h.addedCapabilities(container)
	h.capabilities(container)

	if !ptr.Deref(container.SecurityContext.ReadOnlyRootFilesystem, false) {
		h.finding(container.Name,
			"can write to its root filesystem; check what it writes before setting readOnlyRootFilesystem")
	}
}

func (h *hardener) privilegeEscalation(container *corev1.Container) {
	switch allowed := container.SecurityContext.AllowPrivilegeEscalation; {
	case allowed != nil && *allowed:
		h.finding(container.Name, "explicitly allows privilege escalation")
	case allowed != nil:
	case addsSysAdmin(container):
		h.finding(container.Name, "adds SYS_ADMIN, which conflicts with allowPrivilegeEscalation=false")
	default:
		container.SecurityContext.AllowPrivilegeEscalation = new(false)
		h.change(container.Name, noEscalation)
	}
}

func (h *hardener) nonRoot(container *corev1.Container) {
	switch required := h.runAsNonRoot(container); {
	case required != nil && *required:
	case h.declaresNonRootUser(container) && required == nil:
		container.SecurityContext.RunAsNonRoot = new(true)
		h.change(container.Name, nonRoot)
	case required != nil:
		h.finding(container.Name, "explicitly allows running as root")
	default:
		h.finding(container.Name,
			"may run as root: no non-root user is declared, so runAsNonRoot could stop it from starting")
	}
}

func (h *hardener) addedCapabilities(container *corev1.Container) {
	if container.SecurityContext.Capabilities == nil {
		return
	}

	var added []string

	for _, capability := range container.SecurityContext.Capabilities.Add {
		// Kubernetes' strictest profile allows this one.
		if capability != "NET_BIND_SERVICE" {
			added = append(added, string(capability))
		}
	}

	if len(added) > 0 {
		h.finding(container.Name, "adds capabilities: "+strings.Join(added, ", "))
	}
}

func (h *hardener) capabilities(container *corev1.Container) {
	if container.SecurityContext.Capabilities == nil {
		container.SecurityContext.Capabilities = &corev1.Capabilities{}
	}

	capabilities := container.SecurityContext.Capabilities

	switch {
	case slices.Contains(capabilities.Drop, dropAll):
	case len(capabilities.Drop) > 0:
		h.finding(container.Name, "drops only some capabilities")
	case ptr.Deref(h.runAsNonRoot(container), false):
		capabilities.Drop = []corev1.Capability{dropAll}

		h.change(container.Name, dropsAll)
	default:
		h.finding(container.Name, "keeps the default capabilities, because an app running as root may need them")
	}

	if equality.Semantic.DeepEqual(capabilities, &corev1.Capabilities{}) {
		container.SecurityContext.Capabilities = nil
	}
}

func (h *hardener) reportUnconfined(where string, profile *corev1.SeccompProfile) {
	if profile.Type == corev1.SeccompProfileTypeUnconfined {
		h.finding(where, "explicitly turns seccomp off")
	}
}

func (h *hardener) podSecurity() *corev1.PodSecurityContext {
	return new(ptr.Deref(h.pod.SecurityContext, corev1.PodSecurityContext{}))
}

func (h *hardener) runAsNonRoot(container *corev1.Container) *bool {
	if container.SecurityContext.RunAsNonRoot != nil {
		return container.SecurityContext.RunAsNonRoot
	}

	return h.podSecurity().RunAsNonRoot
}

func (h *hardener) declaresNonRootUser(container *corev1.Container) bool {
	user := container.SecurityContext.RunAsUser
	if user == nil {
		user = h.podSecurity().RunAsUser
	}

	return user != nil && *user > 0
}

func describe(where, what string) string {
	return where + ": " + what
}

type quantitySetting func(corev1.ResourceName, resource.Quantity) string

func requestSetting(name corev1.ResourceName, value resource.Quantity) string {
	return fmt.Sprintf("requests.%s=%s", name, &value)
}

func limitSetting(name corev1.ResourceName, value resource.Quantity) string {
	return fmt.Sprintf("limits.%s=%s", name, &value)
}

func addsSysAdmin(container *corev1.Container) bool {
	capabilities := container.SecurityContext.Capabilities

	return capabilities != nil && slices.ContainsFunc(capabilities.Add, func(added corev1.Capability) bool {
		return added == "SYS_ADMIN" || added == "CAP_SYS_ADMIN" || added == dropAll
	})
}

func setQuantity(list *corev1.ResourceList, name corev1.ResourceName, value resource.Quantity) {
	if *list == nil {
		*list = corev1.ResourceList{}
	}

	(*list)[name] = value
}
