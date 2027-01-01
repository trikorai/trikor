package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/trikorai/trikor/internal/collector/kube"
	"github.com/trikorai/trikor/internal/consolidate"
	"github.com/trikorai/trikor/internal/domain"
)

// hoursPerMonth matches the requested-resource cost model.
const hoursPerMonth = 730

// schedSnapshot is the read-only node/pod snapshot for the node-consolidation estimate, or why
// it could not be read (the estimate is then unavailable; the command still runs).
type schedSnapshot struct {
	nodes       []consolidate.Node
	pods        []consolidate.Pod
	pdbAllowed  map[string]int32 // PodDisruptionBudget → disruptions allowed now
	pdbsUnknown bool             // no permission to list PodDisruptionBudgets
	raw         []kube.Node      // the nodes as listed, reused for pricing
	err         string
}

// readSnapshot lists every node and scheduled pod and prices each node from its instance type.
func readSnapshot(ctx context.Context, inv Inventory, rates RatesFunc) *schedSnapshot {
	nodes, pods, err := inv.SchedulingSnapshot(ctx)
	if err != nil {
		return &schedSnapshot{err: err.Error()}
	}
	s := &schedSnapshot{pdbAllowed: map[string]int32{}}
	budgets, err := inv.DisruptionBudgets(ctx)
	switch {
	case errors.Is(err, kube.ErrForbidden):
		s.pdbsUnknown = true // the estimate goes on and says PDBs were not checked
	case err != nil:
		return &schedSnapshot{err: err.Error()}
	}
	kube.MatchBudgets(pods, budgets)
	placement, err := inv.VolumePlacement(ctx)
	switch {
	case errors.Is(err, kube.ErrForbidden):
		kube.MarkVolumes(pods, nil, false) // fails closed: every pod with a volume keeps its node
	case err != nil:
		return &schedSnapshot{err: err.Error()}
	default:
		kube.MarkVolumes(pods, placement, true)
	}
	for _, b := range budgets {
		s.pdbAllowed[b.Key()] = b.Allowed
	}
	for _, n := range nodes {
		s.raw = append(s.raw, n.Node)
		cn := consolidate.Node{
			Name: n.Name, Pool: consolidate.PoolOf(n.Labels), Zone: n.Zone,
			CPUMilli: n.AllocCPUMilli, MemBytes: n.AllocMemBytes, Pods: n.AllocPods,
			Labels: n.Labels, Unschedulable: n.Unschedulable, ScaleDownDisabled: n.ScaleDownDisabled,
		}
		for _, t := range n.Taints {
			cn.Taints = append(cn.Taints, consolidate.Taint{Key: t.Key, Value: t.Value, Effect: t.Effect})
		}
		if rates != nil && n.InstanceType != "" {
			// A node's list price: capacity × the instance type's per-core and per-GiB rates.
			if cpu, mem, unknown, err := rates([]kube.Node{n.Node}); err == nil && len(unknown) == 0 {
				cn.Priced = true
				cn.MonthlyUSD = (float64(n.CPUMilli)/1000*cpu + float64(n.MemBytes)/(1<<30)*mem) * hoursPerMonth
			}
		}
		s.nodes = append(s.nodes, cn)
	}
	for _, p := range pods {
		cp := consolidate.Pod{
			Namespace: p.Namespace, Name: p.Name, Node: p.Node, Workload: p.Workload,
			Controller: p.Controller, Mirror: p.Mirror,
			PodCPUMilli: p.PodCPUMilli, PodMemBytes: p.PodMemBytes,
			OverheadCPUMilli: p.OverheadCPUMilli, OverheadMemBytes: p.OverheadMemBytes,
			NodeSelector: p.NodeSelector, HardConstraints: p.HardConstraints, Zonal: p.Zonal,
			SafeToEvict: p.SafeToEvict, DoNotDisrupt: p.DoNotDisrupt, LocalStorage: p.LocalStorage, PDBs: p.PDBs,
			Unmodeled: p.Unmodeled,
		}
		for _, c := range p.Containers {
			cp.Containers = append(cp.Containers, consolidate.Container{Name: c.Name, CPUMilli: c.CPUMilli, MemBytes: c.MemBytes, Sidecar: c.Sidecar})
		}
		for _, s := range p.InitSteps {
			cp.InitSteps = append(cp.InitSteps, consolidate.InitStep{CPUMilli: s.CPUMilli, MemBytes: s.MemBytes, SidecarsBefore: s.SidecarsBefore})
		}
		for _, t := range p.Tolerations {
			cp.Tolerations = append(cp.Tolerations, consolidate.Toleration{Key: t.Key, Operator: t.Operator, Value: t.Value, Effect: t.Effect})
		}
		s.pods = append(s.pods, cp)
	}
	return s
}

// consolidation estimates the nodes recs free; nil when the estimate is disabled.
func (d *clusterData) consolidation(recs []domain.Recommendation) *domain.Consolidation {
	if d.sched == nil {
		return nil
	}
	if d.sched.err != "" {
		return &domain.Consolidation{Reason: d.sched.err}
	}
	cc := d.cfg.Consolidation
	c := consolidate.Simulate(d.sched.nodes, d.sched.pods, recs, consolidate.Options{
		UtilizationThreshold: cc.UtilizationThreshold,
		AllowSystemPods:      !cc.SkipNodesWithSystemPods,
		AllowLocalStorage:    !cc.SkipNodesWithLocalStorage,
		PDBAllowed:           d.sched.pdbAllowed,
		PDBsUnknown:          d.sched.pdbsUnknown,
	})
	return &c
}

// writeNodesLine is the one-line node estimate under table, explain and md output.
func writeNodesLine(out io.Writer, c *domain.Consolidation) error {
	if c == nil {
		return nil
	}
	var line string
	switch {
	case !c.Available:
		line = fmt.Sprintf("nodes: estimate unavailable (%s)", c.Reason)
	default:
		var n int
		var usd float64
		priced := true
		var where []string
		for _, p := range c.Pools {
			if len(p.FreedNodes) == 0 {
				continue
			}
			n += len(p.FreedNodes)
			usd += p.MonthlyNodeUSD
			priced = priced && p.Priced
			where = append(where, fmt.Sprintf("pool %s: %s", p.Pool, strings.Join(p.FreedNodes, ", ")))
		}
		if n == 0 {
			before := 0
			for _, p := range c.Pools {
				before += p.FreeableBefore
			}
			line = "nodes: none freed (estimate: the changes leave slack on existing nodes; -o json-v1 lists the assumptions)"
			if before > 0 {
				line = fmt.Sprintf("nodes: none freed by these changes (estimate; %d already freeable today, not credited to them)", before)
			}
			break
		}
		price := "unpriced"
		if priced {
			price = fmt.Sprintf("~$%.2f/month list price", usd)
		}
		line = fmt.Sprintf("nodes: %d could be freed (estimate; %s, %s; the autoscaler decides)", n, strings.Join(where, "; "), price)
	}
	_, err := fmt.Fprintln(out, line)
	return err
}
