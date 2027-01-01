// Package verify is `trikor verify`: it compares the baseline a trikor PR recorded with the
// live cluster after the merge, and reports whether the change is deployed and whether
// anything regressed (OOM kills, CPU throttling, restarts). It is pure: the CLI reads the
// cluster and Prometheus (read-only) and passes the values in. It never changes anything; a
// regression produces a suggested rollback, applied only through a Git PR.
package verify

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/schema"
)

// Workload statuses.
const (
	Verified         = "verified"
	Regressed        = "regressed"
	NotDeployed      = "not-deployed"
	Drifted          = "drifted"
	Missing          = "missing"
	InsufficientData = "insufficient-data"
)

// Rules.
const (
	RuleOOMKill            = "oom-kill"
	RuleCPUThrottling      = "cpu-throttling"
	RuleRestarts           = "restarts"
	RuleMemoryAboveRequest = "memory-above-request"
	RuleMemoryNearLimit    = "memory-near-limit"
	RuleCPUAboveRequest    = "cpu-above-request"
)

// MemoryNearLimitRatio is the share of the memory limit at or above which a peak is a risk.
const MemoryNearLimitRatio = 0.9

// Live is one workload as it is now.
type Live struct {
	Replicas   int32
	Rates      recommender.Rates
	Containers map[string]LiveContainer
	// The workload's own policy thresholds (its profile); 0 = Options' value.
	MinCoverage, ThrottleThreshold float64
}

// LiveContainer is a container's live requests/limits and its usage over the window.
type LiveContainer struct {
	Resources domain.Resources
	Usage     domain.UsageStats
}

// Options are the thresholds and the window.
type Options struct {
	Window            time.Duration
	WindowNotes       []string
	MinCoverage       float64
	ThrottleThreshold float64
	Now               time.Time
	// Unobserved names what Prometheus cannot show (its metrics are missing, e.g. OOM kills): a
	// change is then never called verified, though an observed regression still counts.
	Unobserved []string
}

const costBasis = "(before − live requests) × live replicas × 730 h/month × today's unit price; not usage and not your bill"

// Evaluate checks every baseline workload against live (missing from live = not found).
func Evaluate(b schema.Baseline, live map[schema.Workload]Live, o Options) schema.Verification {
	v := schema.Verification{
		Schema: schema.VerificationV1, BaselineID: b.ID, RecordedAt: b.RecordedAt,
		CheckedAt: o.Now.UTC().Format(time.RFC3339), Window: o.Window.String(),
		WindowNotes:               append([]string{}, o.WindowNotes...),
		Thresholds:                schema.VerifyThresholds{MinCoverage: o.MinCoverage, ThrottleThreshold: o.ThrottleThreshold, MemoryNearLimitRatio: MemoryNearLimitRatio},
		Requested:                 schema.RequestedVerification{Kind: "estimate", Basis: costBasis},
		ReclaimableInfrastructure: schema.Availability{Reason: "no billing or node-consolidation data: lower requests free capacity, and the bill changes only when nodes are removed"},
		VerifiedBilling:           schema.Availability{Reason: "no billing data"},
		Workloads:                 make([]schema.VerifiedWorkload, 0, len(b.Workloads)),
	}
	var saving, recorded float64
	for _, bw := range b.Workloads {
		recorded += bw.EstimatedMonthlySavingUSD
		l, found := live[bw.Workload]
		w := evaluate(bw, l, found, o)
		v.Workloads = append(v.Workloads, w)
		count(&v.Counts, w.Status)
		if !found {
			continue
		}
		r := v.Requested
		for _, c := range bw.Containers {
			lc, ok := l.Containers[c.Name]
			if !ok {
				continue
			}
			n := int64(l.Replicas)
			r.ExpectedCPUChangeMillicores += (c.Expected.CPURequestMillicores - c.Before.CPURequestMillicores) * n
			r.ExpectedMemoryChangeBytes += (c.Expected.MemoryRequestBytes - c.Before.MemoryRequestBytes) * n
			r.LiveCPUChangeMillicores += (lc.Resources.CPURequestMilli - c.Before.CPURequestMillicores) * n
			r.LiveMemoryChangeBytes += (lc.Resources.MemRequestBytes - c.Before.MemoryRequestBytes) * n
			saving += recommender.MonthlyRequestCost([]domain.Resources{resources(c.Before)}, l.Replicas, l.Rates) -
				recommender.MonthlyRequestCost([]domain.Resources{lc.Resources}, l.Replicas, l.Rates)
		}
		v.Requested = r
	}
	v.Requested.EstimatedMonthlySavingUSD = cents(saving)
	v.Requested.RecordedMonthlySavingUSD = cents(recorded)
	switch c := v.Counts; {
	case c.Regressed > 0:
		v.Result = Regressed
	case c.Verified == len(v.Workloads):
		v.Result = Verified
	default:
		v.Result = "inconclusive"
	}
	return v
}

func count(c *schema.VerifyCounts, status string) {
	switch status {
	case Verified:
		c.Verified++
	case Regressed:
		c.Regressed++
	case NotDeployed:
		c.NotDeployed++
	case Drifted:
		c.Drifted++
	case Missing:
		c.Missing++
	case InsufficientData:
		c.InsufficientData++
	}
}

func evaluate(bw schema.BaselineWorkload, l Live, found bool, o Options) schema.VerifiedWorkload {
	w := schema.VerifiedWorkload{Workload: bw.Workload, Findings: []schema.VerifyFinding{}, Containers: []schema.VerifiedContainer{}}
	if !found {
		w.Status, w.Reason = Missing, "workload not found in the cluster (deleted, renamed, or outside the namespaces read)"
		return w
	}
	w.Replicas = l.Replicas
	deployed, notDeployed, drift := compareLive(&w, bw, l)
	switch {
	case deployed:
	case notDeployed:
		w.Status, w.Reason = NotDeployed, "still the values from before the PR (not merged or synced yet)"
		return w
	default:
		if len(drift) == 0 {
			drift = append(drift, "some containers are updated and others are not")
		}
		w.Status, w.Reason = Drifted, "live values match neither the PR nor the values before it: "+strings.Join(drift, "; ")
		return w
	}

	if l.MinCoverage > 0 {
		o.MinCoverage = l.MinCoverage
	}
	if l.ThrottleThreshold > 0 {
		o.ThrottleThreshold = l.ThrottleThreshold
	}
	lowCoverage := ""
	for _, c := range w.Containers {
		w.Findings = append(w.Findings, findings(c, o)...)
		if lowCoverage == "" {
			lowCoverage = dataGap(c, o.MinCoverage)
		}
	}
	regressed := slices.ContainsFunc(w.Findings, func(f schema.VerifyFinding) bool { return f.Severity == "error" })
	switch {
	case regressed: // an observed OOM kill or throttling counts even with gaps in the data
		w.Status, w.Reason = Regressed, "the change is live and at least one container regressed"
		w.Rollback = rollback(bw)
	case lowCoverage != "":
		w.Status, w.Reason = InsufficientData, lowCoverage+": not enough data to call it verified"
	case len(o.Unobserved) > 0:
		w.Status, w.Reason = InsufficientData, strings.Join(o.Unobserved, "; ")+": a regression there could not be seen, so it is not called verified"
	default:
		w.Status, w.Reason = Verified, "the change is live and no regression was seen in the window"
	}
	return w
}

// compareLive records each container's live values in w and reports whether all of them are the
// PR's (deployed), all are the values before it (notDeployed), and what differs from both.
func compareLive(w *schema.VerifiedWorkload, bw schema.BaselineWorkload, l Live) (deployed, notDeployed bool, drift []string) {
	deployed, notDeployed = true, true
	for _, c := range bw.Containers {
		lc, ok := l.Containers[c.Name]
		if !ok {
			deployed, notDeployed = false, false
			drift = append(drift, fmt.Sprintf("container %q is gone", c.Name))
			continue
		}
		live := schema.ResourcesOf(lc.Resources)
		w.Containers = append(w.Containers, schema.VerifiedContainer{
			Name: c.Name, Before: c.Before, Expected: c.Expected, Live: live,
			UsageBefore: c.Usage, UsageAfter: schema.UsageOf(lc.Usage),
		})
		isExpected, isBefore := live == c.Expected, live == c.Before
		deployed = deployed && isExpected
		notDeployed = notDeployed && isBefore
		if !isExpected && !isBefore {
			drift = append(drift, fmt.Sprintf("container %q has %s (PR expected %s)", c.Name, show(live), show(c.Expected)))
		}
	}
	return deployed, notDeployed, drift
}

// dataGap says why c's usage after the change is not enough to call it verified ("" = enough):
// no throttling data (NaN), no coverage (NaN), or coverage under minCoverage.
func dataGap(c schema.VerifiedContainer, minCoverage float64) string {
	if math.IsNaN(c.UsageAfter.CPUThrottledFraction) {
		return fmt.Sprintf("container %q has no CPU throttling data (NaN)", c.Name)
	}
	switch cov := c.UsageAfter.DataCoverage; {
	case math.IsNaN(cov):
		return fmt.Sprintf("container %q has no data coverage in the window, need %.0f%%", c.Name, minCoverage*100)
	case cov < minCoverage:
		return fmt.Sprintf("container %q has %.0f%% data coverage in the window, need %.0f%%", c.Name, cov*100, minCoverage*100)
	}
	return ""
}

// findings applies the rules to one deployed container.
func findings(c schema.VerifiedContainer, o Options) []schema.VerifyFinding {
	var out []schema.VerifyFinding
	add := func(rule, sev, format string, args ...any) {
		out = append(out, schema.VerifyFinding{Rule: rule, Severity: sev, Container: c.Name, Message: fmt.Sprintf(format, args...)})
	}
	a, b, e := c.UsageAfter, c.UsageBefore, c.Expected
	if a.OOMRestarts > 0 {
		add(RuleOOMKill, "error", "%d restart(s) in the window ended OOMKilled (memory request %s → %s, limit %s → %s; peak %s)",
			a.OOMRestarts, mem(c.Before.MemoryRequestBytes), mem(e.MemoryRequestBytes), mem(c.Before.MemoryLimitBytes), mem(e.MemoryLimitBytes), mem(a.MemoryMaxBytes))
	}
	if a.CPUThrottledFraction > o.ThrottleThreshold && a.CPUThrottledFraction > b.CPUThrottledFraction {
		add(RuleCPUThrottling, "error", "CPU throttled in %.1f%% of periods (was %.1f%%; threshold %.0f%%)",
			a.CPUThrottledFraction*100, b.CPUThrottledFraction*100, o.ThrottleThreshold*100)
	}
	if other := a.Restarts - a.OOMRestarts; other > 0 && perDay(other, a.WindowSeconds) > 2*perDay(b.Restarts-b.OOMRestarts, b.WindowSeconds) {
		add(RuleRestarts, "warn", "%d restart(s) not caused by OOM in the window (%.1f/day; was %.1f/day)",
			other, perDay(other, a.WindowSeconds), perDay(b.Restarts-b.OOMRestarts, b.WindowSeconds))
	}
	if e.MemoryRequestBytes > 0 && a.MemoryMaxBytes > e.MemoryRequestBytes {
		add(RuleMemoryAboveRequest, "warn", "memory peak %s is above the new request %s (more likely to be evicted under node pressure)", mem(a.MemoryMaxBytes), mem(e.MemoryRequestBytes))
	}
	if l := e.MemoryLimitBytes; l > 0 && float64(a.MemoryMaxBytes) >= MemoryNearLimitRatio*float64(l) {
		add(RuleMemoryNearLimit, "warn", "memory peak %s is %.0f%% of the limit %s", mem(a.MemoryMaxBytes), 100*float64(a.MemoryMaxBytes)/float64(l), mem(l))
	}
	if e.CPURequestMillicores > 0 && a.CPUP95Millicores > e.CPURequestMillicores {
		add(RuleCPUAboveRequest, "warn", "CPU p95 %dm is above the new request %dm", a.CPUP95Millicores, e.CPURequestMillicores)
	}
	return out
}

func rollback(bw schema.BaselineWorkload) *schema.Rollback {
	r := &schema.Rollback{
		Advice:     "Revert the PR that made this change (your GitOps tool resyncs the previous values), or run `trikor verify --rollback --repo <gitops repo>` for a validated rollback PR. trikor never changes the cluster.",
		Containers: make([]schema.RollbackContainer, 0, len(bw.Containers)),
	}
	for _, c := range bw.Containers {
		r.Containers = append(r.Containers, schema.RollbackContainer{Name: c.Name, Restore: c.Before})
	}
	return r
}

func perDay(n int, windowSeconds int64) float64 {
	if windowSeconds <= 0 {
		return 0
	}
	return float64(n) / (float64(windowSeconds) / 86400)
}

func resources(r schema.Resources) domain.Resources {
	return domain.Resources{CPURequestMilli: r.CPURequestMillicores, CPULimitMilli: r.CPULimitMillicores, MemRequestBytes: r.MemoryRequestBytes, MemLimitBytes: r.MemoryLimitBytes}
}

func show(r schema.Resources) string {
	return fmt.Sprintf("cpu %s/%s, memory %s/%s", cpu(r.CPURequestMillicores), cpu(r.CPULimitMillicores), mem(r.MemoryRequestBytes), mem(r.MemoryLimitBytes))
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

func cents(v float64) float64 { return math.Round(v*100) / 100 }
