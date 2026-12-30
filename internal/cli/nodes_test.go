package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/labels"

	"github.com/trikorai/trikor/internal/collector/kube"
	"github.com/trikorai/trikor/internal/domain"
)

// twoNodeCluster: checkout's 3 pods (1000m, 2Gi) on n1 (2) and n2 (1). After the recommended
// 500m, n2 (25% used) empties onto n1.
func twoNodeCluster() ([]kube.SchedNode, []kube.SchedPod, error) {
	n := func(name string) kube.SchedNode {
		return kube.SchedNode{Node: kube.Node{Name: name, InstanceType: "m5.large", CPUMilli: 2000, MemBytes: 8 << 30},
			AllocCPUMilli: 2000, AllocMemBytes: 8 << 30, AllocPods: 110,
			Labels: map[string]string{"eks.amazonaws.com/nodegroup": "ng-1"}}
	}
	p := func(name, node string) kube.SchedPod {
		return kube.SchedPod{Namespace: "shop", Name: name, Node: node, Controller: "ReplicaSet",
			Workload:   domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
			Containers: []kube.PodContainer{{Name: "api", CPUMilli: 1000, MemBytes: 2 << 30}}}
	}
	return []kube.SchedNode{n("n1"), n("n2")}, []kube.SchedPod{p("checkout-1", "n1"), p("checkout-2", "n1"), p("checkout-3", "n2")}, nil
}

func TestRecommendNodes(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	t.Cleanup(func() { stubSched = nil })
	base := []string{"recommend", "--context", "kind-gitsize", "--prometheus", "http://p"}

	stubSched = twoNodeCluster
	out, err := run(t, base...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "nodes: 1 could be freed (estimate; pool ng-1: n2, unpriced; the autoscaler decides)") {
		t.Errorf("table must name the freed node:\n%s", out)
	}

	out, err = run(t, append(base, "-o", "json-v1")...)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Savings struct {
			R struct {
				Available  bool   `json:"available"`
				Kind       string `json:"kind"`
				NodesFreed int    `json:"nodes_freed"`
				Pools      []struct {
					Pool       string   `json:"pool"`
					FreedNodes []string `json:"freed_nodes"`
				} `json:"pools"`
				Assumptions []string `json:"assumptions"`
			} `json:"reclaimable_infrastructure"`
		} `json:"savings"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	r := doc.Savings.R
	if !r.Available || r.Kind != "estimate" || r.NodesFreed != 1 || len(r.Pools) != 1 || r.Pools[0].FreedNodes[0] != "n2" || len(r.Assumptions) < 3 {
		t.Errorf("json-v1 reclaimable = %+v", r)
	}

	// Fails safe: no permission to list pods → unavailable with the reason, the command still works.
	stubSched = func() ([]kube.SchedNode, []kube.SchedPod, error) {
		return nil, nil, errors.New(`pods is forbidden: User "x" cannot list resource "pods" at the cluster scope`)
	}
	out, err = run(t, base...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "nodes: estimate unavailable (") || !strings.Contains(out, "forbidden") || !strings.Contains(out, "1000m → 500m") {
		t.Errorf("unavailable must be one line, recommendations unchanged:\n%s", out)
	}

	// consolidation.enabled: false → no snapshot read, no line.
	stubSched = func() ([]kube.SchedNode, []kube.SchedPod, error) {
		t.Error("snapshot read while disabled")
		return twoNodeCluster()
	}
	writeFile(t, ".trikor.yaml", "consolidation:\n  enabled: false\n")
	out, err = run(t, base...)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "nodes:") {
		t.Errorf("disabled: no nodes line:\n%s", out)
	}
}

// A node already freeable today is reported as such and never credited to the changes.
func TestNodesLineAlreadyFreeable(t *testing.T) {
	var b strings.Builder
	c := &domain.Consolidation{Available: true, Pools: []domain.PoolConsolidation{{Pool: "p", Nodes: 3, FreeableBefore: 1, FreeableAfter: 1}}}
	if err := writeNodesLine(&b, c); err != nil {
		t.Fatal(err)
	}
	if want := "nodes: none freed by these changes (estimate; 1 already freeable today, not credited to them)\n"; b.String() != want {
		t.Errorf("got %q, want %q", b.String(), want)
	}
}

// PodDisruptionBudgets feed the estimate: a PDB allowing no disruption keeps n2; a PDB list
// trikor may not read is said, and the estimate goes on without it.
func TestRecommendNodesDisruptionBudgets(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	t.Cleanup(func() { stubSched, stubBudgets = nil, nil })
	base := []string{"recommend", "--context", "kind-gitsize", "--prometheus", "http://p", "-o", "json-v1"}
	stubSched = func() ([]kube.SchedNode, []kube.SchedPod, error) {
		n, p, err := twoNodeCluster()
		for i := range p {
			p[i].Labels = map[string]string{"app": "checkout"}
		}
		return n, p, err
	}
	sel, err := labels.Parse("app=checkout")
	if err != nil {
		t.Fatal(err)
	}
	stubBudgets = func() ([]kube.Budget, error) {
		return []kube.Budget{{Namespace: "shop", Name: "checkout", Selector: sel, Allowed: 0}}, nil
	}
	freed, assumptions := nodeEstimate(t, base)
	if freed != 0 || !strings.Contains(assumptions, "PodDisruptionBudget allows fewer disruptions") {
		t.Errorf("a PDB allowing 0 must keep n2, and say so: freed %d\n%s", freed, assumptions)
	}

	stubBudgets = func() ([]kube.Budget, error) {
		return nil, fmt.Errorf("list poddisruptionbudgets: %w", kube.ErrForbidden)
	}
	freed, assumptions = nodeEstimate(t, base)
	if freed != 1 || !strings.Contains(assumptions, "PodDisruptionBudgets could not be read") {
		t.Errorf("forbidden PDBs: estimate goes on and says so: freed %d\n%s", freed, assumptions)
	}
}

// nodeEstimate runs args (-o json-v1) and returns nodes freed and the joined assumptions.
func nodeEstimate(t *testing.T, args []string) (int, string) {
	t.Helper()
	out, err := run(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Savings struct {
			R struct {
				NodesFreed  int      `json:"nodes_freed"`
				Assumptions []string `json:"assumptions"`
			} `json:"reclaimable_infrastructure"`
		} `json:"savings"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return doc.Savings.R.NodesFreed, strings.Join(doc.Savings.R.Assumptions, "\n")
}

// With the node estimate on, nodes are listed once: pricing reuses the snapshot's. If the
// snapshot fails, pricing lists them itself (the estimate is unavailable, the command works).
func TestNodesListedOnce(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	t.Cleanup(func() { stubSched = nil })
	args := []string{"recommend", "--context", "kind-gitsize", "--prometheus", "http://p"}
	stubSched = twoNodeCluster
	listNodesCalls = 0
	if _, err := run(t, args...); err != nil {
		t.Fatal(err)
	}
	if listNodesCalls != 0 {
		t.Errorf("ListNodes called %d times, want 0 (snapshot nodes reused)", listNodesCalls)
	}
	stubSched = func() ([]kube.SchedNode, []kube.SchedPod, error) { return nil, nil, errors.New("pods is forbidden") }
	listNodesCalls = 0
	if out, err := run(t, args...); err != nil || listNodesCalls != 1 || !strings.Contains(out, "estimate unavailable") {
		t.Errorf("snapshot failed: ListNodes %d (want 1), %v\n%s", listNodesCalls, err, out)
	}
}
