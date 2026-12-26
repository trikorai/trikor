package prflow

import (
	"fmt"
	"strings"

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
	b.WriteString("| Reclaimable / verified infrastructure savings | unavailable (no billing data) |\n\n")
	b.WriteString("Lower requests free cluster capacity; the bill changes only when nodes are removed (by the cluster autoscaler or by you).\n\n")

	writeQoS(&b, g)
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

	b.WriteString("## Pricing assumptions\n\n")
	writePricing(&b, a.Pricing)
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
