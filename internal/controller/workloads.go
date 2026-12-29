package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	kindDeployment  = "Deployment"
	kindStatefulSet = "StatefulSet"
	kindDaemonSet   = "DaemonSet"
	kindReplicaSet  = "ReplicaSet"
	kindCronJob     = "CronJob"
	kindJob         = "Job"
	kindPod         = "Pod"

	blockedByNoPods   = "it has no pods, so a problem with the change would only show up later"
	blockedByOnDelete = "its update strategy is OnDelete, so running pods would not change"
)

var errNotPatchable = errors.New("workload kind cannot be patched")

type workload struct {
	kind   string
	object client.Object
	labels map[string]string
	pod    *corev1.PodSpec

	// Picks the pods and ReplicaSets that this workload may own.
	selector *metav1.LabelSelector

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

	return withoutOwned(found), nil
}

func withoutOwned(found []workload) []workload {
	owners := make(map[types.UID]*workload, len(found))
	for i := range found {
		owners[found[i].object.GetUID()] = &found[i]
	}

	var independent []workload

	for i := range found {
		if found[i].object.GetDeletionTimestamp().IsZero() && !coveredByOwner(&found[i], owners) {
			independent = append(independent, found[i])
		}
	}

	return independent
}

func getPatchable(ctx context.Context, reader client.Reader, kind string, key client.ObjectKey) (workload, error) {
	switch kind {
	case kindDeployment:
		return get(ctx, reader, key, &appsv1.Deployment{}, fromDeployment)
	case kindStatefulSet:
		return get(ctx, reader, key, &appsv1.StatefulSet{}, fromStatefulSet)
	case kindDaemonSet:
		return get(ctx, reader, key, &appsv1.DaemonSet{}, fromDaemonSet)
	default:
		return workload{}, fmt.Errorf("%w: %s", errNotPatchable, kind)
	}
}

func get[T client.Object](
	ctx context.Context, reader client.Reader, key client.ObjectKey, object T, toWorkload func(T) workload,
) (workload, error) {
	if err := reader.Get(ctx, key, object); err != nil {
		return workload{}, fmt.Errorf("get %s: %w", key, err)
	}

	return toWorkload(object), nil
}

func listDeployments(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list appsv1.DeploymentList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	return convert(list.Items, fromDeployment), nil
}

func fromDeployment(deployment *appsv1.Deployment) workload {
	blocked := ""
	if deployment.Spec.Paused {
		blocked = "its rollout is paused, so running pods would not change"
	}

	return patchable(kindDeployment, deployment, deployment.Spec.Selector, &deployment.Spec.Template, blocked)
}

func listStatefulSets(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list appsv1.StatefulSetList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	return convert(list.Items, fromStatefulSet), nil
}

func fromStatefulSet(set *appsv1.StatefulSet) workload {
	blocked := ""

	switch rolling := set.Spec.UpdateStrategy.RollingUpdate; {
	case set.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType:
		blocked = blockedByOnDelete
	case rolling != nil && ptr.Deref(rolling.Partition, 0) > 0:
		blocked = "its update strategy has a partition, so only some pods would change"
	default:
	}

	return patchable(kindStatefulSet, set, set.Spec.Selector, &set.Spec.Template, blocked)
}

func listDaemonSets(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list appsv1.DaemonSetList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	return convert(list.Items, fromDaemonSet), nil
}

func fromDaemonSet(set *appsv1.DaemonSet) workload {
	blocked := ""
	if set.Spec.UpdateStrategy.Type == appsv1.OnDeleteDaemonSetStrategyType {
		blocked = blockedByOnDelete
	}

	return patchable(kindDaemonSet, set, set.Spec.Selector, &set.Spec.Template, blocked)
}

func listCronJobs(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list batchv1.CronJobList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	return convert(list.Items, func(c *batchv1.CronJob) workload {
		template := &c.Spec.JobTemplate.Spec.Template

		return workload{
			kind: kindCronJob, object: c, labels: template.Labels, pod: &template.Spec,
			blocked: "a change would only show up in a future run, too late to notice a failure",
		}
	}), nil
}

func listJobs(ctx context.Context, reader client.Reader, namespace string) ([]workload, error) {
	var list batchv1.JobList
	if err := listIn(ctx, reader, namespace, &list); err != nil {
		return nil, err
	}

	running := slices.DeleteFunc(list.Items, func(j batchv1.Job) bool { return isJobFinished(&j) })

	return convert(running, func(j *batchv1.Job) workload {
		return workload{
			kind: kindJob, selector: j.Spec.Selector, object: j, labels: j.Spec.Template.Labels, pod: &j.Spec.Template.Spec,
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
			kind: kindReplicaSet, selector: r.Spec.Selector, object: r,
			labels: r.Spec.Template.Labels, pod: &r.Spec.Template.Spec,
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
			kind: kindPod, object: p, labels: p.Labels, pod: &p.Spec,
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

func patchable(
	kind string, object client.Object, selector *metav1.LabelSelector, template *corev1.PodTemplateSpec,
	blocked string,
) workload {
	if blocked == "" && stateOf(object).wanted == 0 {
		blocked = blockedByNoPods
	}

	if owner := metav1.GetControllerOf(object); owner != nil {
		blocked = fmt.Sprintf("it is managed by %s %q, which may undo the change", owner.Kind, owner.Name)
	}

	return workload{
		kind: kind, object: object, selector: selector, labels: template.Labels, pod: &template.Spec, blocked: blocked,
	}
}

// Anyone can write an owner reference, so a claim only counts if that owner
// really manages this object. Otherwise it would hide the object from the report.
func coveredByOwner(object *workload, owners map[types.UID]*workload) bool {
	reference := metav1.GetControllerOf(object.object)
	if reference == nil {
		return false
	}

	owner := owners[reference.UID]
	if owner == nil || !creates(owner.kind, object.kind) {
		return false
	}

	// A CronJob has no selector.
	if owner.selector == nil {
		return true
	}

	selector, err := metav1.LabelSelectorAsSelector(owner.selector)

	return err == nil && selector.Matches(labels.Set(object.labels))
}

func creates(owner, owned string) bool {
	switch owned {
	case kindReplicaSet:
		return owner == kindDeployment
	case kindJob:
		return owner == kindCronJob
	case kindPod:
		return slices.Contains([]string{kindReplicaSet, kindStatefulSet, kindDaemonSet, kindJob}, owner)
	default:
		return false
	}
}

func isJobFinished(job *batchv1.Job) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Status == corev1.ConditionTrue &&
			(condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed)
	})
}

func isFinished(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}
