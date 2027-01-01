// Package consolidate estimates whether proposed requests let whole nodes go. It replays a
// read-only snapshot of nodes and pods twice, with today's requests and with the proposed ones,
// and credits a change only with the nodes that become freeable (after − before). It is a
// deterministic model of the autoscaler's scale-down check, not a prediction: the autoscaler
// decides, and the constraints the model cannot see are listed as assumptions.
package consolidate

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/trikorai/trikor/internal/domain"
)

// DefaultThreshold is Cluster Autoscaler's --scale-down-utilization-threshold.
const DefaultThreshold = 0.5

// Node is one node of the snapshot; CPU, memory and pods are allocatable, not capacity.
type Node struct {
	Name, Pool, Zone string
	CPUMilli         int64
	MemBytes         int64
	Pods             int64 // 0 = no pod limit known
	Labels           map[string]string
	Taints           []Taint
	Unschedulable    bool // cordoned: neither removed by the model nor used as a target
	// ScaleDownDisabled: the autoscaler must not remove this node (annotation
	// cluster-autoscaler.kubernetes.io/scale-down-disabled, or karpenter.sh/do-not-disrupt).
	ScaleDownDisabled bool
	MonthlyUSD        float64 // list price; used only when Priced
	Priced            bool
}

// Taint is a node taint.
type Taint struct{ Key, Value, Effect string }

// Toleration is a pod toleration.
type Toleration struct{ Key, Operator, Value, Effect string }

// Container is one app container's requests.
type Container struct {
	Name     string
	CPUMilli int64
	MemBytes int64
	Sidecar  bool // a native sidecar (restartable init container); sidecars keep declaration order
}

// InitStep is a regular init container: it runs alongside the first SidecarsBefore sidecars.
type InitStep struct {
	CPUMilli, MemBytes int64
	SidecarsBefore     int
}

// Pod is one scheduled pod.
type Pod struct {
	Namespace, Name, Node string
	// Workload is the owning Deployment/StatefulSet/DaemonSet (Cluster ignored); zero when none.
	Workload   domain.WorkloadRef
	Controller string // controller owner kind ("" = a bare pod)
	Mirror     bool   // a static pod
	Containers []Container
	// The largest init container and the RuntimeClass overhead, as the scheduler counts them.
	InitSteps []InitStep
	// PodCPUMilli, PodMemBytes: pod-level requests (spec.resources); 0 = not set.
	PodCPUMilli, PodMemBytes           int64
	OverheadCPUMilli, OverheadMemBytes int64
	NodeSelector                       map[string]string
	Tolerations                        []Toleration
	// HardConstraints: required node/pod affinity, anti-affinity or DoNotSchedule topology
	// spread. Not modeled, so its node is never counted as freeable (fails closed).
	HardConstraints bool
	Zonal           bool // has PersistentVolumeClaims: may only move within its zone
	// Autoscaler eviction rules (Cluster Autoscaler, Karpenter).
	SafeToEvict  string   // cluster-autoscaler.kubernetes.io/safe-to-evict: "true", "false" or ""
	DoNotDisrupt bool     // karpenter.sh/do-not-disrupt: "true"
	LocalStorage bool     // mounts an emptyDir or hostPath volume
	PDBs         []string // "namespace/name" of the PodDisruptionBudgets that select it
	// Unmodeled names what it needs that the model does not check on a destination node
	// (nvidia.com/gpu, ephemeral-storage, hugepages-*, a host port, a node-pinned volume, ...).
	// Its node is never counted as freeable (fails closed), whatever its eviction annotations.
	Unmodeled []string
}

// Options tune the model.
type Options struct {
	// UtilizationThreshold: a node is a candidate only when its requested CPU and memory are
	// both under this share of allocatable. 0 = DefaultThreshold; 1 = consolidate any node.
	UtilizationThreshold float64
	// The zero values follow Cluster Autoscaler's defaults: kube-system pods without a PDB, and
	// pods with local storage, keep their node (--skip-nodes-with-system-pods,
	// --skip-nodes-with-local-storage). Set to true to mirror an autoscaler configured otherwise.
	AllowSystemPods, AllowLocalStorage bool
	// PDBAllowed is each PodDisruptionBudget's status.disruptionsAllowed ("namespace/name").
	PDBAllowed map[string]int32
	// PDBsUnknown: PodDisruptionBudgets could not be read; the estimate says so.
	PDBsUnknown bool
}

// poolLabels name a node's pool, most specific first.
var poolLabels = []string{
	"karpenter.sh/nodepool",
	"cloud.google.com/gke-nodepool",
	"eks.amazonaws.com/nodegroup",
	"kubernetes.azure.com/agentpool",
	"node.kubernetes.io/instance-type",
}

// PoolOf names the node pool from the node's labels ("default" when none is set).
func PoolOf(labels map[string]string) string {
	for _, k := range poolLabels {
		if v := labels[k]; v != "" {
			return v
		}
	}
	return "default"
}

// Simulate runs the model before and after recs and reports, per pool, what the change frees.
func Simulate(nodes []Node, pods []Pod, recs []domain.Recommendation, o Options) domain.Consolidation {
	if len(nodes) == 0 {
		return domain.Consolidation{Reason: "no nodes in the cluster snapshot"}
	}
	th := o.UtilizationThreshold
	if th <= 0 {
		th = DefaultThreshold
	}
	nodes = slices.SortedFunc(slices.Values(nodes), func(a, b Node) int { return cmp.Compare(a.Name, b.Name) })
	pods = slices.SortedFunc(slices.Values(pods), func(a, b Pod) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	before := run(nodes, pods, th, o)
	after := run(nodes, apply(pods, recs), th, o)

	out := domain.Consolidation{Available: true}
	byName := map[string]Node{}
	pools := map[string]int{}
	poolPriced := map[string]bool{} // priced only when every node of the pool has a price
	for _, n := range nodes {
		byName[n.Name] = n
		pools[n.Pool]++
		if _, seen := poolPriced[n.Pool]; !seen {
			poolPriced[n.Pool] = true
		}
		poolPriced[n.Pool] = poolPriced[n.Pool] && n.Priced
	}
	for _, name := range slices.Sorted(maps.Keys(pools)) {
		b, a := before.freeable[name], after.freeable[name]
		pc := domain.PoolConsolidation{Pool: name, Nodes: pools[name], FreeableBefore: len(b), FreeableAfter: len(a), Priced: poolPriced[name]}
		if gain := len(a) - len(b); gain > 0 {
			for _, n := range a {
				if !slices.Contains(b, n) && len(pc.FreedNodes) < gain {
					pc.FreedNodes = append(pc.FreedNodes, n)
				}
			}
			slices.Sort(pc.FreedNodes)
		}
		for _, n := range pc.FreedNodes {
			pc.MonthlyNodeUSD += byName[n].MonthlyUSD
		}
		if !pc.Priced {
			pc.MonthlyNodeUSD = 0
		}
		out.Pools = append(out.Pools, pc)
	}
	out.Assumptions = assumptions(th, after, o)
	return out
}

// blockText says why nodes were not considered, per blocker (in report order).
var blockText = []struct{ key, text string }{
	{blockUnmodeled, "they run pods that need what the model does not simulate"},
	{blockHard, "they run pods with required affinity, anti-affinity or topology spread, which the model does not simulate"},
	{blockPinned, "they run pods without a controller or static pods, which cannot move"},
	{blockNoEvict, "they run pods marked not to be evicted (cluster-autoscaler.kubernetes.io/safe-to-evict: \"false\" or karpenter.sh/do-not-disrupt)"},
	{blockPDB, "a PodDisruptionBudget allows fewer disruptions than the pods it covers on the node"},
	{blockSystem, "they run kube-system pods without a PodDisruptionBudget (Cluster Autoscaler keeps such nodes; consolidation.skipNodesWithSystemPods)"},
	{blockLocal, "they run pods with local storage (emptyDir or hostPath; consolidation.skipNodesWithLocalStorage)"},
	{blockNode, "the node has scale-down disabled (cluster-autoscaler.kubernetes.io/scale-down-disabled or karpenter.sh/do-not-disrupt)"},
}

// Reasons a node cannot be emptied (each node is counted once).
const (
	blockUnmodeled = "unmodeled"
	blockHard      = "hard"
	blockPinned    = "pinned"
	blockNoEvict   = "no-evict"
	blockPDB       = "pdb"
	blockSystem    = "system"
	blockLocal     = "local"
	blockNode      = "node"
)

func assumptions(th float64, r result, o Options) []string {
	a := []string{
		fmt.Sprintf("a node counts as freeable when its requested CPU and memory are under %.0f%% of allocatable (consolidation.utilizationThreshold; Cluster Autoscaler's default is 50%%) and its pods fit on the other nodes of its pool; the autoscaler decides whether it is removed", th*100),
		"pods move only within their node pool, and pods with volumes stay in their zone",
		"preferred affinity is not checked, nor node-group minimum sizes; replica counts are today's, and requests change only after the pods restart",
	}
	if o.PDBsUnknown {
		a = append(a, "PodDisruptionBudgets could not be read (no permission to list them): nodes a PDB protects may be counted")
	}
	for _, b := range blockText {
		if n := r.blocked[b.key]; n > 0 {
			text := b.text
			if b.key == blockUnmodeled {
				text += " (" + strings.Join(slices.Sorted(maps.Keys(r.unmodeled)), ", ") + ")"
			}
			a = append(a, fmt.Sprintf("%d node(s) not considered: %s", n, text))
		}
	}
	return a
}

// apply returns pods with each non-skipped recommendation's proposed requests.
func apply(pods []Pod, recs []domain.Recommendation) []Pod {
	// Index the recommendations by workload (cluster ignored, as sameWorkload does), in order,
	// so each pod looks up its own instead of scanning them all.
	byWorkload := map[domain.WorkloadRef][]domain.ContainerRec{}
	for _, r := range recs {
		if r.Skipped || r.Workload.Name == "" {
			continue
		}
		k := workloadKey(r.Workload)
		byWorkload[k] = append(byWorkload[k], r.Containers...)
	}
	out := make([]Pod, len(pods))
	for i, p := range pods {
		out[i] = p
		out[i].Containers = slices.Clone(p.Containers)
		if p.Workload.Name == "" {
			continue
		}
		for _, cr := range byWorkload[workloadKey(p.Workload)] {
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
	return out
}

func workloadKey(w domain.WorkloadRef) domain.WorkloadRef {
	return domain.WorkloadRef{Namespace: w.Namespace, Kind: w.Kind, Name: w.Name}
}

// request is the scheduler's pod request, per resource: pod-level requests when set; otherwise
// max(apps + all sidecars, each regular init + the sidecars started before it). Plus overhead.
func request(p Pod) (cpu, mem int64) {
	var sideCPU, sideMem []int64 // running sums over sidecars, in declaration order
	for _, c := range p.Containers {
		cpu, mem = cpu+c.CPUMilli, mem+c.MemBytes
		if c.Sidecar {
			sideCPU = append(sideCPU, last(sideCPU)+c.CPUMilli)
			sideMem = append(sideMem, last(sideMem)+c.MemBytes)
		}
	}
	for _, s := range p.InitSteps {
		n := min(s.SidecarsBefore, len(sideCPU))
		var bc, bm int64
		if n > 0 {
			bc, bm = sideCPU[n-1], sideMem[n-1]
		}
		cpu, mem = max(cpu, s.CPUMilli+bc), max(mem, s.MemBytes+bm)
	}
	if p.PodCPUMilli > 0 {
		cpu = p.PodCPUMilli
	}
	if p.PodMemBytes > 0 {
		mem = p.PodMemBytes
	}
	return cpu + p.OverheadCPUMilli, mem + p.OverheadMemBytes
}

func last(s []int64) int64 {
	if len(s) == 0 {
		return 0
	}
	return s[len(s)-1]
}

type state struct {
	node     Node
	cpu, mem int64 // requested
	pods     []Pod
	removed  bool
	failed   bool // tried and could not be emptied: removals only add load, so it stays failed
}

func (s *state) util() float64 {
	u := func(used, alloc int64) float64 {
		if alloc <= 0 {
			return 1
		}
		return float64(used) / float64(alloc)
	}
	return max(u(s.cpu, s.node.CPUMilli), u(s.mem, s.node.MemBytes))
}

type result struct {
	freeable  map[string][]string // pool → node names
	blocked   map[string]int      // blocker → nodes it kept
	unmodeled map[string]bool     // what the blockUnmodeled nodes' pods need, for the assumption
}

// run removes, pool by pool and least-used first, every node whose pods all fit elsewhere.
func run(nodes []Node, pods []Pod, th float64, o Options) result {
	st := map[string]*state{}
	for _, n := range nodes {
		st[n.Name] = &state{node: n}
	}
	for _, p := range pods {
		if s := st[p.Node]; s != nil {
			cpu, mem := request(p)
			s.cpu, s.mem = s.cpu+cpu, s.mem+mem
			s.pods = append(s.pods, p)
		}
	}
	r := result{freeable: map[string][]string{}, blocked: map[string]int{}, unmodeled: map[string]bool{}}
	// Each removal spends its pods' PDB disruptions: the autoscaler drains nodes one after another,
	// so a budget used by one node is not available to the next in the same pass.
	o.PDBAllowed = maps.Clone(o.PDBAllowed)
	byPool := map[string][]*state{}
	for _, n := range nodes {
		byPool[n.Pool] = append(byPool[n.Pool], st[n.Name])
	}
	for _, pool := range slices.Sorted(maps.Keys(byPool)) {
		members := byPool[pool]
		for {
			cand := nextCandidate(members, th, o, &r)
			if cand == nil {
				break
			}
			r.freeable[pool] = append(r.freeable[pool], cand.node.Name)
		}
	}
	return r
}

// nextCandidate finds and removes the least-used node that can be emptied; nil when none.
func nextCandidate(members []*state, th float64, o Options, r *result) *state {
	order := slices.Clone(members)
	slices.SortStableFunc(order, func(a, b *state) int {
		return cmp.Or(cmp.Compare(a.util(), b.util()), cmp.Compare(a.node.Name, b.node.Name))
	})
	for _, c := range order {
		if c.removed || c.failed || c.node.Unschedulable || c.util() >= th {
			continue
		}
		if why := blocker(c, o); why != "" {
			r.blocked[why]++
			if why == blockUnmodeled {
				for _, p := range c.pods {
					if p.Controller != "DaemonSet" {
						for _, u := range p.Unmodeled {
							r.unmodeled[u] = true
						}
					}
				}
			}
			c.failed = true
			continue
		}
		if moves, ok := place(c, members); ok {
			for _, m := range moves {
				cpu, mem := request(m.pod)
				m.to.cpu, m.to.mem = m.to.cpu+cpu, m.to.mem+mem
				m.pod.Node = m.to.node.Name
				m.to.pods = append(m.to.pods, m.pod)
				for _, b := range m.pod.PDBs {
					if _, ok := o.PDBAllowed[b]; ok {
						o.PDBAllowed[b]--
					}
				}
			}
			c.removed, c.pods, c.cpu, c.mem = true, nil, 0, 0
			return c
		}
		c.failed = true
	}
	return nil
}

// blocker says why the node cannot be emptied ("" = nothing stops it): the node itself, or a
// pod that cannot move (bare, static), that the model cannot place (hard constraints), or that
// the autoscaler will not evict. The most fundamental reason is reported.
func blocker(s *state, o Options) string {
	if s.node.ScaleDownDisabled {
		return blockNode
	}
	onNode := map[string]int32{} // PDB → its pods on this node that would be evicted
	for _, p := range s.pods {
		if p.Controller == "DaemonSet" {
			continue // never evicted: uses no disruption
		}
		for _, b := range p.PDBs {
			onNode[b]++
		}
	}
	rank := map[string]int{blockUnmodeled: -1, blockHard: 0, blockPinned: 1, blockNoEvict: 2, blockPDB: 3, blockSystem: 4, blockLocal: 5}
	why := ""
	worse := func(r string) {
		if why == "" || rank[r] < rank[why] {
			why = r
		}
	}
	for _, p := range s.pods {
		if p.Controller == "DaemonSet" {
			continue
		}
		if r := podBlocker(p, o, onNode); r != "" {
			worse(r)
		}
	}
	return why
}

func podBlocker(p Pod, o Options, onNode map[string]int32) string {
	switch {
	case len(p.Unmodeled) > 0:
		return blockUnmodeled
	case p.HardConstraints:
		return blockHard
	case p.Mirror || p.Controller == "":
		return blockPinned
	case p.SafeToEvict == "false" || p.DoNotDisrupt:
		return blockNoEvict
	}
	for _, b := range p.PDBs {
		if allowed, ok := o.PDBAllowed[b]; ok && onNode[b] > allowed {
			return blockPDB
		}
	}
	if p.SafeToEvict == "true" {
		return "" // the autoscaler evicts it despite kube-system or local storage
	}
	switch {
	case !o.AllowSystemPods && p.Namespace == "kube-system" && len(p.PDBs) == 0:
		return blockSystem
	case !o.AllowLocalStorage && p.LocalStorage:
		return blockLocal
	}
	return ""
}

type move struct {
	pod Pod
	to  *state
}

// place puts the node's movable pods, largest first, on the first other node they fit.
func place(c *state, members []*state) ([]move, bool) {
	// Each pod's request once: the sort compares it O(n log n) times.
	type mover struct {
		p        Pod
		cpu, mem int64
	}
	var movers []mover
	for _, p := range c.pods {
		if p.Controller != "DaemonSet" {
			cpu, mem := request(p)
			movers = append(movers, mover{p, cpu, mem})
		}
	}
	slices.SortStableFunc(movers, func(a, b mover) int {
		return cmp.Or(cmp.Compare(b.cpu, a.cpu), cmp.Compare(b.mem, a.mem), cmp.Compare(a.p.Namespace, b.p.Namespace), cmp.Compare(a.p.Name, b.p.Name))
	})
	type extra struct{ cpu, mem, pods int64 }
	added := map[*state]*extra{}
	var moves []move
	for _, m := range movers {
		p, cpu, mem := m.p, m.cpu, m.mem
		placed := false
		for _, t := range members { // members are in node-name order
			if t == c || t.removed || t.node.Unschedulable {
				continue
			}
			e := added[t]
			if e == nil {
				e = &extra{}
			}
			if t.cpu+e.cpu+cpu > t.node.CPUMilli || t.mem+e.mem+mem > t.node.MemBytes ||
				(t.node.Pods > 0 && int64(len(t.pods))+e.pods+1 > t.node.Pods) || !fits(p, c.node, t.node) {
				continue
			}
			e.cpu, e.mem, e.pods = e.cpu+cpu, e.mem+mem, e.pods+1
			added[t] = e
			moves = append(moves, move{pod: p, to: t})
			placed = true
			break
		}
		if !placed {
			return nil, false
		}
	}
	return moves, true
}

// fits checks nodeSelector, NoSchedule/NoExecute taints and the zone of pods with volumes.
func fits(p Pod, from, to Node) bool {
	for k, v := range p.NodeSelector {
		if to.Labels[k] != v {
			return false
		}
	}
	for _, t := range to.Taints {
		if t.Effect != "NoSchedule" && t.Effect != "NoExecute" {
			continue
		}
		if !slices.ContainsFunc(p.Tolerations, func(tol Toleration) bool { return tolerates(tol, t) }) {
			return false
		}
	}
	return !p.Zonal || from.Zone == to.Zone
}

func tolerates(tol Toleration, t Taint) bool {
	if tol.Effect != "" && tol.Effect != t.Effect {
		return false
	}
	if tol.Key == "" { // empty key with Exists tolerates everything
		return tol.Operator == "Exists"
	}
	if tol.Key != t.Key {
		return false
	}
	return tol.Operator == "Exists" || tol.Value == t.Value
}
