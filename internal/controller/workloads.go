package controller

import (
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const blockedByOnDelete = "its update strategy is OnDelete, so running pods would not change"

type workload struct {
	kind   string
	object client.Object
	labels map[string]string
	pod    *corev1.PodSpec

	// Why the tool must not patch it. Empty when it may.
	blocked string
}

type workloadLister func(context.Context, client.Reader, string) ([]workload, error)

func listWorkloads(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var found []workload

	for _, list := range []workloadLister{
		listDeployments, listStatefulSets, listDaemonSets, listCronJobs, listJobs, listReplicaSets, listPods,
	} {
		workloads, err := list(ctx, reader, namespace)
		if err != nil {
			return nil, err
		}

		found = append(found, workloads...)
	}

	return slices.DeleteFunc(found, func(w workload) bool {
		return !w.object.GetDeletionTimestamp().IsZero() || ownedByBuiltIn(w.object)
	}), nil
}

func listDeployments(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list appsv1.DeploymentList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	return convert(list.Items, func(deployment *appsv1.Deployment) workload {
		blocked := ""
		if deployment.Spec.Paused {
			blocked = "its rollout is paused, so running pods would not change"
		}

		return patchable("Deployment", deployment, &deployment.Spec.Template, blocked)
	}), nil
}

func listStatefulSets(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list appsv1.StatefulSetList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	return convert(list.Items, func(set *appsv1.StatefulSet) workload {
		blocked := ""
		if set.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
			blocked = blockedByOnDelete
		}

		return patchable("StatefulSet", set, &set.Spec.Template, blocked)
	}), nil
}

func listDaemonSets(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list appsv1.DaemonSetList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	return convert(list.Items, func(set *appsv1.DaemonSet) workload {
		blocked := ""
		if set.Spec.UpdateStrategy.Type == appsv1.OnDeleteDaemonSetStrategyType {
			blocked = blockedByOnDelete
		}

		return patchable("DaemonSet", set, &set.Spec.Template, blocked)
	}), nil
}

func listCronJobs(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list batchv1.CronJobList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	return convert(list.Items, func(c *batchv1.CronJob) workload {
		template := &c.Spec.JobTemplate.Spec.Template

		return workload{
			kind: "CronJob", object: c, labels: template.Labels, pod: &template.Spec,
			blocked: "a change would only show up in a future run, too late to notice a failure",
		}
	}), nil
}

func listJobs(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list batchv1.JobList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	running := slices.DeleteFunc(list.Items, func(j batchv1.Job) bool { return j.Status.CompletionTime != nil })

	return convert(running, func(j *batchv1.Job) workload {
		return workload{
			kind: "Job", object: j, labels: j.Spec.Template.Labels, pod: &j.Spec.Template.Spec,
			blocked: "the pod template of a Job cannot be changed",
		}
	}), nil
}

func listReplicaSets(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list appsv1.ReplicaSetList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	return convert(list.Items, func(r *appsv1.ReplicaSet) workload {
		return workload{
			kind: "ReplicaSet", object: r, labels: r.Spec.Template.Labels, pod: &r.Spec.Template.Spec,
			blocked: "a ReplicaSet does not replace its running pods after a change",
		}
	}), nil
}

func listPods(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list corev1.PodList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	running := slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return isFinished(&p) })

	return convert(running, func(p *corev1.Pod) workload {
		return workload{
			kind: "Pod", object: p, labels: p.Labels, pod: &p.Spec,
			blocked: "a running pod cannot be changed, and nothing would recreate it",
		}
	}), nil
}

func listIn(ctx context.Context, reader client.Reader, namespace string, list client.ObjectList) error {
	if err := reader.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list %T in %q: %w", list, namespace, err)
	}

	return nil
}

func convert[T any](items []T, toWorkload func(*T) workload) []workload {
	workloads := make([]workload, 0, len(items))
	for i := range items {
		workloads = append(workloads, toWorkload(&items[i]))
	}

	return workloads
}

func patchable(kind string, object client.Object, template *corev1.PodTemplateSpec, blocked string) workload {
	if owner := metav1.GetControllerOf(object); owner != nil {
		blocked = fmt.Sprintf("it is managed by %s %q, which may undo the change", owner.Kind, owner.Name)
	}

	return workload{kind: kind, object: object, labels: template.Labels, pod: &template.Spec, blocked: blocked}
}

// Such an object is already covered by its owner. Objects owned by a custom
// resource are kept, because nothing else would report them.
func ownedByBuiltIn(object client.Object) bool {
	owner := metav1.GetControllerOf(object)
	if owner == nil {
		return false
	}

	group := schema.FromAPIVersionAndKind(owner.APIVersion, owner.Kind).Group

	return group == appsv1.GroupName || group == batchv1.GroupName
}

func isFinished(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}
