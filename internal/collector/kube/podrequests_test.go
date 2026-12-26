package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/trikorai/trikor/internal/domain"
)

// A LimitRange injected requests at admission: the Deployment declares none, the pod has them.
func TestAttachPodRequests(t *testing.T) {
	ctrl := true
	pod := func(name, phase, cpu string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, OwnerReferences: []metav1.OwnerReference{
				{Kind: "ReplicaSet", Name: "checkout-abc", Controller: &ctrl},
			}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse("128Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
			}}}},
			Status: corev1.PodStatus{Phase: corev1.PodPhase(phase)},
		}
	}
	cs := fake.NewClientset(pod("checkout-abc-1", "Pending", "50m"), pod("checkout-abc-2", "Running", "100m"))
	ws := []domain.Workload{
		{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"}, Containers: []domain.Container{{Name: "api"}, {Name: "gone"}}},
		{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "idle"}, Containers: []domain.Container{{Name: "api"}}},
	}
	if err := NewInventory(cs, nil, "kind-gitsize").AttachPodRequests(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	want := domain.Resources{CPURequestMilli: 100, MemRequestBytes: 128 << 20, MemLimitBytes: 256 << 20}
	if got := ws[0].Containers[0].PodRequests; got != want {
		t.Errorf("running pod's admitted resources = %+v, want %+v (a Running pod is preferred)", got, want)
	}
	if got := ws[0].Containers[1].PodRequests; got != (domain.Resources{}) {
		t.Errorf("container not in the pod: %+v, want zero", got)
	}
	if got := ws[1].Containers[0].PodRequests; got != (domain.Resources{}) {
		t.Errorf("workload without pods: %+v, want zero", got)
	}
}
