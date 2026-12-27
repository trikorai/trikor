package kube

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/trikorai/trikor/internal/domain"
)

// SchedNode is a node as the scheduler sees it: allocatable resources, labels and taints.
type SchedNode struct {
	Node          // name, instance type, capacity (for pricing)
	AllocCPUMilli int64
	AllocMemBytes int64
	AllocPods     int64
	Zone          string
	Labels        map[string]string
	Taints        []NodeTaint
	Unschedulable bool
}

// NodeTaint is a node taint.
type NodeTaint struct{ Key, Value, Effect string }

// PodToleration is a pod toleration.
type PodToleration struct{ Key, Operator, Value, Effect string }

// PodContainer is one long-running container's requests (app containers and native sidecars).
type PodContainer struct {
	Name     string
	CPUMilli int64
	MemBytes int64
}

// SchedPod is a scheduled, unfinished pod.
type SchedPod struct {
	Namespace, Name, Node string
	Workload              domain.WorkloadRef // zero when not owned by a Deployment/StatefulSet/DaemonSet
	Controller            string             // controller owner kind; "" = bare pod
	Mirror                bool               // static pod
	Containers            []PodContainer
	InitCPUMilli          int64 // largest regular init container
	InitMemBytes          int64
	OverheadCPUMilli      int64
	OverheadMemBytes      int64
	NodeSelector          map[string]string
	Tolerations           []PodToleration
	HardConstraints       bool // required affinity/anti-affinity or DoNotSchedule spread
	Zonal                 bool // mounts a PersistentVolumeClaim
}

// listPage bounds each list call, so a large cluster is read in pages.
const listPage = 500

// SchedulingSnapshot reads every node and every scheduled, unfinished pod (read-only).
func (i *Inventory) SchedulingSnapshot(ctx context.Context) ([]SchedNode, []SchedPod, error) {
	list, err := i.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("list nodes: %w", err)
	}
	nodes := make([]SchedNode, 0, len(list.Items))
	for _, n := range list.Items {
		nodes = append(nodes, schedNodeOf(n))
	}
	slices.SortFunc(nodes, func(a, b SchedNode) int { return cmp.Compare(a.Name, b.Name) })

	var pods []SchedPod
	opts := metav1.ListOptions{Limit: listPage, FieldSelector: "spec.nodeName!=,status.phase!=Succeeded,status.phase!=Failed"}
	for {
		page, err := i.client.CoreV1().Pods("").List(ctx, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("list pods in all namespaces: %w", err)
		}
		for _, p := range page.Items {
			// The field selector already does this; the check keeps fakes and old servers honest.
			if p.Spec.NodeName == "" || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
				continue
			}
			pods = append(pods, schedPodOf(p))
		}
		if page.Continue == "" {
			break
		}
		opts.Continue = page.Continue
	}
	return nodes, pods, nil
}

func schedNodeOf(n corev1.Node) SchedNode {
	base := nodeOf(n)
	out := SchedNode{
		Node:          base,
		AllocCPUMilli: n.Status.Allocatable.Cpu().MilliValue(),
		AllocMemBytes: n.Status.Allocatable.Memory().Value(),
		AllocPods:     n.Status.Allocatable.Pods().Value(),
		Zone:          n.Labels[corev1.LabelTopologyZone],
		Labels:        n.Labels,
		Unschedulable: n.Spec.Unschedulable,
	}
	for _, t := range n.Spec.Taints {
		out.Taints = append(out.Taints, NodeTaint{Key: t.Key, Value: t.Value, Effect: string(t.Effect)})
	}
	return out
}

func schedPodOf(p corev1.Pod) SchedPod {
	out := SchedPod{
		Namespace: p.Namespace, Name: p.Name, Node: p.Spec.NodeName,
		NodeSelector: p.Spec.NodeSelector,
		Mirror:       p.Annotations[corev1.MirrorPodAnnotationKey] != "",
	}
	if o := metav1.GetControllerOf(&p); o != nil {
		out.Controller = o.Kind
		out.Workload = workloadOf(p, *o)
	}
	for _, c := range p.Spec.Containers {
		out.Containers = append(out.Containers, podContainer(c))
	}
	for _, c := range p.Spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			out.Containers = append(out.Containers, podContainer(c)) // native sidecar: runs alongside
			continue
		}
		out.InitCPUMilli = max(out.InitCPUMilli, c.Resources.Requests.Cpu().MilliValue())
		out.InitMemBytes = max(out.InitMemBytes, c.Resources.Requests.Memory().Value())
	}
	out.OverheadCPUMilli = p.Spec.Overhead.Cpu().MilliValue()
	out.OverheadMemBytes = p.Spec.Overhead.Memory().Value()
	for _, t := range p.Spec.Tolerations {
		out.Tolerations = append(out.Tolerations, PodToleration{Key: t.Key, Operator: string(t.Operator), Value: t.Value, Effect: string(t.Effect)})
	}
	out.HardConstraints = hardConstraints(p.Spec)
	out.Zonal = slices.ContainsFunc(p.Spec.Volumes, func(v corev1.Volume) bool { return v.PersistentVolumeClaim != nil })
	return out
}

func podContainer(c corev1.Container) PodContainer {
	return PodContainer{Name: c.Name, CPUMilli: c.Resources.Requests.Cpu().MilliValue(), MemBytes: c.Resources.Requests.Memory().Value()}
}

// workloadOf resolves the owning workload. A ReplicaSet is named <deployment>-<pod-template-hash>,
// so the Deployment is exact (api-v2's pods never count as api's).
func workloadOf(p corev1.Pod, o metav1.OwnerReference) domain.WorkloadRef {
	ref := domain.WorkloadRef{Namespace: p.Namespace}
	switch o.Kind {
	case "ReplicaSet":
		hash := p.Labels["pod-template-hash"]
		name, ok := strings.CutSuffix(o.Name, "-"+hash)
		if hash == "" || !ok || name == "" {
			return domain.WorkloadRef{}
		}
		ref.Kind, ref.Name = domain.Deployment, name
	case "StatefulSet":
		ref.Kind, ref.Name = domain.StatefulSet, o.Name
	case "DaemonSet":
		ref.Kind, ref.Name = domain.DaemonSet, o.Name
	default:
		return domain.WorkloadRef{}
	}
	return ref
}

func hardConstraints(s corev1.PodSpec) bool {
	if a := s.Affinity; a != nil {
		if a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
			return true
		}
		if a.PodAffinity != nil && len(a.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 {
			return true
		}
		if a.PodAntiAffinity != nil && len(a.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 {
			return true
		}
	}
	return slices.ContainsFunc(s.TopologySpreadConstraints, func(c corev1.TopologySpreadConstraint) bool {
		return c.WhenUnsatisfiable == corev1.DoNotSchedule
	})
}
