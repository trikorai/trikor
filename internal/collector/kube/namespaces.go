package kube

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"github.com/trikorai/trikor/internal/kubelist"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NamespaceLabels returns every namespace's labels, keyed by namespace name. Cost allocation
// falls back to them when a workload has no label of its own (e.g. team set per namespace).
func (i *Inventory) NamespaceLabels(ctx context.Context) (map[string]map[string]string, error) {
	all, err := kubelist.All(ctx, metav1.ListOptions{}, i.client.CoreV1().Namespaces().List, func(l *corev1.NamespaceList) []corev1.Namespace { return l.Items })
	if err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	out := make(map[string]map[string]string, len(all))
	for _, ns := range all {
		labels := ns.Labels
		if labels == nil {
			labels = map[string]string{}
		}
		out[ns.Name] = labels
	}
	return out, nil
}
