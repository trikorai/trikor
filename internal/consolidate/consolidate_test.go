package consolidate

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

const gi = int64(1) << 30

func node(name, pool string, cpu, memGi int64) Node {
	return Node{Name: name, Pool: pool, CPUMilli: cpu, MemBytes: memGi * gi, Pods: 110, MonthlyUSD: 70, Priced: true}
}

// pod is one Deployment pod with a single container "app".
func pod(ns, deploy, name, onNode string, cpu, memGi int64) Pod {
	return Pod{
		Namespace: ns, Name: name, Node: onNode, Controller: "ReplicaSet",
		Workload:   domain.WorkloadRef{Namespace: ns, Kind: domain.Deployment, Name: deploy},
		Containers: []Container{{Name: "app", CPUMilli: cpu, MemBytes: memGi * gi}},
	}
}

// rec lowers deploy's "app" container to cpu/memGi.
func rec(ns, deploy string, cpu, memGi int64) domain.Recommendation {
	return domain.Recommendation{
		Workload: domain.WorkloadRef{Cluster: "c", Namespace: ns, Kind: domain.Deployment, Name: deploy},
		Containers: []domain.ContainerRec{{Container: "app", Proposed: domain.Resources{
			CPURequestMilli: cpu, MemRequestBytes: memGi * gi}}},
	}
}

// Two 4-core / 16 GiB nodes. a is 60% used; b is 60% used by api (2 pods). Halving api leaves
// b at 30%, and its pods (600m each) fit on a.
func twoNodes() ([]Node, []Pod) {
	return []Node{node("a", "pool-1", 4000, 16), node("b", "pool-1", 4000, 16)},
		[]Pod{
			pod("shop", "db", "db-0", "a", 2400, 4),
			pod("shop", "api", "api-1", "b", 1200, 2),
			pod("shop", "api", "api-2", "b", 1200, 2),
		}
}

// memHeavy gives api 5 GiB per pod: b is 62.5% used by memory.
func memHeavy(n []Node, p []Pod) ([]Node, []Pod) {
	p[1].Containers[0].MemBytes, p[2].Containers[0].MemBytes = 5*gi, 5*gi
	return n, p
}

func TestSimulate(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(n []Node, p []Pod) ([]Node, []Pod)
		recs       []domain.Recommendation
		threshold  float64
		before     int
		after      int
		freed      []string
		usd        float64
		assumption string // in Assumptions
	}{
		{name: "halving api frees b", recs: []domain.Recommendation{rec("shop", "api", 600, 1)}, before: 0, after: 1, freed: []string{"b"}, usd: 70},
		{name: "no change: nothing freed", before: 0, after: 0},
		{
			name: "already freeable today: not credited",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				return n, append(p[:1:1], pod("shop", "api", "api-1", "b", 500, 1))
			},
			recs:   []domain.Recommendation{rec("shop", "api", 250, 1)},
			before: 1, after: 1,
		},
		{
			name: "a skipped recommendation changes nothing",
			recs: []domain.Recommendation{func() domain.Recommendation { r := rec("shop", "api", 600, 1); r.Skipped = true; return r }()},
		},
		{
			name: "another workload's recommendation does not touch api",
			recs: []domain.Recommendation{rec("other", "api", 600, 1), rec("shop", "web", 1, 1)},
		},
		{
			name: "a container the recommendation does not name keeps its request",
			recs: []domain.Recommendation{func() domain.Recommendation {
				r := rec("shop", "api", 600, 1)
				r.Containers[0].Container = "sidecar"
				return r
			}()},
		},
		{
			name: "raising requests uses up slack: fewer freeable, nothing credited",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				return n, append(p[:1:1], pod("shop", "api", "api-1", "b", 500, 1))
			},
			recs:   []domain.Recommendation{rec("shop", "api", 2500, 1)},
			before: 1, after: 0,
		},
		{
			name: "DaemonSet pods neither block nor move",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				ds := pod("kube-system", "", "proxy-b", "b", 100, 0)
				ds.Controller, ds.Workload = "DaemonSet", domain.WorkloadRef{}
				return n, append(p, ds)
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)}, after: 1, freed: []string{"b"}, usd: 70,
		},
		{
			name: "a bare pod (no controller) blocks its node",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				bare := pod("shop", "", "debug", "b", 10, 0)
				bare.Controller, bare.Workload = "", domain.WorkloadRef{}
				return n, append(p, bare)
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)}, assumption: "without a controller",
		},
		{
			name: "a static (mirror) pod blocks its node",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				m := pod("kube-system", "", "etcd-b", "b", 10, 0)
				m.Controller, m.Mirror, m.Workload = "Node", true, domain.WorkloadRef{}
				return n, append(p, m)
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)}, assumption: "static pods",
		},
		{
			name: "required affinity / spread: node not considered (fails closed)",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].HardConstraints = true
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)}, assumption: "required affinity",
		},
		{
			name: "nodeSelector the target does not match: cannot move",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].NodeSelector = map[string]string{"disk": "ssd"}
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)},
		},
		{
			name: "nodeSelector the target matches: moves",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				n[0].Labels = map[string]string{"disk": "ssd"}
				p[1].NodeSelector = map[string]string{"disk": "ssd"}
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)}, after: 1, freed: []string{"b"}, usd: 70,
		},
		{
			name: "untolerated NoSchedule taint on the target: cannot move",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				n[0].Taints = []Taint{{Key: "gpu", Value: "true", Effect: "NoSchedule"}}
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)},
		},
		{
			name: "tolerated taint, and PreferNoSchedule is ignored",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				n[0].Taints = []Taint{{Key: "gpu", Value: "true", Effect: "NoSchedule"}, {Key: "soft", Effect: "PreferNoSchedule"}}
				for i := 1; i <= 2; i++ {
					p[i].Tolerations = []Toleration{{Key: "gpu", Operator: "Exists"}}
				}
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)}, after: 1, freed: []string{"b"}, usd: 70,
		},
		{
			name: "target pod limit reached: cannot move",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				n[0].Pods = 2
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)},
		},
		{
			name: "pods do not move across pools",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				n[0].Pool = "pool-2"
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)},
		},
		{
			name: "a pod with volumes stays in its zone",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				n[0].Zone, n[1].Zone = "z1", "z2"
				p[1].Zonal = true
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)},
		},
		{
			name: "a cordoned target is not used",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				n[0].Unschedulable = true
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)},
		},
		{
			// api is memory-heavy: after the CPU cut, b is still 62.5% used by memory.
			name:   "above the utilization threshold: not a candidate",
			mutate: memHeavy,
			recs:   []domain.Recommendation{rec("shop", "api", 600, 5)},
		},
		{
			// a (60%) is now less used than b (62.5% memory), so a is emptied: db moves to b.
			name:   "threshold 1.0 (Karpenter-style consolidation): candidate",
			mutate: memHeavy, threshold: 1,
			recs: []domain.Recommendation{rec("shop", "api", 600, 5)}, before: 0, after: 1, freed: []string{"a"}, usd: 70,
		},
		{
			name: "an init container larger than the app sets the pod's request",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].InitCPUMilli = 1700 // api-1 counts 1700m, so b stays above the threshold
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)},
		},
		{
			name: "unpriced node: freed but no dollar figure",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				n[1].Priced = false
				return n, p
			},
			recs: []domain.Recommendation{rec("shop", "api", 600, 1)}, after: 1, freed: []string{"b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, p := twoNodes()
			if tt.mutate != nil {
				n, p = tt.mutate(n, p)
			}
			got := Simulate(n, p, tt.recs, Options{UtilizationThreshold: tt.threshold})
			if !got.Available || len(got.Pools) == 0 {
				t.Fatalf("want available with pools, got %+v", got)
			}
			var before, after int
			var freed []string
			var usd float64
			for _, pc := range got.Pools {
				before += pc.FreeableBefore
				after += pc.FreeableAfter
				freed = append(freed, pc.FreedNodes...)
				usd += pc.MonthlyNodeUSD
			}
			if before != tt.before || after != tt.after || !slices.Equal(freed, tt.freed) || usd != tt.usd {
				t.Errorf("before %d after %d freed %v $%.2f; want %d %d %v $%.2f\n%+v", before, after, freed, usd, tt.before, tt.after, tt.freed, tt.usd, got)
			}
			if tt.assumption != "" && !strings.Contains(strings.Join(got.Assumptions, "\n"), tt.assumption) {
				t.Errorf("assumptions missing %q:\n%s", tt.assumption, strings.Join(got.Assumptions, "\n"))
			}
			if len(got.Assumptions) < 3 {
				t.Errorf("the fixed assumptions must always be listed: %v", got.Assumptions)
			}
		})
	}
}

func TestSimulateUnavailable(t *testing.T) {
	got := Simulate(nil, nil, nil, Options{})
	if got.Available || got.Reason == "" {
		t.Fatalf("no nodes must be unavailable with a reason, got %+v", got)
	}
}

// The same cluster in any input order gives the same answer.
func TestSimulateIsDeterministic(t *testing.T) {
	var nodes []Node
	var pods []Pod
	for i := range 12 {
		nn := string(rune('a' + i))
		nodes = append(nodes, node("n-"+nn, "pool-"+string(rune('1'+i%2)), 4000, 16))
		for j := range 3 {
			pods = append(pods, pod("ns", "w"+nn, "p-"+nn+string(rune('0'+j)), "n-"+nn, int64(300+100*j+50*i), 1))
		}
	}
	recs := []domain.Recommendation{rec("ns", "wa", 100, 1), rec("ns", "wd", 100, 1), rec("ns", "wg", 100, 1)}
	want := Simulate(nodes, pods, recs, Options{})
	r := rand.New(rand.NewPCG(1, 2))
	for range 20 {
		r.Shuffle(len(nodes), func(i, j int) { nodes[i], nodes[j] = nodes[j], nodes[i] })
		r.Shuffle(len(pods), func(i, j int) { pods[i], pods[j] = pods[j], pods[i] })
		got := Simulate(nodes, pods, recs, Options{})
		if !equal(got, want) {
			t.Fatalf("order changed the result:\n%+v\nwant\n%+v", got, want)
		}
	}
}

func equal(a, b domain.Consolidation) bool {
	if a.Available != b.Available || a.Reason != b.Reason || !slices.Equal(a.Assumptions, b.Assumptions) || len(a.Pools) != len(b.Pools) {
		return false
	}
	for i := range a.Pools {
		x, y := a.Pools[i], b.Pools[i]
		if x.Pool != y.Pool || x.Nodes != y.Nodes || x.FreeableBefore != y.FreeableBefore || x.FreeableAfter != y.FreeableAfter ||
			!slices.Equal(x.FreedNodes, y.FreedNodes) || x.MonthlyNodeUSD != y.MonthlyNodeUSD || x.Priced != y.Priced {
			return false
		}
	}
	return true
}

func TestPoolOf(t *testing.T) {
	tests := []struct {
		labels map[string]string
		want   string
	}{
		{map[string]string{"karpenter.sh/nodepool": "general", "node.kubernetes.io/instance-type": "m5.large"}, "general"},
		{map[string]string{"cloud.google.com/gke-nodepool": "default-pool"}, "default-pool"},
		{map[string]string{"eks.amazonaws.com/nodegroup": "ng-1"}, "ng-1"},
		{map[string]string{"kubernetes.azure.com/agentpool": "nodepool1"}, "nodepool1"},
		{map[string]string{"node.kubernetes.io/instance-type": "e2-standard-4"}, "e2-standard-4"},
		{map[string]string{}, "default"},
	}
	for _, tt := range tests {
		if got := PoolOf(tt.labels); got != tt.want {
			t.Errorf("PoolOf(%v) = %q, want %q", tt.labels, got, tt.want)
		}
	}
}

// A pool is priced only when every node in it has a list price, freed or not.
func TestSimulatePricedPool(t *testing.T) {
	n, p := twoNodes()
	n[0].Priced = false // a is unpriced; b (freed) is priced
	got := Simulate(n, p, []domain.Recommendation{rec("shop", "api", 600, 1)}, Options{})
	if pc := got.Pools[0]; pc.Priced || pc.MonthlyNodeUSD != 0 || len(pc.FreedNodes) != 1 {
		t.Errorf("pool with an unpriced node = %+v, want unpriced, $0", pc)
	}
	n, p = twoNodes()
	if pc := Simulate(n, p, nil, Options{}).Pools[0]; !pc.Priced {
		t.Errorf("all nodes priced, nothing freed: want priced, got %+v", pc)
	}
}
