package kube

import (
	"context"
	"fmt"

	"github.com/trikorai/trikor/internal/kubelist"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/trikorai/trikor/internal/domain"
)

// NodesForWorkloads returns, for each workload, the distinct priced nodes its pods currently
// run on (architecture §7). Workloads with no scheduled pods are omitted (caller falls back
// to the cluster-wide blend). allNodes, when the caller already listed them, saves a node list;
// nil lists them here.
func (i *Inventory) NodesForWorkloads(ctx context.Context, ws []domain.Workload, allNodes []Node) (map[domain.WorkloadRef][]Node, error) {
	if len(ws) == 0 {
		return map[domain.WorkloadRef][]Node{}, nil
	}
	if allNodes == nil {
		var err error
		if allNodes, err = i.ListNodes(ctx); err != nil {
			return nil, err
		}
	}
	byName := map[string]Node{}
	for _, n := range allNodes {
		byName[n.Name] = n
	}

	// One pod list per namespace touched by ws.
	needNS := map[string]bool{}
	for _, w := range ws {
		needNS[w.Ref.Namespace] = true
	}
	podsByNS := map[string][]corev1.Pod{}
	for ns := range needNS {
		all, err := kubelist.All(ctx, metav1.ListOptions{}, i.client.CoreV1().Pods(ns).List, func(l *corev1.PodList) []corev1.Pod { return l.Items })
		if err != nil {
			return nil, fmt.Errorf("list pods in %q: %w", ns, err)
		}
		podsByNS[ns] = all
	}

	out := map[domain.WorkloadRef][]Node{}
	for _, w := range ws {
		seen := map[string]bool{}
		var nodes []Node
		for _, p := range podsByNS[w.Ref.Namespace] {
			if !podOwnedBy(p, w) || p.Spec.NodeName == "" {
				continue
			}
			if seen[p.Spec.NodeName] {
				continue
			}
			seen[p.Spec.NodeName] = true
			if n, ok := byName[p.Spec.NodeName]; ok {
				nodes = append(nodes, n)
			}
		}
		if len(nodes) > 0 {
			out[w.Ref] = nodes
		}
	}
	return out, nil
}

// podOwnedBy reports whether p is controlled by w (ownerRef kind+name, or matching pod name prefix).
func podOwnedBy(p corev1.Pod, w domain.Workload) bool {
	for _, o := range p.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			switch w.Ref.Kind {
			case domain.Deployment:
				// Pod → ReplicaSet → Deployment; owner is usually the ReplicaSet.
				if o.Kind == "ReplicaSet" && len(o.Name) >= len(w.Ref.Name)+1 && o.Name[:len(w.Ref.Name)] == w.Ref.Name && o.Name[len(w.Ref.Name)] == '-' {
					return true
				}
			case domain.StatefulSet:
				if o.Kind == "StatefulSet" && o.Name == w.Ref.Name {
					return true
				}
			case domain.DaemonSet:
				if o.Kind == "DaemonSet" && o.Name == w.Ref.Name {
					return true
				}
			}
		}
	}
	return false
}
