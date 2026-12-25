// Package guard is `trikor check`: a CI guardrail that compares the CPU and memory requests
// declared in manifests against a baseline and applies the .trikor.yaml rules. It needs no
// cluster and no network. It is deterministic: costs come from recommender.MonthlyRequestCost at
// static rates, and the result is the versioned schema.Check document.
package guard

import (
	"cmp"
	"fmt"
	"math"
	"slices"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/schema"
)

// Severities. Off disables a rule.
const (
	Error = "error"
	Warn  = "warn"
	Off   = "off"
)

// Rule names, as reported in findings.
const (
	RuleCostIncrease           = "cost-increase"
	RuleBudgetExceeded         = "budget-exceeded"
	RuleWorkloadBudgetExceeded = "workload-budget-exceeded"
	RuleMissingRequests        = "missing-requests"
	RuleMissingMemoryLimit     = "missing-memory-limit"
	RuleMissingCPULimit        = "missing-cpu-limit"
	RuleInvalidResources       = "invalid-resources"
)

// Rules are the configurable severities (error|warn|off).
type Rules struct {
	CostIncrease, MissingRequests, MissingMemoryLimit, MissingCPULimit string
}

// Options configure a check.
type Options struct {
	Rates          recommender.Rates
	PricingSource  string
	DaemonSetNodes int
	// Budgets in USD/month; nil = none. Exceeding one is always an error.
	MaxMonthlyIncrease, MaxWorkloadMonthlyIncrease *float64
	Rules                                          Rules
	FailOn                                         string // error | warn | none
	// Base names the baseline (a git ref or a file). "" = snapshot mode: there is no baseline,
	// every workload is checked and none counts as an increase.
	Base string
	// BaseCommit is the merge base used with a git ref, for the report.
	BaseCommit string
}

const costBasis = "declared requests × replicas × 730 h/month × unit price; not usage and not your bill"

// Run checks head against base (ignored in snapshot mode) and returns the report.
func Run(base, head []File, o Options) schema.Check {
	if o.DaemonSetNodes < 1 {
		o.DaemonSetNodes = 1
	}
	snapshot := o.Base == ""
	headWs, skips := parseSide(head, o.DaemonSetNodes)
	var baseWs []workload
	if !snapshot {
		var baseSkips []skipped
		baseWs, baseSkips = parseSide(base, o.DaemonSetNodes)
		for _, s := range baseSkips {
			skips = append(skips, skipped{s.file, "(base) " + s.reason})
		}
	}
	doc := schema.Check{
		Schema: schema.CheckV1, FailOn: o.FailOn, Base: o.Base, BaseCommit: o.BaseCommit, Mode: "diff",
		Pricing: schema.CheckPricing{
			Source: o.PricingSource, CPUCoreHourUSD: o.Rates.CPUCoreHour, MemGiBHourUSD: o.Rates.MemGiBHour,
			DaemonSetNodes: o.DaemonSetNodes, Basis: costBasis,
		},
		Budget:       schema.CheckBudget{MaxMonthlyIncreaseUSD: o.MaxMonthlyIncrease, MaxWorkloadMonthlyIncreaseUSD: o.MaxWorkloadMonthlyIncrease},
		Findings:     []schema.Finding{},
		Workloads:    []schema.CheckResult{},
		SkippedFiles: []schema.Skipped{},
	}
	if snapshot {
		doc.Mode = "snapshot"
	}
	for _, s := range skips {
		doc.SkippedFiles = append(doc.SkippedFiles, schema.Skipped{File: s.file, Reason: s.reason})
	}

	for _, p := range pair(baseWs, headWs) {
		res, ok := compare(p.before, p.after, snapshot, o)
		if !ok {
			continue // unchanged
		}
		doc.Workloads = append(doc.Workloads, res)
		s := &doc.Summary
		s.Workloads++
		switch res.Status {
		case "added":
			s.Added++
		case "changed":
			s.Changed++
		case "removed":
			s.Removed++
		}
		s.MonthlyCostChangeUSD = cents(s.MonthlyCostChangeUSD + res.MonthlyCostChangeUSD)
		s.CPURequestChangeMillicores += res.CPURequestChangeMillicores
		s.MemoryRequestChangeBytes += res.MemoryRequestChangeBytes
		if p.after != nil {
			doc.Findings = append(doc.Findings, workloadFindings(*p.after, res, snapshot, o)...)
		}
	}
	if b := o.MaxMonthlyIncrease; b != nil && !snapshot && doc.Summary.MonthlyCostChangeUSD > *b {
		doc.Findings = append(doc.Findings, schema.Finding{
			Rule: RuleBudgetExceeded, Severity: Error,
			Message: fmt.Sprintf("net requested-resource cost change %s/month exceeds check.maxMonthlyIncrease $%.2f", usd(doc.Summary.MonthlyCostChangeUSD), *b),
		})
	}
	sortFindings(doc.Findings)
	for _, f := range doc.Findings {
		if f.Severity == Error {
			doc.Summary.Errors++
		} else {
			doc.Summary.Warnings++
		}
	}
	doc.Result = "pass"
	if failed(doc.Summary, o.FailOn) {
		doc.Result = "fail"
	}
	return doc
}

func failed(s schema.CheckSummary, failOn string) bool {
	switch failOn {
	case "none":
		return false
	case Warn:
		return s.Errors+s.Warnings > 0
	default:
		return s.Errors > 0
	}
}

type pairing struct{ before, after *workload }

// pair matches workloads across the two sides by kind/namespace/name. A name declared in
// several files on one side (one manifest per environment) is matched per file as well; a
// name in one file per side is the same workload even if the file moved.
func pair(base, head []workload) []pairing {
	dup := map[string]bool{}
	for _, side := range [][]workload{base, head} {
		files := map[string]string{}
		for _, w := range side {
			k := w.ref.String()
			if f, ok := files[k]; ok && f != w.file {
				dup[k] = true
			}
			files[k] = w.file
		}
	}
	key := func(w workload) string {
		k := w.ref.String()
		if dup[k] {
			return k + "@" + w.file
		}
		return k
	}
	byKey := map[string]*pairing{}
	var keys []string
	add := func(ws []workload, after bool) {
		for i := range ws {
			k := key(ws[i])
			p := byKey[k]
			if p == nil {
				p = &pairing{}
				byKey[k] = p
				keys = append(keys, k)
			}
			if after {
				p.after = &ws[i]
			} else {
				p.before = &ws[i]
			}
		}
	}
	add(base, false)
	add(head, true)
	slices.Sort(keys)
	out := make([]pairing, 0, len(keys))
	for _, k := range keys {
		out = append(out, *byKey[k])
	}
	return out
}

// compare builds a workload's result; ok is false when nothing changed (diff mode).
func compare(before, after *workload, snapshot bool, o Options) (schema.CheckResult, bool) {
	cur := after
	if cur == nil {
		cur = before
	}
	res := schema.CheckResult{
		Workload: schema.Workload{Namespace: cur.ref.Namespace, Kind: string(cur.ref.Kind), Name: cur.ref.Name},
		File:     cur.file, Line: cur.line, CostEstimated: !cur.transient, Notes: append([]string{}, cur.notes...),
	}
	switch {
	case snapshot:
		res.Status = "present"
	case before == nil:
		res.Status = "added"
	case after == nil:
		res.Status = "removed"
	case same(*before, *after):
		return res, false
	default:
		res.Status = "changed"
	}
	if before != nil && !snapshot {
		res.Before = footprint(*before, o.Rates)
	}
	if after != nil {
		res.After = footprint(*after, o.Rates)
	}
	if snapshot {
		return res, true // no baseline: nothing is a change
	}
	var b, a schema.Footprint
	if res.Before != nil {
		b = *res.Before
	}
	if res.After != nil {
		a = *res.After
	}
	res.CPURequestChangeMillicores = totalCPU(a) - totalCPU(b)
	res.MemoryRequestChangeBytes = totalMem(a) - totalMem(b)
	if res.CostEstimated {
		res.MonthlyCostChangeUSD = cents(a.MonthlyCostUSD - b.MonthlyCostUSD)
	} else {
		res.CPURequestChangeMillicores, res.MemoryRequestChangeBytes = 0, 0 // short-lived pods: no totals
	}
	return res, true
}

func same(a, b workload) bool {
	return a.replicas == b.replicas && a.perNode == b.perNode && a.transient == b.transient &&
		slices.EqualFunc(a.containers, b.containers, func(x, y container) bool { return x.name == y.name && x.res == y.res })
}

func footprint(w workload, r recommender.Rates) *schema.Footprint {
	f := &schema.Footprint{Replicas: w.replicas, Containers: make([]schema.CheckContainer, 0, len(w.containers))}
	res := make([]domain.Resources, 0, len(w.containers))
	for _, c := range w.containers {
		res = append(res, c.res)
		f.Containers = append(f.Containers, schema.CheckContainer{Name: c.name, Resources: schema.Resources{
			CPURequestMillicores: c.res.CPURequestMilli, CPULimitMillicores: c.res.CPULimitMilli,
			MemoryRequestBytes: c.res.MemRequestBytes, MemoryLimitBytes: c.res.MemLimitBytes,
		}})
	}
	if !w.transient {
		f.MonthlyCostUSD = cents(recommender.MonthlyRequestCost(res, w.replicas, r))
	}
	return f
}

func totalCPU(f schema.Footprint) int64 {
	var t int64
	for _, c := range f.Containers {
		t += c.Resources.CPURequestMillicores
	}
	return t * int64(f.Replicas)
}

func totalMem(f schema.Footprint) int64 {
	var t int64
	for _, c := range f.Containers {
		t += c.Resources.MemoryRequestBytes
	}
	return t * int64(f.Replicas)
}

// workloadFindings applies the per-workload rules to the after side.
func workloadFindings(w workload, res schema.CheckResult, snapshot bool, o Options) []schema.Finding {
	var out []schema.Finding
	ref := &schema.Workload{Namespace: w.ref.Namespace, Kind: string(w.ref.Kind), Name: w.ref.Name}
	add := func(rule, sev, container string, line int, format string, args ...any) {
		if sev == Off || sev == "" {
			return
		}
		out = append(out, schema.Finding{Rule: rule, Severity: sev, Message: fmt.Sprintf(format, args...), Workload: ref, Container: container, File: w.file, Line: line})
	}
	for _, c := range w.containers {
		if len(c.invalid) > 0 {
			add(RuleInvalidResources, Error, c.name, c.line, "container %q: invalid quantity %v", c.name, c.invalid)
		}
		var missing []string
		if c.res.CPURequestMilli == 0 {
			missing = append(missing, "cpu")
		}
		if c.res.MemRequestBytes == 0 {
			missing = append(missing, "memory")
		}
		if len(missing) > 0 {
			add(RuleMissingRequests, o.Rules.MissingRequests, c.name, c.line, "container %q has no %s request: it can be scheduled anywhere and is first to be evicted", c.name, join(missing))
		}
		if c.res.MemLimitBytes == 0 {
			add(RuleMissingMemoryLimit, o.Rules.MissingMemoryLimit, c.name, c.line, "container %q has no memory limit: it can use all of a node's memory", c.name)
		}
		if c.res.CPULimitMilli == 0 {
			add(RuleMissingCPULimit, o.Rules.MissingCPULimit, c.name, c.line, "container %q has no CPU limit", c.name)
		}
	}
	if snapshot || !res.CostEstimated {
		return out
	}
	if d := res.MonthlyCostChangeUSD; d >= 0.005 {
		add(RuleCostIncrease, o.Rules.CostIncrease, "", w.line, "requested-resource cost %s/month (estimate): %s CPU, %s memory across %d replica(s)",
			usd(d), cpuQty(res.CPURequestChangeMillicores), memQty(res.MemoryRequestChangeBytes), w.replicas)
	}
	if b := o.MaxWorkloadMonthlyIncrease; b != nil && res.MonthlyCostChangeUSD > *b {
		add(RuleWorkloadBudgetExceeded, Error, "", w.line, "requested-resource cost change %s/month exceeds check.maxWorkloadMonthlyIncrease $%.2f",
			usd(res.MonthlyCostChangeUSD), *b)
	}
	return out
}

// sortFindings: errors first, then by file, line and rule, so output is stable.
func sortFindings(fs []schema.Finding) {
	slices.SortStableFunc(fs, func(a, b schema.Finding) int {
		if a.Severity != b.Severity {
			if a.Severity == Error {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Rule, b.Rule), cmp.Compare(a.Container, b.Container))
	})
}

func join(s []string) string {
	if len(s) == 2 {
		return s[0] + " or " + s[1]
	}
	return s[0]
}

// cents rounds a dollar amount to whole cents, so the JSON, the messages and the budget
// comparisons all see the same figure.
func cents(v float64) float64 { return math.Round(v*100) / 100 }

// usd formats a signed amount with cents ("+$12.40", "-$3.00").
func usd(v float64) string {
	if v < 0 {
		return fmt.Sprintf("-$%.2f", -v)
	}
	return fmt.Sprintf("+$%.2f", v)
}

func cpuQty(m int64) string { return fmt.Sprintf("%+dm", m) }

func memQty(b int64) string {
	sign := "+"
	if b < 0 {
		sign, b = "-", -b
	}
	return fmt.Sprintf("%s%dMi", sign, (b+(1<<20)-1)>>20)
}
