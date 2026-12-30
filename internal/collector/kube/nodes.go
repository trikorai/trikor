package kube

import (
	"context"
	"fmt"

	"github.com/trikorai/trikor/internal/kubelist"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Node is the pricing-relevant view of a cluster node.
type Node struct {
	Name         string
	InstanceType string // node.kubernetes.io/instance-type
	Region       string // topology.kubernetes.io/region
	Spot         bool
	CPUMilli     int64 // capacity
	MemBytes     int64 // capacity
}

var spotLabels = map[string]string{
	"cloud.google.com/gke-spot":        "true",
	"cloud.google.com/gke-preemptible": "true",
	"eks.amazonaws.com/capacityType":   "SPOT",
	"karpenter.sh/capacity-type":       "spot",
}

// ListNodes returns all nodes with instance type, region, spot flag, and capacity.
func (i *Inventory) ListNodes(ctx context.Context) ([]Node, error) {
	all, err := kubelist.All(ctx, metav1.ListOptions{}, i.client.CoreV1().Nodes().List, func(l *corev1.NodeList) []corev1.Node { return l.Items })
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	out := make([]Node, 0, len(all))
	for _, n := range all {
		out = append(out, nodeOf(n))
	}
	return out, nil
}

// nodeOf is the pricing view of one node.
func nodeOf(n corev1.Node) Node {
	spot := false
	for k, v := range spotLabels {
		if n.Labels[k] == v {
			spot = true
		}
	}
	return Node{
		Name:         n.Name,
		InstanceType: n.Labels[corev1.LabelInstanceTypeStable],
		Region:       n.Labels[corev1.LabelTopologyRegion],
		Spot:         spot,
		CPUMilli:     n.Status.Capacity.Cpu().MilliValue(),
		MemBytes:     n.Status.Capacity.Memory().Value(),
	}
}
