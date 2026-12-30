package kube

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/trikorai/trikor/internal/kubelist"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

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
	// ScaleDownDisabled: annotated so the autoscaler never removes it.
	ScaleDownDisabled bool
}

// Annotations the autoscalers read (Cluster Autoscaler and Karpenter).
const (
	annSafeToEvict       = "cluster-autoscaler.kubernetes.io/safe-to-evict"
	annSafeLocalVolumes  = "cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes"
	annScaleDownDisabled = "cluster-autoscaler.kubernetes.io/scale-down-disabled"
	annDoNotDisrupt      = "karpenter.sh/do-not-disrupt"
)

// NodeTaint is a node taint.
type NodeTaint struct{ Key, Value, Effect string }

// PodToleration is a pod toleration.
type PodToleration struct{ Key, Operator, Value, Effect string }

// PodContainer is one long-running container's requests (app containers and native sidecars),
// as the scheduler counts them (during an in-place resize, the larger of spec and running).
type PodContainer struct {
	Name     string
	CPUMilli int64
	MemBytes int64
	Sidecar  bool // native sidecar; sidecars follow the app containers, in declaration order
}

// InitStep is a regular init container; it runs alongside the first SidecarsBefore sidecars.
type InitStep struct {
	CPUMilli, MemBytes int64
	SidecarsBefore     int
}

// SchedPod is a scheduled, unfinished pod.
type SchedPod struct {
	Namespace, Name, Node string
	Workload              domain.WorkloadRef // zero when not owned by a Deployment/StatefulSet/DaemonSet
	Controller            string             // controller owner kind; "" = bare pod
	Mirror                bool               // static pod
	Containers            []PodContainer
	InitSteps             []InitStep
	PodCPUMilli           int64 // pod-level requests (spec.resources); 0 = not set
	PodMemBytes           int64
	OverheadCPUMilli      int64
	OverheadMemBytes      int64
	NodeSelector          map[string]string
	Tolerations           []PodToleration
	HardConstraints       bool // required affinity/anti-affinity or DoNotSchedule spread
	Zonal                 bool // mounts a PersistentVolumeClaim
	Labels                map[string]string
	SafeToEvict           string   // the safe-to-evict annotation: "true", "false" or ""
	DoNotDisrupt          bool     // karpenter.sh/do-not-disrupt: "true"
	LocalStorage          bool     // an emptyDir or hostPath volume not listed as safe to evict
	PDBs                  []string // set by MatchBudgets: "namespace/name", sorted
}

// SchedulingSnapshot reads every node and every scheduled, unfinished pod (read-only).
func (i *Inventory) SchedulingSnapshot(ctx context.Context) ([]SchedNode, []SchedPod, error) {
	all, err := kubelist.All(ctx, metav1.ListOptions{}, i.client.CoreV1().Nodes().List, func(l *corev1.NodeList) []corev1.Node { return l.Items })
	if err != nil {
		return nil, nil, fmt.Errorf("list nodes: %w", err)
	}
	nodes := make([]SchedNode, 0, len(all))
	for _, n := range all {
		nodes = append(nodes, schedNodeOf(n))
	}
	slices.SortFunc(nodes, func(a, b SchedNode) int { return cmp.Compare(a.Name, b.Name) })

	opts := metav1.ListOptions{FieldSelector: "spec.nodeName!=,status.phase!=Succeeded,status.phase!=Failed"}
	scheduled, err := kubelist.All(ctx, opts, i.client.CoreV1().Pods("").List, func(l *corev1.PodList) []corev1.Pod { return l.Items })
	if err != nil {
		return nil, nil, fmt.Errorf("list pods in all namespaces: %w", err)
	}
	var pods []SchedPod
	for _, p := range scheduled {
		// The field selector already does this; the check keeps fakes and old servers honest.
		if p.Spec.NodeName == "" || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		pods = append(pods, schedPodOf(p))
	}
	return nodes, pods, nil
}

func schedNodeOf(n corev1.Node) SchedNode {
	base := nodeOf(n)
	out := SchedNode{
		Node:              base,
		AllocCPUMilli:     n.Status.Allocatable.Cpu().MilliValue(),
		AllocMemBytes:     n.Status.Allocatable.Memory().Value(),
		AllocPods:         n.Status.Allocatable.Pods().Value(),
		Zone:              n.Labels[corev1.LabelTopologyZone],
		Labels:            n.Labels,
		Unschedulable:     n.Spec.Unschedulable,
		ScaleDownDisabled: n.Annotations[annScaleDownDisabled] == "true" || n.Annotations[annDoNotDisrupt] == "true",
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
		Labels:       p.Labels,
		SafeToEvict:  p.Annotations[annSafeToEvict],
		DoNotDisrupt: p.Annotations[annDoNotDisrupt] == "true",
		LocalStorage: localStorage(p),
	}
	if o := metav1.GetControllerOf(&p); o != nil {
		out.Controller = o.Kind
		out.Workload = workloadOf(p, *o)
	}
	infeasible := slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodResizePending && c.Status == corev1.ConditionTrue && c.Reason == corev1.PodReasonInfeasible
	})
	for _, c := range p.Spec.Containers {
		out.Containers = append(out.Containers, podContainer(c, statusOf(p.Status.ContainerStatuses, c.Name), infeasible))
	}
	sidecars := 0
	for _, c := range p.Spec.InitContainers {
		pc := podContainer(c, statusOf(p.Status.InitContainerStatuses, c.Name), infeasible)
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			pc.Sidecar = true // native sidecar: starts here and runs alongside everything after it
			out.Containers = append(out.Containers, pc)
			sidecars++
			continue
		}
		out.InitSteps = append(out.InitSteps, InitStep{CPUMilli: pc.CPUMilli, MemBytes: pc.MemBytes, SidecarsBefore: sidecars})
	}
	if r := p.Spec.Resources; r != nil {
		out.PodCPUMilli, out.PodMemBytes = r.Requests.Cpu().MilliValue(), r.Requests.Memory().Value()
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

// localStorage: the pod mounts an emptyDir or hostPath volume that the
// safe-to-evict-local-volumes annotation does not list (Cluster Autoscaler's rule).
func localStorage(p corev1.Pod) bool {
	safe := map[string]bool{}
	for v := range strings.SplitSeq(p.Annotations[annSafeLocalVolumes], ",") {
		safe[strings.TrimSpace(v)] = true
	}
	return slices.ContainsFunc(p.Spec.Volumes, func(v corev1.Volume) bool {
		return (v.EmptyDir != nil || v.HostPath != nil) && !safe[v.Name]
	})
}

// ErrForbidden means the kubeconfig's identity may not list the resource.
var ErrForbidden = errors.New("forbidden")

// Budget is a PodDisruptionBudget: which pods it selects and how many may be disrupted now.
type Budget struct {
	Namespace, Name string
	Selector        labels.Selector // nil = selects no pod
	Allowed         int32           // status.disruptionsAllowed
}

// Key is "namespace/name".
func (b Budget) Key() string { return b.Namespace + "/" + b.Name }

// DisruptionBudgets lists every PodDisruptionBudget (read-only), sorted by namespace/name.
// No permission returns ErrForbidden, so the caller can say PDBs are unknown.
func (i *Inventory) DisruptionBudgets(ctx context.Context) ([]Budget, error) {
	all, err := kubelist.All(ctx, metav1.ListOptions{}, i.client.PolicyV1().PodDisruptionBudgets("").List,
		func(l *policyv1.PodDisruptionBudgetList) []policyv1.PodDisruptionBudget { return l.Items })
	if apierrors.IsForbidden(err) {
		return nil, fmt.Errorf("list poddisruptionbudgets: %w", ErrForbidden)
	}
	if err != nil {
		return nil, fmt.Errorf("list poddisruptionbudgets: %w", err)
	}
	out := make([]Budget, 0, len(all))
	for _, b := range all {
		bud := Budget{Namespace: b.Namespace, Name: b.Name, Allowed: b.Status.DisruptionsAllowed}
		if b.Spec.Selector != nil {
			sel, err := metav1.LabelSelectorAsSelector(b.Spec.Selector)
			if err != nil {
				return nil, fmt.Errorf("pdb %s selector: %w", bud.Key(), err)
			}
			bud.Selector = sel
		}
		out = append(out, bud)
	}
	slices.SortFunc(out, func(a, b Budget) int { return cmp.Compare(a.Key(), b.Key()) })
	return out, nil
}

// MatchBudgets sets each pod's PDBs: the budgets in its namespace whose selector matches it.
func MatchBudgets(pods []SchedPod, budgets []Budget) {
	for i := range pods {
		p := &pods[i]
		for _, b := range budgets {
			if b.Namespace == p.Namespace && b.Selector != nil && b.Selector.Matches(labels.Set(p.Labels)) {
				p.PDBs = append(p.PDBs, b.Key())
			}
		}
	}
}

func statusOf(st []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
	for i := range st {
		if st[i].Name == name {
			return &st[i]
		}
	}
	return nil
}

// podContainer is the scheduler's request for c: the spec, or during an in-place resize the
// larger of spec and what runs (only what runs when the resize is infeasible).
func podContainer(c corev1.Container, cs *corev1.ContainerStatus, infeasible bool) PodContainer {
	cpu, mem := c.Resources.Requests.Cpu().MilliValue(), c.Resources.Requests.Memory().Value()
	if cs != nil {
		var rc, rm int64
		if cs.Resources != nil {
			rc, rm = cs.Resources.Requests.Cpu().MilliValue(), cs.Resources.Requests.Memory().Value()
		}
		rc, rm = max(rc, cs.AllocatedResources.Cpu().MilliValue()), max(rm, cs.AllocatedResources.Memory().Value())
		running := rc > 0 || rm > 0
		switch {
		case infeasible && running:
			cpu, mem = rc, rm
		case running:
			cpu, mem = max(cpu, rc), max(mem, rm)
		}
	}
	return PodContainer{Name: c.Name, CPUMilli: cpu, MemBytes: mem}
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
