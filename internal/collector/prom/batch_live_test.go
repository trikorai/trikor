//go:build lab

package prom

import (
	"context"
	"os"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/trikorai/trikor/internal/domain"
)

// TestLiveBatchEqualsPerContainer: on the lab Prometheus, NamespaceUsage and Usage give the same
// stats for every container of every workload in the lab's namespaces, at one instant.
//
//	go test -tags lab -run TestLiveBatchEqualsPerContainer -v ./internal/collector/prom/
func TestLiveBatchEqualsPerContainer(t *testing.T) {
	url := os.Getenv("TRIKOR_LAB_PROMETHEUS")
	if url == "" {
		url = "http://localhost:9090"
	}
	kc := os.Getenv("TRIKOR_KUBECONFIG")
	if kc == "" {
		kc = os.Getenv("HOME") + "/.kube/gitsize-kind.yaml"
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kc}, &clientcmd.ConfigOverrides{CurrentContext: "kind-gitsize"}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	cs := kubernetes.NewForConfigOrDie(cfg)
	at := time.Now()
	now := func() time.Time { return at }
	q := NewClient(url, nil)
	compared := 0
	for _, ns := range []string{"boutique", "monitoring", "podinfo", "fluxpodinfo", "besteffort", "kube-system", "argocd", "flux-system"} {
		var ws []domain.Workload
		deps, err := cs.AppsV1().Deployments(ns).List(context.Background(), metavOpts())
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range deps.Items {
			w := domain.Workload{Ref: domain.WorkloadRef{Namespace: ns, Kind: domain.Deployment, Name: d.Name}}
			for _, c := range d.Spec.Template.Spec.Containers {
				w.Containers = append(w.Containers, domain.Container{Name: c.Name})
			}
			ws = append(ws, w)
		}
		dss, _ := cs.AppsV1().DaemonSets(ns).List(context.Background(), metavOpts())
		for _, d := range dss.Items {
			w := domain.Workload{Ref: domain.WorkloadRef{Namespace: ns, Kind: domain.DaemonSet, Name: d.Name}}
			for _, c := range d.Spec.Template.Spec.Containers {
				w.Containers = append(w.Containers, domain.Container{Name: c.Name})
			}
			ws = append(ws, w)
		}
		sts, _ := cs.AppsV1().StatefulSets(ns).List(context.Background(), metavOpts())
		for _, d := range sts.Items {
			w := domain.Workload{Ref: domain.WorkloadRef{Namespace: ns, Kind: domain.StatefulSet, Name: d.Name}}
			for _, c := range d.Spec.Template.Spec.Containers {
				w.Containers = append(w.Containers, domain.Container{Name: c.Name})
			}
			ws = append(ws, w)
		}
		// A name collision, as found for F-04: a Deployment kps-prometheus-node would match the
		// node-exporter DaemonSet's pods by name.
		if ns == "monitoring" {
			ws = append(ws, domain.Workload{Ref: domain.WorkloadRef{Namespace: ns, Kind: domain.Deployment, Name: "kps-prometheus-node"}, Containers: []domain.Container{{Name: "node-exporter"}}})
		}
		batch, err := NewSource(q, now).WithQueryConcurrency(4).NamespaceUsage(context.Background(), ns, ws, time.Hour)
		if err != nil {
			t.Fatalf("%s: %v", ns, err)
		}
		for _, w := range ws {
			for _, c := range w.Containers {
				one, err := NewSource(q, now).WithQueryConcurrency(4).Usage(context.Background(), w.Ref, c.Name, time.Hour)
				if err != nil {
					t.Fatalf("%s/%s: %v", w.Ref, c.Name, err)
				}
				if got := batch[Key{w.Ref, c.Name}]; !sameUsage(got, one) {
					t.Errorf("%s/%s:\n  batch %+v\n  one   %+v", w.Ref, c.Name, got, one)
				}
				compared++
			}
		}
	}
	t.Logf("compared %d containers", compared)
}

func sameUsage(a, b domain.UsageStats) bool {
	if (a.GPU == nil) != (b.GPU == nil) {
		return false
	}
	a.GPU, b.GPU = nil, nil
	return a == b
}

func metavOpts() metav1.ListOptions { return metav1.ListOptions{} }
