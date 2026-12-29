package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Traffic sent to a node's address arrives with a node's address as its source,
// so the policy cannot match it to the other workload.
func exposures(ctx context.Context, reader client.Reader, namespace string, pods []corev1.Pod) ([]string, error) {
	var services corev1.ServiceList
	if err := reader.List(ctx, &services, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list services in %q: %w", namespace, err)
	}

	var found []string

	for i := range services.Items {
		if service := &services.Items[i]; opensNodePort(service) && selectsAny(service, pods) {
			found = append(found, "Service "+namespace+"/"+service.Name)
		}
	}

	return append(found, hostPorts(pods)...), nil
}

func hostPorts(pods []corev1.Pod) []string {
	var found []string

	for i := range pods {
		if usesHostPort(&pods[i]) {
			found = append(found, "hostPort of pod "+pods[i].Namespace+"/"+pods[i].Name)
		}
	}

	return found
}

func opensNodePort(service *corev1.Service) bool {
	return len(service.Spec.ExternalIPs) > 0 || service.Spec.Type == corev1.ServiceTypeLoadBalancer ||
		service.Spec.Type == corev1.ServiceTypeNodePort
}

func selectsAny(service *corev1.Service, pods []corev1.Pod) bool {
	if len(service.Spec.Selector) == 0 {
		return false
	}

	selector := labels.SelectorFromSet(service.Spec.Selector)

	return slices.ContainsFunc(pods, func(pod corev1.Pod) bool { return selector.Matches(labels.Set(pod.Labels)) })
}

func usesHostPort(pod *corev1.Pod) bool {
	// Kubernetes fills in hostPort for these, and they have their own warning.
	if pod.Spec.HostNetwork {
		return false
	}

	return slices.ContainsFunc(slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers),
		func(container corev1.Container) bool {
			return slices.ContainsFunc(container.Ports, func(port corev1.ContainerPort) bool { return port.HostPort > 0 })
		})
}

func exposureWarning(found []string) string {
	const shown = 5

	more := ""
	if len(found) > shown {
		more = fmt.Sprintf(" and %d more", len(found)-shown)
		found = found[:shown]
	}

	return "The other side can still get through on a node's address, which network policies do not block here: " +
		strings.Join(found, ", ") + more + "."
}
