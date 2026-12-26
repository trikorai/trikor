package kube

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NamespaceLabels returns every namespace's labels, keyed by namespace name. Cost allocation
// falls back to them when a workload has no label of its own (e.g. team set per namespace).
func (i *Inventory) NamespaceLabels(ctx context.Context) (map[string]map[string]string, error) {
	list, err := i.client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	out := make(map[string]map[string]string, len(list.Items))
	for _, ns := range list.Items {
		labels := ns.Labels
		if labels == nil {
			labels = map[string]string{}
		}
		out[ns.Name] = labels
	}
	return out, nil
}
