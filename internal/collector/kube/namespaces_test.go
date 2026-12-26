package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestNamespaceLabels(t *testing.T) {
	cs := fake.NewClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop", Labels: map[string]string{"team": "payments"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "plain"}},
	)
	got, err := NewInventory(cs, dynClient(), "kind-gitsize").NamespaceLabels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got["shop"]["team"] != "payments" {
		t.Errorf("shop labels = %v", got["shop"])
	}
	if _, ok := got["plain"]; !ok || len(got["plain"]) != 0 {
		t.Errorf("namespace without labels must be present and empty: %v", got)
	}
}
