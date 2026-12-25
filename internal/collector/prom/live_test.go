//go:build lab

// Live check of every PromQL query against the lab Prometheus (kind-gitsize + kube-prometheus-stack
// + Online Boutique). Only runs with `-tags lab`, never in `make test`:
//
//	kubectl --kubeconfig ~/.kube/gitsize-kind.yaml --context kind-gitsize -n monitoring \
//	  port-forward svc/kps-kube-prometheus-stack-prometheus 9090:9090
//	go test -tags lab -run TestLiveQueries -v ./internal/collector/prom/
//
// GITSIZE_LAB_PROMETHEUS overrides the URL; GITSIZE_LAB_WINDOW the window (default 1h).
package prom

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitsize/gitsize/internal/config"
	"github.com/gitsize/gitsize/internal/domain"
)

// labContainers are the Online Boutique workloads in the lab (namespace boutique).
var labContainers = []struct{ name, container string }{
	{"adservice", "server"}, {"cartservice", "server"}, {"checkoutservice", "server"},
	{"currencyservice", "server"}, {"emailservice", "server"}, {"frontend", "server"},
	{"loadgenerator", "main"}, {"paymentservice", "server"}, {"productcatalogservice", "server"},
	{"recommendationservice", "server"}, {"redis-cart", "redis"}, {"shippingservice", "server"},
}

func TestLiveQueries(t *testing.T) {
	url := os.Getenv("GITSIZE_LAB_PROMETHEUS")
	if url == "" {
		url = "http://localhost:9090"
	}
	window := time.Hour
	if v := os.Getenv("GITSIZE_LAB_WINDOW"); v != "" {
		d, err := config.ParseDuration(v)
		if err != nil {
			t.Fatal(err)
		}
		window = d
	}
	ctx := context.Background()
	c := NewClient(url, nil)
	if _, err := c.Query(ctx, "up", time.Now()); err != nil {
		t.Skipf("lab Prometheus not reachable at %s: %v", url, err)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\nwindow %s, %s\n%-22s", window, url, "workload")
	qs := Queries(domain.WorkloadRef{}, "x", window)
	for _, q := range qs {
		fmt.Fprintf(&b, " %12s", q.Name)
	}
	b.WriteString("\n")
	src := NewSource(c, nil)
	for _, lc := range labContainers {
		ref := domain.WorkloadRef{Cluster: "kind-gitsize", Namespace: "boutique", Kind: domain.Deployment, Name: lc.name}
		fmt.Fprintf(&b, "%-22s", lc.name)
		for _, q := range append(Queries(ref, lc.container, window), GPUQueries(ref, lc.container, window)...) {
			samples, err := c.Query(ctx, q.PromQL, time.Now())
			switch {
			case err != nil:
				t.Errorf("%s %s: query failed: %v\n%s", lc.name, q.Name, err, q.PromQL)
				fmt.Fprintf(&b, " %12s", "ERROR")
			case len(samples) > 1:
				t.Errorf("%s %s: %d series, want one aggregated value\n%s", lc.name, q.Name, len(samples), q.PromQL)
			case len(samples) == 0:
				if !strings.HasPrefix(q.Name, "gpu") {
					fmt.Fprintf(&b, " %12s", "-")
				}
			default:
				if !strings.HasPrefix(q.Name, "gpu") {
					fmt.Fprintf(&b, " %12.4g", samples[0].Value)
				}
			}
		}
		b.WriteString("\n")
		if _, err := src.Usage(ctx, ref, lc.container, window); err != nil {
			t.Errorf("%s: Usage: %v", lc.name, err)
		}
	}
	t.Log(b.String())
}
