package kube

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/trikorai/trikor/internal/domain"
)

func TestNodesForWorkloads(t *testing.T) {
	ctrl := true
	cs := fake.NewClientset(
		node("n1", map[string]string{
			"node.kubernetes.io/instance-type": "e2-standard-4",
			"topology.kubernetes.io/region":    "us-central1",
		}, "4", "16Gi"),
		node("n2", map[string]string{
			"node.kubernetes.io/instance-type": "e2-standard-2",
			"cloud.google.com/gke-spot":        "true",
		}, "2", "8Gi"),
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "checkout"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "checkout-abc-1", OwnerReferences: []metav1.OwnerReference{
			{Kind: "ReplicaSet", Name: "checkout-abc", Controller: &ctrl},
		}}, Spec: corev1.PodSpec{NodeName: "n1"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "checkout-abc-2", OwnerReferences: []metav1.OwnerReference{
			{Kind: "ReplicaSet", Name: "checkout-abc", Controller: &ctrl},
		}}, Spec: corev1.PodSpec{NodeName: "n2"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "other-xyz-1", OwnerReferences: []metav1.OwnerReference{
			{Kind: "ReplicaSet", Name: "other-xyz", Controller: &ctrl},
		}}, Spec: corev1.PodSpec{NodeName: "n1"}},
	)
	inv := NewInventory(cs, nil, "kind-gitsize")
	w := domain.Workload{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"}}
	got, err := inv.NodesForWorkloads(context.Background(), []domain.Workload{w})
	if err != nil {
		t.Fatal(err)
	}
	nodes := got[w.Ref]
	if len(nodes) != 2 {
		t.Fatalf("nodes = %+v", nodes)
	}
	names := map[string]bool{}
	spot := false
	for _, n := range nodes {
		names[n.Name] = true
		spot = spot || n.Spot
	}
	if !names["n1"] || !names["n2"] || !spot {
		t.Fatalf("names=%v spot=%v", names, spot)
	}
}
