package kube

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/trikorai/trikor/internal/kubelist"
)

// pagingNodes serves n nodes, 2 per page, recording each request's Limit and Continue. With
// expireAt > 0, the continue token for that offset answers 410 Gone once.
func pagingNodes(n, expireAt int) (*fake.Clientset, *[]metav1.ListOptions) {
	cs := fake.NewClientset()
	var seen []metav1.ListOptions
	expired := false
	cs.PrependReactor("list", "nodes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		opts := a.(k8stesting.ListActionImpl).ListOptions
		seen = append(seen, opts)
		from, _ := strconv.Atoi(opts.Continue)
		if expireAt > 0 && from == expireAt && !expired {
			expired = true
			return true, nil, apierrors.NewResourceExpired("continue token expired")
		}
		l := &corev1.NodeList{}
		for i := from; i < min(from+2, n); i++ {
			l.Items = append(l.Items, *schedNode(fmt.Sprintf("n%d", i), nil))
		}
		if from+2 < n {
			l.Continue = strconv.Itoa(from + 2)
		}
		return true, l, nil
	})
	return cs, &seen
}

func TestListsArePaged(t *testing.T) {
	cs, seen := pagingNodes(5, 0)
	nodes, err := NewInventory(cs, nil, "kind-gitsize").ListNodes(context.Background())
	if err != nil || len(nodes) != 5 {
		t.Fatalf("nodes = %d, %v; want all 5 across pages", len(nodes), err)
	}
	if len(*seen) != 3 {
		t.Errorf("requests = %d, want 3 pages", len(*seen))
	}
	for _, o := range *seen {
		if o.Limit != kubelist.Page {
			t.Errorf("Limit = %d, want %d", o.Limit, kubelist.Page)
		}
	}
}

// A continue token that expires mid-list restarts the list once, without duplicates.
func TestPagedRestartsOnExpiredToken(t *testing.T) {
	cs, seen := pagingNodes(5, 2)
	nodes, err := NewInventory(cs, nil, "kind-gitsize").ListNodes(context.Background())
	if err != nil || len(nodes) != 5 {
		t.Fatalf("nodes = %d, %v; want 5 after one restart", len(nodes), err)
	}
	if len(*seen) != 5 { // page 1, expired, then 3 pages
		t.Errorf("requests = %d, want 5", len(*seen))
	}
}
