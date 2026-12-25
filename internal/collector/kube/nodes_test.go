package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func node(name string, labels map[string]string, cpu, mem string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem),
		}},
	}
}

func TestListNodes(t *testing.T) {
	cs := fake.NewClientset(
		node("a", map[string]string{"node.kubernetes.io/instance-type": "e2-standard-4", "topology.kubernetes.io/region": "us-central1"}, "4", "16Gi"),
		node("b", map[string]string{"cloud.google.com/gke-spot": "true"}, "2", "8Gi"),
		node("c", map[string]string{"karpenter.sh/capacity-type": "on-demand"}, "8", "32Gi"),
	)
	nodes, err := NewInventory(cs, nil, "kind-gitsize").ListNodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Node{
		"a": {Name: "a", InstanceType: "e2-standard-4", Region: "us-central1", CPUMilli: 4000, MemBytes: 16 << 30},
		"b": {Name: "b", Spot: true, CPUMilli: 2000, MemBytes: 8 << 30},
		"c": {Name: "c", CPUMilli: 8000, MemBytes: 32 << 30},
	}
	if len(nodes) != len(want) {
		t.Fatalf("got %d nodes", len(nodes))
	}
	for _, n := range nodes {
		if n != want[n.Name] {
			t.Errorf("node %s = %+v, want %+v", n.Name, n, want[n.Name])
		}
	}
}
