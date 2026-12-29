package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	srev1alpha1 "github.com/vladzabolotnyi/tyk-sre-home-task/api/v1alpha1"
)

func TestPreviewReportsWithoutChangingWorkloads(t *testing.T) {
	t.Parallel()

	namespace := createNamespace(t)
	deployment := newDeployment(namespace, "web")
	must(t, testClient.Create(t.Context(), deployment))
	createPod(t, namespace, "standalone")

	before := deployment.ResourceVersion
	status := preview(t, &srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{namespace}})

	if status.ToPatch != 1 || status.ToReport != 1 {
		t.Errorf("to patch = %d, to report = %d, want 1 and 1: %+v", status.ToPatch, status.ToReport, status.Workloads)
	}

	must(t, testClient.Get(t.Context(), client.ObjectKeyFromObject(deployment), deployment))

	if deployment.ResourceVersion != before {
		t.Error("preview changed the Deployment")
	}
}

func TestPreviewOnlyReportsWorkloadsItCannotSafelyPatch(t *testing.T) {
	t.Parallel()

	for name, build := range unpatchableWorkloads() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			namespace := createNamespace(t)
			must(t, testClient.Create(t.Context(), build(namespace)))

			status := preview(t, &srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{namespace}})
			if len(status.Workloads) != 1 {
				t.Fatalf("workloads = %+v, want exactly one", status.Workloads)
			}

			if got := status.Workloads[0]; got.Action != srev1alpha1.ActionReport || got.Reason == "" {
				t.Errorf("report = %+v, want action Report with a reason", got)
			}
		})
	}
}

func unpatchableWorkloads() map[string]func(namespace string) client.Object {
	return map[string]func(namespace string) client.Object{
		"paused Deployment": func(namespace string) client.Object {
			deployment := newDeployment(namespace, "target")
			deployment.Spec.Paused = true

			return deployment
		},
		"Deployment managed by an operator": func(namespace string) client.Object {
			deployment := newDeployment(namespace, "target")
			deployment.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: "example.com/v1", Kind: "Database", Name: "db", UID: "1", Controller: new(true),
			}}

			return deployment
		},
		"DaemonSet with OnDelete": func(namespace string) client.Object {
			spec := newDeployment(namespace, "target").Spec

			return &appsv1.DaemonSet{
				Name: "target", Namespace: namespace,
				Spec: appsv1.DaemonSetSpec{
					Selector: spec.Selector, Template: spec.Template,
					UpdateStrategy: appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType},
				},
			}
		},
		"Deployment scaled to zero": func(namespace string) client.Object {
			deployment := newDeployment(namespace, "target")
			deployment.Spec.Replicas = new(int32(0))

			return deployment
		},
		"CronJob": func(namespace string) client.Object {
			template := newDeployment(namespace, "target").Spec.Template
			template.Spec.RestartPolicy = corev1.RestartPolicyNever

			return &batchv1.CronJob{
				Name: "target", Namespace: namespace,
				Spec: batchv1.CronJobSpec{
					Schedule:    "@daily",
					JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: template}},
				},
			}
		},
	}
}

func TestPreviewReportsPodWithFakeOwner(t *testing.T) {
	t.Parallel()

	namespace := createNamespace(t)
	deployment := newDeployment(namespace, "web")
	must(t, testClient.Create(t.Context(), deployment))
	createPod(t, namespace, "hidden", func(pod *corev1.Pod) {
		pod.OwnerReferences = []metav1.OwnerReference{
			*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind(kindDeployment)),
		}
	})

	status := preview(t, &srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{namespace}})
	if len(status.Workloads) != 2 {
		t.Errorf("workloads = %+v, want the Deployment and the pod", status.Workloads)
	}
}

func TestPreviewCountsOwnedWorkloadsOnce(t *testing.T) {
	t.Parallel()

	namespace := createNamespace(t)
	deployment := newDeployment(namespace, "web")
	must(t, testClient.Create(t.Context(), deployment))
	must(t, testClient.Create(t.Context(), &appsv1.ReplicaSet{
		Name: "web-1", Namespace: namespace,
		OwnerReferences: []metav1.OwnerReference{
			*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind(kindDeployment)),
		},
		Spec: appsv1.ReplicaSetSpec{Selector: deployment.Spec.Selector, Template: deployment.Spec.Template},
	}))

	status := preview(t, &srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{namespace}})
	if len(status.Workloads) != 1 {
		t.Errorf("workloads = %+v, want only the Deployment", status.Workloads)
	}
}

func TestPreviewSurvivesHugeWorkloads(t *testing.T) {
	t.Parallel()

	namespace := createNamespace(t)
	must(t, testClient.Create(t.Context(), newDeployment(namespace, "normal")))

	for i := range 6 {
		huge := newDeployment(namespace, fmt.Sprintf("huge-%d", i))
		for j := range 400 {
			huge.Spec.Template.Spec.Containers = append(huge.Spec.Template.Spec.Containers,
				corev1.Container{Name: fmt.Sprintf("container-%d", j), Image: "unused"})
		}

		must(t, testClient.Create(t.Context(), huge))
	}

	status := preview(t, &srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{namespace}})
	if status.ToPatch != 1 || status.ToReport != 6 {
		t.Errorf("to patch = %d, to report = %d, want 1 and 6", status.ToPatch, status.ToReport)
	}
}

func TestPreviewWarnsWhenFailedChangeWouldStopApp(t *testing.T) {
	t.Parallel()

	namespace := createNamespace(t)
	recreate := newDeployment(namespace, "recreate")
	recreate.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
	must(t, testClient.Create(t.Context(), recreate))

	status := preview(t, &srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{namespace}})
	if risks := strings.Join(status.Workloads[0].Risks, " "); !strings.Contains(risks, "all pods stop at once") ||
		!strings.Contains(risks, "no readiness probe") {
		t.Errorf("risks = %q, want the strategy and the missing probe", risks)
	}
}

func TestPreviewFollowsSelector(t *testing.T) {
	t.Parallel()

	namespace := createNamespace(t)
	must(t, testClient.Create(t.Context(), newDeployment(namespace, "wanted")))
	must(t, testClient.Create(t.Context(), newDeployment(namespace, "other")))

	status := preview(t, &srev1alpha1.WorkloadHardeningSpec{
		Namespaces: []string{namespace},
		Selector:   &metav1.LabelSelector{MatchLabels: map[string]string{"app": "wanted"}},
	})

	if len(status.Workloads) != 1 || status.Workloads[0].Name != "wanted" {
		t.Errorf("workloads = %+v, want only %q", status.Workloads, "wanted")
	}
}

func TestAPIServerFillsHardeningDefaults(t *testing.T) {
	t.Parallel()

	request := newHardening(&srev1alpha1.WorkloadHardeningSpec{Namespaces: []string{"any"}})
	must(t, testClient.Create(t.Context(), request))

	if request.Spec.Mode != srev1alpha1.ModePreview {
		t.Errorf("mode = %q, want %q", request.Spec.Mode, srev1alpha1.ModePreview)
	}

	if got := request.Spec.Defaults.MemoryLimit.String(); got != "512Mi" {
		t.Errorf("default memory limit = %s, want 512Mi", got)
	}

	request.Spec.Namespaces = []string{"another"}
	if err := testClient.Update(t.Context(), request); !apierrors.IsInvalid(err) {
		t.Errorf("error = %v, want changing the namespaces to be rejected", err)
	}
}

func TestAPIServerRejectsRequestAboveLimit(t *testing.T) {
	t.Parallel()

	request := newHardening(&srev1alpha1.WorkloadHardeningSpec{
		Namespaces: []string{"any"},
		Defaults:   srev1alpha1.ResourceDefaults{MemoryRequest: resource.MustParse("1Gi")},
	})
	if err := testClient.Create(t.Context(), request); !apierrors.IsInvalid(err) {
		t.Errorf("error = %v, want a 1Gi request with the default 512Mi limit to be rejected", err)
	}
}

func TestAPIServerRejectsNegativeDefaults(t *testing.T) {
	t.Parallel()

	request := newHardening(&srev1alpha1.WorkloadHardeningSpec{
		Namespaces: []string{"any"},
		Defaults:   srev1alpha1.ResourceDefaults{CPURequest: resource.MustParse("-1")},
	})
	if err := testClient.Create(t.Context(), request); !apierrors.IsInvalid(err) {
		t.Errorf("error = %v, want a negative request to be rejected", err)
	}
}

func preview(t *testing.T, spec *srev1alpha1.WorkloadHardeningSpec) *srev1alpha1.WorkloadHardeningStatus {
	t.Helper()

	request := newHardening(spec)
	must(t, testClient.Create(t.Context(), request))

	reconciler := &WorkloadHardeningReconciler{Client: testClient, Live: testClient, Now: time.Now}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{Name: request.Name})
	must(t, err)
	must(t, testClient.Get(t.Context(), client.ObjectKeyFromObject(request), request))

	return &request.Status
}

func newHardening(spec *srev1alpha1.WorkloadHardeningSpec) *srev1alpha1.WorkloadHardening {
	return &srev1alpha1.WorkloadHardening{GenerateName: "hardening-", Spec: *spec}
}

func newDeployment(namespace, app string) *appsv1.Deployment {
	labels := map[string]string{"app": app}

	return &appsv1.Deployment{
		Name: app, Namespace: namespace,
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				Labels: labels,
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: app, Image: "unused"}}},
			},
		},
	}
}
