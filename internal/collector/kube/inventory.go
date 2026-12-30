// Package kube lists workloads from the Kubernetes API (read-only) as domain types.
package kube

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/trikorai/trikor/internal/kubelist"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/trikorai/trikor/internal/domain"
)

// Filter selects which workloads are listed.
type Filter struct {
	Namespaces        []string // include list; empty = all namespaces
	ExcludeNamespaces []string
	LabelSelector     string // standard Kubernetes label selector, e.g. "team=payments"
}

// Inventory lists workloads using only get/list calls.
type Inventory struct {
	client  kubernetes.Interface
	dyn     dynamic.Interface // VPA / KEDA CRDs; nil = not checked (a detection gap)
	cluster string
}

// NewInventory returns an Inventory; cluster is recorded on every WorkloadRef. dyn reads the
// VPA and KEDA CRDs; nil leaves every workload with a detection gap (fail closed).
func NewInventory(client kubernetes.Interface, dyn dynamic.Interface, cluster string) *Inventory {
	return &Inventory{client: client, dyn: dyn, cluster: cluster}
}

// ListWorkloads returns Deployments, StatefulSets, DaemonSets, CronJobs and standalone Jobs
// with HPA, VPA and KEDA info, sorted by ref.
func (i *Inventory) ListWorkloads(ctx context.Context, f Filter) ([]domain.Workload, error) {
	namespaces := f.Namespaces
	if len(namespaces) == 0 {
		namespaces = []string{metav1.NamespaceAll}
	}
	opts := metav1.ListOptions{LabelSelector: f.LabelSelector}

	var out []domain.Workload
	for _, ns := range namespaces {
		ws, err := i.listNamespace(ctx, ns, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, ws...)
	}
	out = slices.DeleteFunc(out, func(w domain.Workload) bool {
		return slices.Contains(f.ExcludeNamespaces, w.Ref.Namespace)
	})
	slices.SortFunc(out, func(a, b domain.Workload) int {
		return cmp.Or(
			cmp.Compare(a.Ref.Namespace, b.Ref.Namespace),
			cmp.Compare(a.Ref.Kind, b.Ref.Kind),
			cmp.Compare(a.Ref.Name, b.Ref.Name),
		)
	})
	return out, nil
}

func (i *Inventory) listNamespace(ctx context.Context, ns string, opts metav1.ListOptions) ([]domain.Workload, error) {
	apps := i.client.AppsV1()
	var out []domain.Workload

	deps, err := kubelist.All(ctx, opts, apps.Deployments(ns).List, func(l *appsv1.DeploymentList) []appsv1.Deployment { return l.Items })
	if err != nil {
		return nil, fmt.Errorf("list deployments in %q: %w", ns, err)
	}
	for _, d := range deps {
		out = append(out, i.workload(d.ObjectMeta, domain.Deployment, replicas(d.Spec.Replicas), d.Spec.Template.Spec))
	}

	sts, err := kubelist.All(ctx, opts, apps.StatefulSets(ns).List, func(l *appsv1.StatefulSetList) []appsv1.StatefulSet { return l.Items })
	if err != nil {
		return nil, fmt.Errorf("list statefulsets in %q: %w", ns, err)
	}
	for _, s := range sts {
		out = append(out, i.workload(s.ObjectMeta, domain.StatefulSet, replicas(s.Spec.Replicas), s.Spec.Template.Spec))
	}

	dss, err := kubelist.All(ctx, opts, apps.DaemonSets(ns).List, func(l *appsv1.DaemonSetList) []appsv1.DaemonSet { return l.Items })
	if err != nil {
		return nil, fmt.Errorf("list daemonsets in %q: %w", ns, err)
	}
	for _, d := range dss {
		out = append(out, i.workload(d.ObjectMeta, domain.DaemonSet, d.Status.DesiredNumberScheduled, d.Spec.Template.Spec))
	}

	batch := i.client.BatchV1()
	cjs, err := kubelist.All(ctx, opts, batch.CronJobs(ns).List, func(l *batchv1.CronJobList) []batchv1.CronJob { return l.Items })
	if err != nil {
		return nil, fmt.Errorf("list cronjobs in %q: %w", ns, err)
	}
	for _, c := range cjs {
		out = append(out, i.workload(c.ObjectMeta, domain.CronJob, 1, c.Spec.JobTemplate.Spec.Template.Spec))
	}
	jobs, err := kubelist.All(ctx, opts, batch.Jobs(ns).List, func(l *batchv1.JobList) []batchv1.Job { return l.Items })
	if err != nil {
		return nil, fmt.Errorf("list jobs in %q: %w", ns, err)
	}
	for _, j := range jobs {
		if ownedByCronJob(j.ObjectMeta) {
			continue // a run of a CronJob: the CronJob is the workload
		}
		out = append(out, i.workload(j.ObjectMeta, domain.Job, replicas(j.Spec.Parallelism), j.Spec.Template.Spec))
	}

	// HPAs are listed without the label selector: they rarely carry the workload's labels.
	hpas, err := kubelist.All(ctx, metav1.ListOptions{}, i.client.AutoscalingV2().HorizontalPodAutoscalers(ns).List, func(l *autoscalingv2.HorizontalPodAutoscalerList) []autoscalingv2.HorizontalPodAutoscaler {
		return l.Items
	})
	if err != nil {
		return nil, fmt.Errorf("list hpas in %q: %w", ns, err)
	}
	attachHPAs(out, hpas)
	if err := i.attachAutoscalers(ctx, ns, out); err != nil {
		return nil, err
	}
	return out, nil
}

func ownedByCronJob(m metav1.ObjectMeta) bool {
	return slices.ContainsFunc(m.OwnerReferences, func(o metav1.OwnerReference) bool { return o.Kind == "CronJob" })
}

// gpus counts requested accelerators: any extended resource named "<vendor>/gpu".
func gpus(r corev1.ResourceRequirements) int64 {
	var n int64
	for _, l := range []corev1.ResourceList{r.Limits, r.Requests} {
		for name, q := range l {
			if strings.HasSuffix(string(name), "/gpu") && q.Value() > n {
				n = q.Value()
			}
		}
	}
	return n
}

func (i *Inventory) workload(meta metav1.ObjectMeta, kind domain.WorkloadKind, reps int32, pod corev1.PodSpec) domain.Workload {
	cs := make([]domain.Container, 0, len(pod.Containers))
	for _, c := range pod.Containers {
		cs = append(cs, domain.Container{
			Name:    c.Name,
			Image:   c.Image,
			Current: resources(c.Resources),
			IsJVM:   isJVM(c),
			GPUs:    gpus(c.Resources),
		})
	}
	return domain.Workload{
		Ref:         domain.WorkloadRef{Cluster: i.cluster, Namespace: meta.Namespace, Kind: kind, Name: meta.Name},
		Replicas:    reps,
		Containers:  cs,
		Labels:      meta.Labels,
		Annotations: meta.Annotations,
		CreatedAt:   meta.CreationTimestamp.Time,
	}
}

// replicas applies the Kubernetes default of 1 when spec.replicas is unset.
func replicas(r *int32) int32 {
	if r == nil {
		return 1
	}
	return *r
}

func resources(r corev1.ResourceRequirements) domain.Resources {
	var out domain.Resources
	if q, ok := r.Requests[corev1.ResourceCPU]; ok {
		out.CPURequestMilli = q.MilliValue()
	}
	if q, ok := r.Limits[corev1.ResourceCPU]; ok {
		out.CPULimitMilli = q.MilliValue()
	}
	if q, ok := r.Requests[corev1.ResourceMemory]; ok {
		out.MemRequestBytes = q.Value()
	}
	if q, ok := r.Limits[corev1.ResourceMemory]; ok {
		out.MemLimitBytes = q.Value()
	}
	return out
}

var jvmMarkers = []string{"-Xmx", "-Xms", "MaxRAMPercentage", "InitialRAMPercentage"}
var jvmEnvNames = []string{"JAVA_TOOL_OPTIONS", "JAVA_OPTS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS"}

// isJVM detects heap flags in command/args/env, or a Java options env var.
func isJVM(c corev1.Container) bool {
	hasMarker := func(s string) bool {
		return slices.ContainsFunc(jvmMarkers, func(m string) bool { return strings.Contains(s, m) })
	}
	if slices.ContainsFunc(c.Command, hasMarker) || slices.ContainsFunc(c.Args, hasMarker) {
		return true
	}
	return slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool {
		return slices.Contains(jvmEnvNames, e.Name) || hasMarker(e.Value)
	})
}

// attachHPAs sets HPA info on workloads targeted via scaleTargetRef (same namespace).
func attachHPAs(ws []domain.Workload, hpas []autoscalingv2.HorizontalPodAutoscaler) {
	for _, h := range hpas {
		ref := h.Spec.ScaleTargetRef
		for idx := range ws {
			w := &ws[idx]
			if w.Ref.Namespace != h.Namespace || string(w.Ref.Kind) != ref.Kind || w.Ref.Name != ref.Name {
				continue
			}
			w.HPA = domain.HPAInfo{
				Enabled:      true,
				MinReplicas:  replicas(h.Spec.MinReplicas),
				MaxReplicas:  h.Spec.MaxReplicas,
				CPUTargetPct: utilizationTarget(h.Spec.Metrics, corev1.ResourceCPU),
				MemTargetPct: utilizationTarget(h.Spec.Metrics, corev1.ResourceMemory),
			}
			w.DetectionGaps = append(w.DetectionGaps, containerResourceGaps(h)...)
		}
	}
}

// containerResourceGaps: a ContainerResource utilization target depends on one container's
// request, and the replica model is per pod. Changing that request could make the HPA scale,
// so the workload fails closed instead of being modeled wrong.
func containerResourceGaps(h autoscalingv2.HorizontalPodAutoscaler) []string {
	var gaps []string
	for _, m := range h.Spec.Metrics {
		c := m.ContainerResource
		if m.Type != autoscalingv2.ContainerResourceMetricSourceType || c == nil || c.Target.Type != autoscalingv2.UtilizationMetricType {
			continue
		}
		gaps = append(gaps, fmt.Sprintf("hpa %s scales on container %q %s utilization (ContainerResource metric), which trikor does not model per container", h.Name, c.Container, c.Name))
	}
	return gaps
}

func utilizationTarget(metrics []autoscalingv2.MetricSpec, name corev1.ResourceName) *int32 {
	for _, m := range metrics {
		if m.Type == autoscalingv2.ResourceMetricSourceType && m.Resource != nil &&
			m.Resource.Name == name && m.Resource.Target.Type == autoscalingv2.UtilizationMetricType {
			return m.Resource.Target.AverageUtilization
		}
	}
	return nil
}
