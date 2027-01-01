package consolidate

import (
	"fmt"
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
				p[1].InitSteps = []InitStep{{CPUMilli: 1700}} // api-1 counts 1700m, so b stays above the threshold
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

// Cluster Autoscaler's and Karpenter's scale-down blockers: a node running such a pod is never
// counted as freeable (the autoscaler would not remove it), and each blocker is reported.
func TestSimulateAutoscalerBlockers(t *testing.T) {
	recs := []domain.Recommendation{rec("shop", "api", 600, 1)} // without blockers, b is freed
	tests := []struct {
		name       string
		mutate     func(n []Node, p []Pod) ([]Node, []Pod)
		opts       Options
		freed      bool
		assumption string
	}{
		{name: "no blocker: b is freed", freed: true},
		{
			name: "a kube-system pod without a PDB keeps its node (skip-nodes-with-system-pods)",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				return n, append(p, pod("kube-system", "coredns", "coredns-1", "b", 100, 0))
			},
			assumption: "kube-system pods without a PodDisruptionBudget",
		},
		{
			name: "a kube-system pod covered by a PDB that allows a disruption moves",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				c := pod("kube-system", "coredns", "coredns-1", "b", 100, 0)
				c.PDBs = []string{"kube-system/coredns"}
				return n, append(p, c)
			},
			opts:  Options{PDBAllowed: map[string]int32{"kube-system/coredns": 1}},
			freed: true,
		},
		{
			name: "allowSystemPods (skip-nodes-with-system-pods=false): it moves",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				return n, append(p, pod("kube-system", "coredns", "coredns-1", "b", 100, 0))
			},
			opts:  Options{AllowSystemPods: true},
			freed: true,
		},
		{
			name: "a PDB that allows no disruption keeps the node",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].PDBs = []string{"shop/api"}
				return n, p
			},
			opts:       Options{PDBAllowed: map[string]int32{"shop/api": 0}},
			assumption: "PodDisruptionBudget",
		},
		{
			name: "a PDB allowing 1 while 2 of its pods sit on the node keeps it",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].PDBs, p[2].PDBs = []string{"shop/api"}, []string{"shop/api"}
				return n, p
			},
			opts: Options{PDBAllowed: map[string]int32{"shop/api": 1}},
		},
		{
			name: "a PDB allowing 2 for its 2 pods on the node: freed",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].PDBs, p[2].PDBs = []string{"shop/api"}, []string{"shop/api"}
				return n, p
			},
			opts:  Options{PDBAllowed: map[string]int32{"shop/api": 2}},
			freed: true,
		},
		{
			name: "local storage keeps the node (skip-nodes-with-local-storage)",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].LocalStorage = true
				return n, p
			},
			assumption: "local storage",
		},
		{
			name: "allowLocalStorage: it moves",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].LocalStorage = true
				return n, p
			},
			opts:  Options{AllowLocalStorage: true},
			freed: true,
		},
		{
			name: "safe-to-evict: \"true\" overrides local storage and kube-system",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				c := pod("kube-system", "agent", "agent-1", "b", 100, 0)
				c.LocalStorage, c.SafeToEvict = true, "true"
				return n, append(p, c)
			},
			freed: true,
		},
		{
			name: "safe-to-evict: \"false\" keeps the node",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].SafeToEvict = "false"
				return n, p
			},
			assumption: "safe-to-evict",
		},
		{
			name: "karpenter.sh/do-not-disrupt on a pod keeps the node",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].DoNotDisrupt = true
				return n, p
			},
			assumption: "do-not-disrupt",
		},
		{
			name: "a node with scale-down disabled is never a candidate",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				n[1].ScaleDownDisabled = true
				return n, p
			},
			assumption: "scale-down disabled",
		},
		{
			name: "a GPU pod keeps its node: no GPU is modeled on the destination",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].Unmodeled = []string{"nvidia.com/gpu"}
				return n, p
			},
			assumption: "simulate (nvidia.com/gpu)",
		},
		{
			name: "ephemeral storage, hugepages, host ports and pinned volumes keep it too, all named",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].Unmodeled = []string{"ephemeral-storage", "host port"}
				p[2].Unmodeled = []string{"hugepages-2Mi", "node-pinned volume"}
				return n, p
			},
			assumption: "simulate (ephemeral-storage, host port, hugepages-2Mi, node-pinned volume)",
		},
		{
			name: "safe-to-evict: \"true\" does not override it: evictable is not placeable",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].Unmodeled, p[1].SafeToEvict = []string{"nvidia.com/gpu"}, "true"
				return n, p
			},
			assumption: "nvidia.com/gpu",
		},
		{
			name: "allowLocalStorage does not override it",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[1].Unmodeled = []string{"node-pinned volume"}
				return n, p
			},
			opts:       Options{AllowLocalStorage: true},
			assumption: "node-pinned volume",
		},
		{
			name: "a GPU DaemonSet pod (device plugin) is never evicted, so it does not block",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				ds := pod("kube-system", "nvidia-device-plugin", "nvidia-dp-b", "b", 10, 0)
				ds.Controller, ds.Workload.Kind, ds.Unmodeled = "DaemonSet", domain.DaemonSet, []string{"nvidia.com/gpu"}
				return n, append(p, ds)
			},
			freed: true,
		},
		{
			name: "a GPU pod on the destination node does not stop others moving there",
			mutate: func(n []Node, p []Pod) ([]Node, []Pod) {
				p[0].Unmodeled = []string{"nvidia.com/gpu"} // db on a, which b's pods move to
				return n, p
			},
			freed: true,
		},
		{
			name:       "PDBs could not be read: said so",
			opts:       Options{PDBsUnknown: true},
			freed:      true,
			assumption: "PodDisruptionBudgets could not be read",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, p := twoNodes()
			if tt.mutate != nil {
				n, p = tt.mutate(n, p)
			}
			got := Simulate(n, p, recs, tt.opts)
			freed := 0
			for _, pc := range got.Pools {
				freed += len(pc.FreedNodes)
			}
			if (freed > 0) != tt.freed {
				t.Errorf("freed %d node(s), want freed=%v\n%+v", freed, tt.freed, got)
			}
			if tt.assumption != "" && !strings.Contains(strings.Join(got.Assumptions, "\n"), tt.assumption) {
				t.Errorf("assumptions missing %q:\n%s", tt.assumption, strings.Join(got.Assumptions, "\n"))
			}
		})
	}
}

// The scheduler's pod request (KEP-753 sidecars, KEP-2837 pod-level resources), per resource:
// max(apps + all sidecars, each regular init + the sidecars started before it) + overhead.
func TestPodRequestFormula(t *testing.T) {
	app := Container{Name: "app", CPUMilli: 500, MemBytes: 100}
	side := func(name string, cpu, mem int64) Container {
		return Container{Name: name, CPUMilli: cpu, MemBytes: mem, Sidecar: true}
	}
	tests := []struct {
		name             string
		pod              Pod
		wantCPU, wantMem int64
	}{
		{name: "apps only", pod: Pod{Containers: []Container{app}}, wantCPU: 500, wantMem: 100},
		{name: "a large init container", pod: Pod{Containers: []Container{app}, InitSteps: []InitStep{{CPUMilli: 800, MemBytes: 50}}},
			wantCPU: 800, wantMem: 100},
		{
			// proxy starts first and keeps running while migrate (600m) runs: 600 + 200 = 800 > 700.
			name: "an init container runs alongside the sidecars declared before it",
			pod: Pod{Containers: []Container{app, side("proxy", 200, 10)},
				InitSteps: []InitStep{{CPUMilli: 600, MemBytes: 10, SidecarsBefore: 1}}},
			wantCPU: 800, wantMem: 110,
		},
		{
			name: "a sidecar declared after the init container does not count during it",
			pod: Pod{Containers: []Container{app, side("proxy", 200, 10)},
				InitSteps: []InitStep{{CPUMilli: 600, MemBytes: 10, SidecarsBefore: 0}}},
			wantCPU: 700, wantMem: 110,
		},
		{
			name: "two sidecars, the init between them",
			pod: Pod{Containers: []Container{app, side("a", 100, 0), side("b", 300, 0)},
				InitSteps: []InitStep{{CPUMilli: 850, SidecarsBefore: 1}}},
			wantCPU: 950, wantMem: 100,
		},
		{
			name: "pod-level requests replace the containers' sum; overhead still adds",
			pod: Pod{Containers: []Container{app}, InitSteps: []InitStep{{CPUMilli: 900}},
				PodCPUMilli: 2000, OverheadCPUMilli: 50, OverheadMemBytes: 5},
			wantCPU: 2050, wantMem: 105,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cpu, mem := request(tt.pod)
			if cpu != tt.wantCPU || mem != tt.wantMem {
				t.Errorf("request = %dm %d, want %dm %d", cpu, mem, tt.wantCPU, tt.wantMem)
			}
		})
	}
}

// A recommendation for a sidecar changes the init-phase term too.
func TestApplyRecommendsSidecar(t *testing.T) {
	ref := domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"}
	p := Pod{Workload: ref, Controller: "ReplicaSet",
		Containers: []Container{{Name: "app", CPUMilli: 100}, {Name: "proxy", CPUMilli: 400, Sidecar: true}},
		InitSteps:  []InitStep{{CPUMilli: 300, SidecarsBefore: 1}}}
	r := domain.Recommendation{Workload: ref, Containers: []domain.ContainerRec{{Container: "proxy", Proposed: domain.Resources{CPURequestMilli: 100}}}}
	if cpu, _ := request(apply([]Pod{p}, []domain.Recommendation{r})[0]); cpu != 400 {
		t.Errorf("after the sidecar drops to 100m: request = %dm, want 400m (init 300 + sidecar 100)", cpu)
	}
}

// A DaemonSet pod is never evicted, so it does not use a PDB's budget on its node.
func TestPDBIgnoresDaemonSetPods(t *testing.T) {
	n, p := twoNodes()
	p[1].PDBs = []string{"shop/api"}
	ds := pod("shop", "agent", "agent-b", "b", 50, 0)
	ds.Controller, ds.PDBs = "DaemonSet", []string{"shop/api"}
	got := Simulate(n, append(p, ds), []domain.Recommendation{rec("shop", "api", 600, 1)}, Options{PDBAllowed: map[string]int32{"shop/api": 1}})
	freed := 0
	for _, pc := range got.Pools {
		freed += len(pc.FreedNodes)
	}
	if freed != 1 {
		t.Errorf("freed %d, want 1: the DaemonSet pod must not count against the PDB\n%+v", freed, got)
	}
}

// Disruptions a PDB allows are used up as nodes are removed: drained one after another, a
// 1-per-node app with disruptionsAllowed 1 lets only one of its nodes go per pass.
func TestPDBBudgetConsumedAcrossNodes(t *testing.T) {
	nodes := []Node{node("a", "pool-1", 4000, 16), node("b", "pool-1", 4000, 16), node("c", "pool-1", 4000, 16)}
	var pods []Pod
	for _, nn := range []string{"a", "b", "c"} {
		pp := pod("shop", "api", "api-"+nn, nn, 500, 1)
		pp.PDBs = []string{"shop/api"}
		pods = append(pods, pp)
	}
	for allowed, want := range map[int32]int{1: 1, 2: 2, 0: 0} {
		r := run(nodes, pods, DefaultThreshold, Options{PDBAllowed: map[string]int32{"shop/api": allowed}})
		if got := len(r.freeable["pool-1"]); got != want {
			t.Errorf("disruptionsAllowed %d: freed %d nodes, want %d", allowed, got, want)
		}
	}
}

// BenchmarkSimulate: a 5,000-pod, 200-node cluster with 1,000 recommendations.
func BenchmarkSimulate(b *testing.B) {
	var nodes []Node
	for i := range 200 {
		nodes = append(nodes, node(fmt.Sprintf("n%03d", i), fmt.Sprintf("pool-%d", i%4), 16000, 64))
	}
	var pods []Pod
	var recs []domain.Recommendation
	for i := range 5000 {
		app := fmt.Sprintf("app%d", i%1000)
		pods = append(pods, pod("shop", app, fmt.Sprintf("%s-%d", app, i), fmt.Sprintf("n%03d", i%200), 300, 1))
	}
	for i := range 1000 {
		recs = append(recs, rec("shop", fmt.Sprintf("app%d", i), 150, 1))
	}
	for b.Loop() {
		Simulate(nodes, pods, recs, Options{})
	}
}

// applyReference is apply before indexing (a nested scan of every recommendation per pod).
func applyReference(pods []Pod, recs []domain.Recommendation) []Pod {
	same := func(a, b domain.WorkloadRef) bool {
		return a.Name != "" && a.Namespace == b.Namespace && a.Kind == b.Kind && a.Name == b.Name
	}
	out := make([]Pod, len(pods))
	for i, p := range pods {
		out[i] = p
		out[i].Containers = slices.Clone(p.Containers)
		for _, r := range recs {
			if r.Skipped || !same(p.Workload, r.Workload) {
				continue
			}
			for _, cr := range r.Containers {
				for j := range out[i].Containers {
					c := &out[i].Containers[j]
					if c.Name != cr.Container {
						continue
					}
					if v := cr.Proposed.CPURequestMilli; v > 0 {
						c.CPUMilli = v
					}
					if v := cr.Proposed.MemRequestBytes; v > 0 {
						c.MemBytes = v
					}
				}
			}
		}
	}
	return out
}

// The indexed apply gives exactly the old result on random clusters: other cluster names,
// skipped and duplicate recommendations, pods without a workload, unknown containers.
func TestApplyMatchesReference(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 11))
	for trial := range 500 {
		var pods []Pod
		for i := range r.IntN(30) {
			p := pod("shop", fmt.Sprintf("app%d", r.IntN(6)), fmt.Sprintf("p%d", i), "a", int64(100+r.IntN(900)), 1)
			if r.IntN(5) == 0 {
				p.Workload = domain.WorkloadRef{}
			}
			if r.IntN(3) == 0 {
				p.Containers = append(p.Containers, Container{Name: "side", CPUMilli: 50})
			}
			pods = append(pods, p)
		}
		var recs []domain.Recommendation
		for range r.IntN(10) {
			rc := rec([]string{"shop", "other"}[r.IntN(2)], fmt.Sprintf("app%d", r.IntN(8)), int64(r.IntN(600)), int64(r.IntN(3)))
			rc.Workload.Cluster = []string{"c", "d", ""}[r.IntN(3)]
			rc.Skipped = r.IntN(6) == 0
			if r.IntN(3) == 0 {
				rc.Containers = append(rc.Containers, domain.ContainerRec{Container: "side", Proposed: domain.Resources{CPURequestMilli: int64(r.IntN(100))}})
			}
			recs = append(recs, rc)
		}
		got, want := apply(pods, recs), applyReference(pods, recs)
		for i := range want {
			if !slices.Equal(got[i].Containers, want[i].Containers) {
				t.Fatalf("trial %d pod %d: %+v, want %+v", trial, i, got[i].Containers, want[i].Containers)
			}
		}
	}
}
