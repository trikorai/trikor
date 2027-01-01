package prflow

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/schema"
)

// totalSavings sums the recommender's numbers (no new numbers are computed here).
func totalSavings(g Group) float64 {
	var t float64
	for _, r := range g.Recs {
		t += r.MonthlySavings
	}
	return t
}

// Title renders e.g. "trikor: rightsize checkout (shop) — requested-resource cost change ~-$412/mo".
// It never promises a saving: lower requests change the bill only when nodes are removed.
func Title(g Group) string {
	s := totalSavings(g)
	verb := "rightsize"
	if g.Purpose == PurposeRollback {
		verb = "roll back rightsizing of"
	}
	var what string
	if len(g.Recs) == 1 {
		w := g.Recs[0].Workload
		what = fmt.Sprintf("%s (%s)", w.Name, w.Namespace)
	} else {
		what = fmt.Sprintf("%d workloads in %s", len(g.Recs), g.Loc.FilePath)
	}
	switch {
	case s > 0:
		return fmt.Sprintf("trikor: %s %s — requested-resource cost change ~%s/mo", verb, what, usd(-s))
	case s < 0:
		return fmt.Sprintf("trikor: %s %s — reliability fix (requested-resource cost change ~%s/mo)", verb, what, usd(-s))
	default:
		return fmt.Sprintf("trikor: %s %s — reliability fix", verb, what)
	}
}

// usd formats a signed monthly amount: whole dollars from $10, cents below.
func usd(v float64) string {
	sign := "+"
	if v < 0 {
		sign, v = "-", -v
	}
	if v >= 10 {
		return fmt.Sprintf("%s$%.0f", sign, v)
	}
	return fmt.Sprintf("%s$%.2f", sign, v)
}

// Body is the deterministic PR description built only from recommender output and the
// recorded assumptions a (prices, policy). It keeps three figures apart: the requested-resource
// change (units), its estimated cost, and real infrastructure savings (unknown without billing).
func Body(g Group, id string, a schema.Assumptions) string {
	var b strings.Builder
	var cpuChange, memChange int64
	for _, r := range g.Recs {
		cpuChange += r.CPURequestChangeMilli
		memChange += r.MemRequestChangeBytes
	}
	if g.Purpose == PurposeRollback {
		fmt.Fprintf(&b, "## Summary\n\ntrikor proposes to **restore the values from before an earlier trikor PR** for **%d workload(s)** in `%s`: `trikor verify` saw a regression after it was deployed (see Why).\n\n", len(g.Recs), g.Loc.FilePath)
	} else {
		fmt.Fprintf(&b, "## Summary\n\ntrikor proposes new resource values for **%d workload(s)** in `%s`.\n\n", len(g.Recs), g.Loc.FilePath)
	}
	b.WriteString("| | |\n|---|---|\n")
	fmt.Fprintf(&b, "| Requested-resource change | **%+.2f CPU cores, %+.2f GiB memory** (requests × expected replicas; limits not counted) |\n",
		float64(cpuChange)/1000, float64(memChange)/(1<<30))
	fmt.Fprintf(&b, "| Estimated requested-resource cost change | **%s/month** (estimate: see pricing assumptions) |\n", cents(-totalSavings(g)))
	writeNodesRow(&b, g.Nodes)
	b.WriteString("Lower requests free cluster capacity; the bill changes only when nodes are removed (by the cluster autoscaler or by you).\n\n")

	writeQoS(&b, g)
	writeNodes(&b, g)
	b.WriteString("## Proposed changes\n\n")
	b.WriteString("| Workload | Container | CPU request | CPU limit | Memory request | Memory limit | Confidence |\n")
	b.WriteString("|---|---|---|---|---|---|---|\n")
	for _, r := range g.Recs {
		for _, c := range r.Containers {
			if c.Current == c.Proposed {
				continue
			}
			fmt.Fprintf(&b, "| %s/%s | %s | %s | %s | %s | %s | %s |\n",
				r.Workload.Namespace, r.Workload.Name, c.Container,
				arrow(c.Current.CPURequestMilli, c.Proposed.CPURequestMilli, cpu),
				arrow(c.Current.CPULimitMilli, c.Proposed.CPULimitMilli, cpu),
				arrow(c.Current.MemRequestBytes, c.Proposed.MemRequestBytes, mem),
				arrow(c.Current.MemLimitBytes, c.Proposed.MemLimitBytes, mem),
				r.Confidence)
		}
	}

	fmt.Fprintf(&b, "\n## Observed usage (window %s)\n\n", window(g))
	b.WriteString("| Workload | Container | CPU p50 / p95 / p99 / peak | Memory p50 / p99 / peak | CPU throttled | OOM restarts | Coverage | Headroom CPU / memory |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|\n")
	headroom := "-"
	if a.Policy != (schema.Policy{}) {
		headroom = fmt.Sprintf("+%.0f%% / +%.0f%%", a.Policy.CPUHeadroomPct, a.Policy.MemHeadroomPct)
	}
	for _, r := range g.Recs {
		for _, c := range r.Containers {
			if c.Current == c.Proposed {
				continue
			}
			u := c.Usage
			fmt.Fprintf(&b, "| %s/%s | %s | %s / %s / %s / %s | %s / %s / %s | %.1f%% | %d | %.0f%% | %s |\n",
				r.Workload.Namespace, r.Workload.Name, c.Container,
				cpu(u.CPUP50Milli), cpu(u.CPUP95Milli), cpu(u.CPUP99Milli), cpu(u.CPUMaxMilli),
				mem(u.MemP50Bytes), mem(u.MemP99Bytes), mem(u.MemMaxBytes),
				u.CPUThrottlePct*100, u.OOMKills, u.DataCoverage*100, headroom)
		}
	}

	b.WriteString("\n## Why\n\n")
	for _, r := range g.Recs {
		fmt.Fprintf(&b, "**%s** (estimated requested-resource saving $%.2f/month, confidence %s)\n", r.Workload, r.MonthlySavings, r.Confidence)
		if len(r.ConfidenceReasons) > 0 {
			fmt.Fprintf(&b, "- Confidence %s: %s\n", r.Confidence, strings.Join(r.ConfidenceReasons, "; "))
		}
		for _, c := range r.Containers {
			for _, reason := range c.Reasons {
				fmt.Fprintf(&b, "- `%s` %s\n", c.Container, reason)
			}
		}
		b.WriteString("\n")
	}

	writeReceipts(&b, g)
	b.WriteString("## Pricing assumptions\n\n")
	writePricing(&b, a.Pricing)
	for _, g := range a.MetricGaps {
		fmt.Fprintf(&b, "- Metrics: %s.\n", g)
	}
	b.WriteString("- Cost = requests × replicas × 730 h/month × unit price. It is not usage and not your bill.\n\n")

	fmt.Fprintf(&b, "## Risk and rollback\n\n- Usage window: %s; memory is never set below its observed peak; reductions are capped per PR.\n- Rollback: revert this PR — your GitOps tool will resync the previous values.\n- Validation: trikor rendered the change before and after and confirmed only these `resources` fields changed.\n\n",
		window(g))
	fmt.Fprintf(&b, "## How the file was found\n\nStrategy: `%s` → `%s` (%s)\n\n", g.Loc.Strategy, g.Loc.FilePath, g.Loc.Format)
	if c := g.Loc.Chart; c != nil && c.RepoURL != "" {
		fmt.Fprintf(&b, "Remote chart: `%s` %s from %s (downloaded because helm.pullRemoteCharts is on, to find and validate the values key)\n\n", c.Name, c.Version, c.RepoURL)
	}
	b.WriteString("_Generated by [trikor](https://github.com/trikorai/trikor). Numbers come from a deterministic algorithm, not an LLM._\n\n")
	b.WriteString(Marker(id) + "\n")
	return b.String()
}

func writePricing(b *strings.Builder, p schema.Pricing) {
	if p.Source == "" {
		b.WriteString("- Prices: not recorded for this PR.\n")
		return
	}
	fmt.Fprintf(b, "- Prices: %s.\n", p.Source)
	blend := fmt.Sprintf("$%.4f/core-hour, $%.4f/GiB-hour", p.ClusterCPUCoreHourUSD, p.ClusterMemGiBHourUSD)
	if p.PerWorkloadNodeBlend {
		fmt.Fprintf(b, "- Each workload is priced at the capacity-weighted blend of the nodes its pods run on (cluster blend: %s).\n", blend)
	} else {
		fmt.Fprintf(b, "- Every workload is priced at the cluster-wide capacity-weighted blend: %s.\n", blend)
	}
	if len(p.UnpricedInstanceTypes) > 0 {
		fmt.Fprintf(b, "- Unpriced instance types, priced at the default family: %s.\n", strings.Join(p.UnpricedInstanceTypes, ", "))
	}
	for _, r := range p.Regions {
		fmt.Fprintf(b, "- Price region: %s.\n", r)
	}
}

// cents formats a signed monthly amount with cents.
func cents(v float64) string {
	if v < 0 {
		return fmt.Sprintf("-$%.2f", -v)
	}
	return fmt.Sprintf("+$%.2f", v)
}

func window(g Group) string {
	for _, r := range g.Recs {
		for _, c := range r.Containers {
			if d := c.Usage.Window; d > 0 {
				if d%(24*60*60*1e9) == 0 {
					return fmt.Sprintf("%dd", d/(24*60*60*1e9))
				}
				return d.String()
			}
		}
	}
	return "unknown"
}

func arrow(cur, prop int64, f func(int64) string) string {
	if cur == prop {
		return f(cur)
	}
	return f(cur) + " → **" + f(prop) + "**"
}

func cpu(m int64) string {
	if m == 0 {
		return "-"
	}
	return fmt.Sprintf("%dm", m)
}

func mem(b int64) string {
	if b == 0 {
		return "-"
	}
	return fmt.Sprintf("%dMi", (b+(1<<20)-1)>>20)
}

// writeQoS warns, before the changes, when proposed requests change a pod's QoS class.
func writeQoS(b *strings.Builder, g Group) {
	var rows []string
	for _, r := range g.Recs {
		if r.QoSChange != "" {
			rows = append(rows, fmt.Sprintf("| %s/%s | %s |", r.Workload.Namespace, r.Workload.Name, r.QoSChange))
		}
	}
	if len(rows) == 0 {
		return
	}
	b.WriteString("## ⚠ QoS change\n\n")
	// Prose is wrapped at ~80 columns so the body also reads well in a terminal (GitHub joins
	// the lines of a paragraph, so the rendered PR is unchanged).
	b.WriteString("This PR proposes requests for containers that had none\n(`policy.missingRequests: propose`), which changes the pods' QoS class:\n\n")
	b.WriteString("| Workload | QoS class |\n|---|---|\n" + strings.Join(rows, "\n") + "\n\n")
	b.WriteString("What changes: the scheduler reserves these requests, so new pods may stay Pending\nif no node has room for them; under node pressure these pods are no longer the first\nto be evicted. Check the requests against your nodes' free capacity before merging.\n\n")
}

// freed totals the nodes credited to a change and their list price (priced: every freed node).
func freed(c *domain.Consolidation) (n int, usd float64, priced bool) {
	priced = true
	for _, p := range c.Pools {
		n += len(p.FreedNodes)
		usd += p.MonthlyNodeUSD
		priced = priced && (p.Priced || len(p.FreedNodes) == 0)
	}
	return n, usd, priced
}

func nodeCount(n int) string {
	if n == 1 {
		return "**1** node"
	}
	return fmt.Sprintf("**%d** nodes", n)
}

// writeNodesRow ends the summary table. Without an estimate it keeps the original row.
func writeNodesRow(b *strings.Builder, c *domain.Consolidation) {
	switch {
	case c == nil:
		b.WriteString("| Reclaimable / verified infrastructure savings | unavailable (no billing data) |\n\n")
		return
	case !c.Available:
		fmt.Fprintf(b, "| Nodes freed (estimate) | unavailable: %s |\n", c.Reason)
	default:
		n, usd, priced := freed(c)
		price := ""
		if n > 0 && priced {
			price = ", ~" + usd2(usd) + "/month list price"
		}
		fmt.Fprintf(b, "| Nodes freed (estimate) | %s (this PR alone)%s |\n", nodeCount(n), price)
	}
	b.WriteString("| Verified infrastructure savings | unavailable (no billing data) |\n\n")
}

func usd2(v float64) string { return fmt.Sprintf("$%.2f", v) }

// writeNodes is the per-pool estimate: this PR alone, and all current recommendations together.
func writeNodes(b *strings.Builder, g Group) {
	c := g.Nodes
	if c == nil || !c.Available {
		return
	}
	b.WriteString("## Nodes (estimate)\n\n")
	b.WriteString("| Pool | Nodes | Freeable today | After this PR | Freed | List price |\n|---|---|---|---|---|---|\n")
	for _, p := range c.Pools {
		names, price := "–", "–"
		if len(p.FreedNodes) > 0 {
			names = "`" + strings.Join(p.FreedNodes, "`, `") + "`"
			price = "unpriced"
			if p.Priced {
				price = usd2(p.MonthlyNodeUSD) + "/month"
			}
		}
		fmt.Fprintf(b, "| %s | %d | %d | %d | %s | %s |\n", p.Pool, p.Nodes, p.FreeableBefore, p.FreeableAfter, names, price)
	}
	b.WriteString("\n")
	alone, _, _ := freed(c)
	if all := g.NodesAll; all != nil && all.Available && !samePools(c, all) {
		n, usd, priced := freed(all)
		var where []string
		for _, p := range all.Pools {
			if len(p.FreedNodes) > 0 {
				where = append(where, fmt.Sprintf("`%s` (%s)", p.Pool, strings.Join(p.FreedNodes, ", ")))
			}
		}
		line := fmt.Sprintf("Together with all current recommendations: %s", nodeCount(n))
		if len(where) > 0 {
			line += " in " + strings.Join(where, ", ")
		}
		if n > 0 && priced {
			line += ", ~" + usd2(usd) + "/month list price"
		}
		b.WriteString(line + ".\n\n")
	}
	if alone == 0 {
		b.WriteString("This PR alone frees no whole node: it leaves slack on the nodes its pods run on. Combining it with other recommendations in the same pool may be needed to free one.\n\n")
	}
	b.WriteString("Only nodes that become freeable are counted (after − before): a node that is already freeable today is kept by something this estimate cannot see. Your autoscaler (Cluster Autoscaler, Karpenter) or you decide whether a node is removed; trikor never drains nodes.\n\n")
	for _, a := range c.Assumptions {
		fmt.Fprintf(b, "- %s\n", a)
	}
	if len(c.Assumptions) > 0 {
		b.WriteString("\n")
	}
}

func samePools(a, b *domain.Consolidation) bool {
	if len(a.Pools) != len(b.Pools) {
		return false
	}
	for i := range a.Pools {
		if a.Pools[i].FreeableAfter != b.Pools[i].FreeableAfter || !slices.Equal(a.Pools[i].FreedNodes, b.Pools[i].FreedNodes) {
			return false
		}
	}
	return true
}

// guardText says in words what each receipt guard did.
var guardText = map[string]string{
	"max_reduction_per_pr":          "capped at the per-PR reduction limit, maxReductionPerPR",
	"min_change":                    "change too small to propose, minChangePct",
	"min_value":                     "raised to the policy minimum",
	"throttled_no_reduction":        "not reduced: CPU throttled",
	"oom_never_reduced":             "not reduced: OOM-killed in the window",
	"hpa_memory_no_reduction":       "not reduced: an HPA scales on memory",
	"throttle_unknown_no_reduction": "not reduced: Prometheus has no CPU throttling metrics",
	"oom_unknown_no_reduction":      "not reduced: Prometheus has no OOM-kill metrics",
}

func guardNote(guards []string) string {
	var gs []string
	for _, g := range guards {
		gs = append(gs, cmp.Or(guardText[g], g))
	}
	if len(gs) == 0 {
		return ""
	}
	return " (" + strings.Join(gs, "; ") + ")"
}

// writeReceipts explains each changed value from its receipt, collapsed.
func writeReceipts(b *strings.Builder, g Group) {
	var lines []string
	for _, r := range g.Recs {
		for _, c := range r.Containers {
			rc := c.Receipt
			if rc == nil || c.Current == c.Proposed {
				continue
			}
			who := r.Workload.Name + "/" + c.Container
			req := func(what string, v domain.ValueReceipt, f func(int64) string) {
				factor := " × " + strconv.FormatFloat(1+v.Headroom, 'f', -1, 64)
				if strings.Contains(v.Basis, "×") {
					factor = "" // the basis states its own factor (oom: peak × 1.3)
				}
				lines = append(lines, fmt.Sprintf("- `%s` %s: %s %s%s → %s; proposed %s", who, what, v.Basis, f(v.Observed), factor, f(v.Target), f(v.Proposed))+guardNote(v.Guards))
			}
			lim := func(what string, l domain.LimitReceipt, f func(int64) string) {
				switch l.Outcome {
				case "none":
				case "removed":
					lines = append(lines, fmt.Sprintf("- `%s` %s: %s → removed", who, what, l.Rule))
				case "kept":
					lines = append(lines, fmt.Sprintf("- `%s` %s: %s → kept at %s", who, what, l.Rule, f(l.Proposed))+guardNote(l.Guards))
				default:
					lines = append(lines, fmt.Sprintf("- `%s` %s: %s → %s to %s", who, what, l.Rule, l.Outcome, f(l.Proposed))+guardNote(l.Guards))
				}
			}
			req("CPU request", rc.CPURequest, cpu)
			req("memory request", rc.MemRequest, mem)
			lim("CPU limit", rc.CPULimit, cpu)
			lim("memory limit", rc.MemLimit, mem)
		}
	}
	if len(lines) == 0 {
		return
	}
	b.WriteString("<details><summary>How these numbers were computed</summary>\n\n")
	b.WriteString(strings.Join(lines, "\n"))
	b.WriteString("\n\nEach value is observed usage (per basis) × (1 + headroom), rounded; the notes name each safety rule that changed it.\n\n</details>\n\n")
}
