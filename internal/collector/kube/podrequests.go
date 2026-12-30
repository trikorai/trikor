package kube

import (
	"context"
	"fmt"

	"github.com/trikorai/trikor/internal/kubelist"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/trikorai/trikor/internal/domain"
)

// AttachPodRequests fills each container's PodRequests with the resources a pod of the workload
// was admitted with (LimitRange defaults applied), preferring a Running pod. One pod list per
// namespace; only called when policy.missingRequests is propose.
func (i *Inventory) AttachPodRequests(ctx context.Context, ws []domain.Workload) error {
	pods := map[string][]corev1.Pod{}
	for _, w := range ws {
		ns := w.Ref.Namespace
		if _, ok := pods[ns]; ok {
			continue
		}
		all, err := kubelist.All(ctx, metav1.ListOptions{}, i.client.CoreV1().Pods(ns).List, func(l *corev1.PodList) []corev1.Pod { return l.Items })
		if err != nil {
			return fmt.Errorf("list pods in %q: %w", ns, err)
		}
		pods[ns] = all
	}
	for wi := range ws {
		p := pickPod(pods[ws[wi].Ref.Namespace], ws[wi])
		if p == nil {
			continue
		}
		for ci := range ws[wi].Containers {
			for _, c := range p.Spec.Containers {
				if c.Name == ws[wi].Containers[ci].Name {
					ws[wi].Containers[ci].PodRequests = resources(c.Resources)
				}
			}
		}
	}
	return nil
}

// pickPod returns a Running pod of w, else any pod of w, else nil.
func pickPod(pods []corev1.Pod, w domain.Workload) *corev1.Pod {
	var fallback *corev1.Pod
	for i := range pods {
		if !podOwnedBy(pods[i], w) {
			continue
		}
		if pods[i].Status.Phase == corev1.PodRunning {
			return &pods[i]
		}
		if fallback == nil {
			fallback = &pods[i]
		}
	}
	return fallback
}
