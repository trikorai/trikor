package recommender

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// SkipAnnotation opts a workload out of recommendations when set to "true".
const SkipAnnotation = "trikor.io/skip"

// Policy holds every tunable of the algorithm (docs/architecture.md §8).
type Policy struct {
	CPUPercentile     int     // 50, 95, or 99
	CPUHeadroom       float64 // e.g. 0.15 = +15%
	MemHeadroom       float64
	MaxReductionPerPR float64 // e.g. 0.5 = never cut a value by more than half in one PR
	MinCoverage       float64 // skip if any container has less data than this fraction
	CPULimits         string  // keep-ratio | remove | match-request
	MinMonthlySaving  float64 // USD; reductions saving less are skipped
	MinChangePct      float64 // reductions smaller than this fraction are dropped as noise
	ThrottleThreshold float64 // CPU throttling above this never reduces CPU
	// ThrottleUnknown: Prometheus has no CPU throttling metrics at all (a collector may drop
	// them), so no container's throttling is known: each counts as throttled (fails closed).
	ThrottleUnknown bool
	// OOMUnknown: Prometheus has no OOM-kill metrics (kube-state-metrics' restarts or last
	// termination reason), so memory requests and limits are never reduced (fails closed).
	OOMUnknown    bool
	MinCPUMilli   int64
	RoundCPUMilli int64
	MinMemBytes   int64
	RoundMemBytes int64
	ReportOnly    bool   // compute and report, never open a PR (e.g. the gpu profile)
	Profile       string // applied profile names, set by Profiles.PolicyFor ("stateful+jvm")
	// MissingRequests: "propose" suggests requests for containers that have none (no request and
	// no limit for that resource); anything else (default "leave") keeps them as they are.
	MissingRequests string
	// Now and Window drive the age guard: skip workloads created less than Window before Now.
	// Either zero disables it. Set once per scan by the caller, so results stay deterministic.
	Now    time.Time
	Window time.Duration
}

// DefaultPolicy returns the documented defaults.
func DefaultPolicy() Policy {
	return Policy{
		CPUPercentile:     95,
		CPUHeadroom:       0.15,
		MemHeadroom:       0.20,
		MaxReductionPerPR: 0.5,
		MinCoverage:       0.8,
		CPULimits:         "keep-ratio",
		MinMonthlySaving:  5,
		MinChangePct:      0.10,
		ThrottleThreshold: 0.05,
		MinCPUMilli:       10,
		RoundCPUMilli:     5,
		MinMemBytes:       32 << 20,
		RoundMemBytes:     8 << 20,
	}
}

// Rates is the unit price used for savings.
type Rates struct {
	CPUCoreHour float64
	MemGiBHour  float64
}

const (
	oomMemFactor        = 1.3  // after an OOM kill, memory goes to max observed × 1.3
	throttleLimitFactor = 1.25 // throttled containers get limit = max(limit, CPU max) × 1.25
	peakLimitFactor     = 1.25 // match-request: the request must cover the 5-minute CPU peak × this
	highCoverage        = 0.95
)

// containerOutcome is a ContainerRec plus the flags that drive confidence and filters.
type containerOutcome struct {
	rec       domain.ContainerRec
	increase  bool // any request goes up (safety or under-provisioning)
	throttled bool
	oom       bool
	jvmMem    bool // JVM container whose memory changes
	// proposedMissing: a request was proposed where none existed (policy.missingRequests).
	proposedMissing bool
	// missingLeft: a request is missing and policy.missingRequests left it alone.
	missingLeft bool
	admitted    domain.Resources            // what the running pod got (LimitRange defaults); 0 = unknown
	limitGuards struct{ cpu, mem []string } // guards that changed each limit, for the receipt
}

// transientKinds run pods for part of the window only: report-only in v0.1, no cost estimate.
func transient(k domain.WorkloadKind) bool { return k == domain.CronJob || k == domain.Job }

// memoryScaled reports whether an autoscaler adds replicas on memory utilization; lowering
// memory requests would then raise utilization and scale the workload out.
func memoryScaled(w domain.Workload) bool {
	return (w.HPA.Enabled && w.HPA.MemTargetPct != nil) || (w.KEDA != nil && slices.Contains(w.KEDA.Triggers, "memory"))
}

// externalTriggers returns KEDA trigger types that are not cpu/memory (not modeled).
func externalTriggers(k *domain.KEDAInfo) []string {
	if k == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(k.Triggers), func(t string) bool { return t == "cpu" || t == "memory" })
}

// Recommend computes the recommendation for one workload. It is pure and deterministic.
// usage is keyed by container name.
func Recommend(w domain.Workload, usage map[string]domain.UsageStats, p Policy, r Rates) domain.Recommendation {
	skip := func(rejections []string) domain.Recommendation {
		return domain.Recommendation{Workload: w.Ref, Skipped: true, SkipReason: domain.SkipReason(rejections[0]), Rejections: rejections}
	}
	if rj := workloadRejections(w, p); len(rj) > 0 {
		return skip(rj)
	}
	outs, rj := containerOutcomes(w, usage, p)
	if len(rj) > 0 {
		return skip(rj)
	}

	rec := domain.Recommendation{Workload: w.Ref}
	changed, increase := false, false
	for _, o := range outs {
		rec.Containers = append(rec.Containers, o.rec)
		changed = changed || o.rec.Proposed != o.rec.Current
		increase = increase || o.increase
	}
	if !changed {
		return skip([]string{unchangedReason(outs, p)})
	}
	annotate(&rec, w, p, outs)
	rec.Confidence, rec.ConfidenceReasons = confidence(w, outs)

	first := &rec.Containers[0]
	if transient(w.Ref.Kind) {
		// Pods run only part of the window: requests × replicas × 730 h would overstate the cost.
		first.Reasons = append(first.Reasons, "cost: not estimated for CronJobs/Jobs (pods are short-lived)")
		rec.ReportOnly = "CronJobs and Jobs are report-only in v0.1"
		return rec
	}

	oldReplicas, newReplicas, hpaReason := hpaReplicas(w, outs, p)
	if hpaReason != "" {
		first.Reasons = append(first.Reasons, hpaReason)
	}
	rec.MonthlySavings = monthlyCost(outs, oldReplicas, r, false) - monthlyCost(outs, newReplicas, r, true)
	rec.CPURequestChangeMilli, rec.MemRequestChangeBytes = requestChange(outs, oldReplicas, newReplicas)
	if rj := savingRejections(w, rec.MonthlySavings, increase, p); len(rj) > 0 {
		return skip(rj)
	}
	if p.ReportOnly {
		rec.ReportOnly = fmt.Sprintf("policy profile %s is report-only", p.Profile)
	}
	return rec
}

// workloadRejections are the reasons to skip the workload before reading any usage. The opt-out
// annotation is the only reason given when set; an empty workload is checked last.
func workloadRejections(w domain.Workload, p Policy) []string {
	if w.Annotations[SkipAnnotation] == "true" {
		return []string{fmt.Sprintf("opted out via annotation %s", SkipAnnotation)}
	}
	var rj []string
	for _, gap := range w.DetectionGaps {
		rj = append(rj, fmt.Sprintf("autoscaler not checked or not modeled: %s", gap))
	}
	if young, age := tooYoung(w, p); young {
		rj = append(rj, fmt.Sprintf("workload is younger than the usage window: created %s ago, window %s", shortDuration(age), shortDuration(p.Window)))
	}
	if v := w.VPA; v != nil && v.UpdateMode != "Off" {
		rj = append(rj, fmt.Sprintf("VerticalPodAutoscaler %s (updateMode %s) manages this workload's requests; trikor never fights it (set updateMode: Off to get recommendations)", v.Name, v.UpdateMode))
	}
	if len(rj) > 0 {
		return rj
	}
	if len(w.Containers) == 0 {
		return []string{"no containers"}
	}
	return nil
}

// containerOutcomes recommends every container with enough usage data; any container without
// it rejects the workload (every such container is named).
func containerOutcomes(w domain.Workload, usage map[string]domain.UsageStats, p Policy) ([]containerOutcome, []string) {
	var outs []containerOutcome
	var rj []string
	for _, c := range w.Containers {
		u, ok := usage[c.Name]
		switch {
		case !ok:
			rj = append(rj, fmt.Sprintf("no usage data for container %q", c.Name))
		case math.IsNaN(u.DataCoverage):
			rj = append(rj, fmt.Sprintf("not enough data: container %q has no data coverage, need %.0f%%", c.Name, p.MinCoverage*100))
		case u.DataCoverage < p.MinCoverage:
			rj = append(rj, fmt.Sprintf("not enough data: container %q has %.0f%% coverage, need %.0f%%", c.Name, u.DataCoverage*100, p.MinCoverage*100))
		default:
			outs = append(outs, recommendContainer(c, u, p, w))
		}
	}
	return outs, rj
}

// unchangedReason says why nothing changes: requests left alone by policy, or nothing to gain.
func unchangedReason(outs []containerOutcome, p Policy) string {
	for _, o := range outs {
		if o.missingLeft {
			return "no requests set; trikor leaves them alone unless policy.missingRequests is propose"
		}
	}
	return fmt.Sprintf("no meaningful change (already right-sized or within %.0f%%)", p.MinChangePct*100)
}

// annotate adds the workload-level notes: policy profile, a VPA in Off mode, and a QoS change.
func annotate(rec *domain.Recommendation, w domain.Workload, p Policy, outs []containerOutcome) {
	first := &rec.Containers[0]
	if p.Profile != "" {
		first.Reasons = append(first.Reasons, "policy profile: "+p.Profile)
	}
	if v := w.VPA; v != nil {
		first.Reasons = append(first.Reasons, fmt.Sprintf("vpa: %s in Off mode (recommendations only) — no conflict", v.Name))
	}
	rec.QoSChange = qosChange(outs)
	if rec.QoSChange == "" {
		return
	}
	for i := range outs {
		if outs[i].proposedMissing {
			rec.Containers[i].Reasons = append(rec.Containers[i].Reasons, fmt.Sprintf(
				"qos: %s — the scheduler now reserves these requests (pods may stay Pending on full nodes) and the pod is no longer first to be evicted", rec.QoSChange))
			return
		}
	}
}

// savingRejections: a reduction must save something (an autoscaler can eat it by scaling out)
// and clear the minimum; increases (safety, under-provisioning) are never held back by cost.
func savingRejections(w domain.Workload, saving float64, increase bool, p Policy) []string {
	var rj []string
	if (w.HPA.Enabled || w.KEDA != nil) && !increase && saving <= 0 {
		rj = append(rj, "HPA would scale out — no net saving")
	}
	if !increase && saving < p.MinMonthlySaving {
		rj = append(rj, fmt.Sprintf("saving $%.2f/month is below the $%.2f minimum", saving, p.MinMonthlySaving))
	}
	return rj
}

// requestChange is the total request change across replicas, with the same replica model as
// the savings: proposed × newR − current × oldR, summed over containers.
func requestChange(outs []containerOutcome, oldR, newR int32) (cpuMilli, memBytes int64) {
	for _, o := range outs {
		prop, cur := effective(o.rec.Proposed, o.admitted), effective(o.rec.Current, o.admitted)
		cpuMilli += prop.CPURequestMilli*int64(newR) - cur.CPURequestMilli*int64(oldR)
		memBytes += prop.MemRequestBytes*int64(newR) - cur.MemRequestBytes*int64(oldR)
	}
	return cpuMilli, memBytes
}

func recommendContainer(c domain.Container, u domain.UsageStats, p Policy, w domain.Workload) containerOutcome {
	cur := c.Current
	o := containerOutcome{
		admitted: c.PodRequests,
		rec:      domain.ContainerRec{Container: c.Name, Current: cur, Proposed: cur, Usage: u, Receipt: &domain.Receipt{}},
		// Written as !(x <= t) so a NaN throttle fraction counts as throttled (fail closed).
		throttled: !(u.CPUThrottlePct <= p.ThrottleThreshold) || p.ThrottleUnknown,
		oom:       u.OOMKills > 0,
	}
	o.recommendCPU(u, p)
	o.recommendMemory(u, p, w)
	prop := o.rec.Proposed
	o.finishReceipt(p)
	// Adding a CPU limit where none existed (match-request) is a constraint, not an increase.
	o.increase = prop.CPURequestMilli > cur.CPURequestMilli || prop.MemRequestBytes > cur.MemRequestBytes ||
		(cur.CPULimitMilli > 0 && prop.CPULimitMilli > cur.CPULimitMilli)
	o.jvmMem = c.IsJVM && (prop.MemRequestBytes != cur.MemRequestBytes || prop.MemLimitBytes != cur.MemLimitBytes)
	if o.jvmMem {
		o.addReason("jvm: heap flag (-Xmx / MaxRAMPercentage) may also need changing")
	}
	return o
}

func (o *containerOutcome) addReason(format string, args ...any) {
	o.rec.Reasons = append(o.rec.Reasons, fmt.Sprintf(format, args...))
}

func (o *containerOutcome) recommendCPU(u domain.UsageStats, p Policy) {
	cur := o.rec.Current
	prop := &o.rec.Proposed
	if cur.CPURequestMilli == 0 {
		o.missingCPU(u, p)
		return
	}

	stat, label := cpuStat(u, p.CPUPercentile)
	target := max(p.MinCPUMilli, roundUp(ceilMul(stat, 1+p.CPUHeadroom), p.RoundCPUMilli))
	rc := &o.rec.Receipt.CPURequest
	*rc = domain.ValueReceipt{Basis: label, Observed: stat, Headroom: p.CPUHeadroom, Target: target}
	if target == p.MinCPUMilli && roundUp(ceilMul(stat, 1+p.CPUHeadroom), p.RoundCPUMilli) < p.MinCPUMilli {
		rc.Guards = append(rc.Guards, "min_value")
	}
	if o.throttled && target < cur.CPURequestMilli {
		target = cur.CPURequestMilli
		switch {
		case p.ThrottleUnknown:
			rc.Guards = append(rc.Guards, "throttle_unknown_no_reduction")
			o.addReason("cpu: throttling metrics missing from Prometheus (container_cpu_cfs_*; treated as throttled) — request not reduced")
		case math.IsNaN(u.CPUThrottlePct):
			rc.Guards = append(rc.Guards, "throttled_no_reduction")
			o.addReason("cpu: throttling data unavailable (treated as throttled) — request not reduced")
		default:
			rc.Guards = append(rc.Guards, "throttled_no_reduction")
			o.addReason("cpu: throttled %.1f%% of periods (> %.0f%%) — request not reduced", u.CPUThrottlePct*100, p.ThrottleThreshold*100)
		}
	} else {
		o.addReason("cpu: %s %s, +%.0f%% headroom → %s (was %s)", label, fmtCPU(stat), p.CPUHeadroom*100, fmtCPU(target), fmtCPU(cur.CPURequestMilli))
	}
	prop.CPURequestMilli = o.limitStep("cpu request", cur.CPURequestMilli, target, p, p.RoundCPUMilli, fmtCPU, &rc.Guards)

	if cur.CPULimitMilli == 0 && p.CPULimits != "match-request" {
		return
	}
	if cur.CPULimitMilli == 0 && o.throttled {
		// Throttled with no limit in Git (a LimitRange may set one on the pods): a new limit at
		// the request would throttle it harder.
		o.addReason("cpu limit: not added (throttled; policy cpuLimits=match-request would add one at the request)")
		return
	}
	if o.throttled && cur.CPULimitMilli > 0 && p.CPULimits != "remove" {
		// Throttled: the request is not reduced and the limit is only raised (below); the policy's
		// own limit rule would be overridden at once, so it is not applied or reported. (remove
		// still removes the limit, which ends the throttling.)
		prop.CPULimitMilli = cur.CPULimitMilli
	} else if done := o.cpuLimitByPolicy(u, p); done {
		return
	}
	// Raised only on measured throttling: with the metrics missing it is a guess, and a guess
	// keeps the limit as it is rather than changing it.
	if o.throttled && !p.ThrottleUnknown && cur.CPULimitMilli > 0 {
		raised := roundUp(ceilMul(max(cur.CPULimitMilli, u.CPUMaxMilli), throttleLimitFactor), p.RoundCPUMilli)
		if raised > prop.CPULimitMilli {
			prop.CPULimitMilli = raised
			o.addReason("cpu limit: throttled — raised to %s (was %s)", fmtCPU(raised), fmtCPU(cur.CPULimitMilli))
		}
	}
	if cur.CPULimitMilli > 0 {
		prop.CPULimitMilli = o.limitStep("cpu limit", cur.CPULimitMilli, prop.CPULimitMilli, p, p.RoundCPUMilli, fmtCPU, &o.limitGuards.cpu)
	}
}

// cpuLimitByPolicy applies policy.cpuLimits (for remove, also when throttled). done means the
// limit is final: removed, or not added.
func (o *containerOutcome) cpuLimitByPolicy(u domain.UsageStats, p Policy) (done bool) {
	cur := o.rec.Current
	prop := &o.rec.Proposed
	switch p.CPULimits {
	case "remove":
		prop.CPULimitMilli = 0
		if cur.CPULimitMilli > 0 {
			o.addReason("cpu limit: removed (policy cpuLimits=remove)")
		}
		return true
	case "match-request":
		// A limit at the request is safe only if the request covers the busiest 5 minutes with
		// margin; otherwise the limit stays (or is not added): it would throttle the peak.
		peakNeed := roundUp(ceilMul(u.CPUMaxMilli, peakLimitFactor), p.RoundCPUMilli)
		switch {
		case u.CPUMaxMilli > 0 && prop.CPURequestMilli >= peakNeed:
			prop.CPULimitMilli = prop.CPURequestMilli
			if prop.CPULimitMilli != cur.CPULimitMilli {
				o.addReason("cpu limit: set to the request (policy cpuLimits=match-request) → %s", fmtCPU(prop.CPULimitMilli))
			}
		default:
			why := fmt.Sprintf("the busiest 5 minutes (%s) × %.2f is above the request, so a limit at the request would throttle", fmtCPU(u.CPUMaxMilli), peakLimitFactor)
			if u.CPUMaxMilli <= 0 {
				why = "no CPU peak data in the window, so a limit at the request cannot be shown safe"
			}
			if cur.CPULimitMilli == 0 {
				o.addReason("cpu limit: not added — %s", why)
				return true
			}
			prop.CPULimitMilli = max(cur.CPULimitMilli, prop.CPURequestMilli)
			o.addReason("cpu limit: kept at %s — %s", fmtCPU(prop.CPULimitMilli), why)
		}
	default: // keep-ratio
		ratio := float64(cur.CPULimitMilli) / float64(cur.CPURequestMilli)
		byRatio := roundUp(ceilMul(prop.CPURequestMilli, ratio), p.RoundCPUMilli)
		if byRatio >= cur.CPULimitMilli {
			prop.CPULimitMilli = byRatio
			if prop.CPULimitMilli != cur.CPULimitMilli {
				o.addReason("cpu limit: keeps the %.1f× limit/request ratio → %s (was %s)", ratio, fmtCPU(prop.CPULimitMilli), fmtCPU(cur.CPULimitMilli))
			}
		} else {
			// Never lowered: cost counts requests, and 5-minute averages cannot show that
			// sub-second bursts fit under a lower limit.
			prop.CPULimitMilli = cur.CPULimitMilli
			o.addReason("cpu limit: kept at %s — a lower CPU limit saves nothing (cost counts requests) and 5-minute usage cannot show it is safe", fmtCPU(cur.CPULimitMilli))
		}
	}
	return false
}

func (o *containerOutcome) recommendMemory(u domain.UsageStats, p Policy, w domain.Workload) {
	cur := o.rec.Current
	prop := &o.rec.Proposed
	if cur.MemRequestBytes == 0 {
		o.missingMemory(u, p)
		return
	}

	var target int64
	rc := &o.rec.Receipt.MemRequest
	if o.oom {
		formula := roundUp(ceilMul(u.MemMaxBytes, oomMemFactor), p.RoundMemBytes)
		*rc = domain.ValueReceipt{Basis: fmt.Sprintf("oom: peak × %.1f", oomMemFactor), Observed: u.MemMaxBytes, Headroom: oomMemFactor - 1, Target: formula}
		if formula < cur.MemRequestBytes {
			rc.Guards = append(rc.Guards, "oom_never_reduced")
		}
		target = max(cur.MemRequestBytes, formula)
		o.addReason("memory: %d restart(s) in window, at least one OOMKilled — max %s × %.1f → %s, never reduced (was %s)",
			u.OOMKills, fmtMem(u.MemMaxBytes), oomMemFactor, fmtMem(target), fmtMem(cur.MemRequestBytes))
	} else {
		peak := max(u.MemP99Bytes, u.MemMaxBytes) // never below the max observed working set
		target = max(p.MinMemBytes, roundUp(ceilMul(peak, 1+p.MemHeadroom), p.RoundMemBytes))
		*rc = domain.ValueReceipt{Basis: "max(p99, peak)", Observed: peak, Headroom: p.MemHeadroom, Target: target}
		o.addReason("memory: p99 %s, max %s, +%.0f%% headroom → %s (was %s)",
			fmtMem(u.MemP99Bytes), fmtMem(u.MemMaxBytes), p.MemHeadroom*100, fmtMem(target), fmtMem(cur.MemRequestBytes))
	}
	if p.OOMUnknown && target < cur.MemRequestBytes {
		rc.Guards = append(rc.Guards, "oom_unknown_no_reduction")
		target = cur.MemRequestBytes
		o.addReason("memory: OOM-kill metrics missing from Prometheus (kube-state-metrics) — request and limit not reduced")
	}
	scaled := memoryScaled(w)
	if scaled && target < cur.MemRequestBytes {
		rc.Guards = append(rc.Guards, "hpa_memory_no_reduction")
		target = cur.MemRequestBytes
		o.addReason("memory: HPA scales on memory utilization (target %s) — request not reduced", memTarget(w))
	}
	prop.MemRequestBytes = o.limitStep("memory request", cur.MemRequestBytes, target, p, p.RoundMemBytes, fmtMem, &rc.Guards)

	// Memory limit = request (guaranteed memory), but only where a limit already exists,
	// and never cut by more than the step cap. After an OOM kill the limit is never reduced:
	// the sampled max can miss the spike that hit it. Nor when the request is raised: usage
	// outgrew the request, so the headroom above it is kept for this PR.
	switch {
	case cur.MemLimitBytes == 0:
	case o.oom, scaled, p.OOMUnknown:
		prop.MemLimitBytes = max(cur.MemLimitBytes, prop.MemRequestBytes)
	case prop.MemRequestBytes > cur.MemRequestBytes:
		prop.MemLimitBytes = max(cur.MemLimitBytes, prop.MemRequestBytes)
		if prop.MemLimitBytes == cur.MemLimitBytes {
			o.addReason("memory limit: request raised, limit kept at %s", fmtMem(cur.MemLimitBytes))
		}
	default:
		prop.MemLimitBytes = max(prop.MemRequestBytes, o.limitStep("memory limit", cur.MemLimitBytes, prop.MemRequestBytes, p, p.RoundMemBytes, fmtMem, &o.limitGuards.mem))
	}
	if cur.MemLimitBytes > 0 && prop.MemLimitBytes != cur.MemLimitBytes && prop.MemLimitBytes == prop.MemRequestBytes {
		o.addReason("memory limit: matches the request → %s (was %s)", fmtMem(prop.MemLimitBytes), fmtMem(cur.MemLimitBytes))
	}
}

// limitStep applies the per-PR reduction cap and the noise filter to one value.
// Increases pass through unchanged.
// guards (may be nil) records which guard changed the value, for the receipt.
func (o *containerOutcome) limitStep(what string, cur, target int64, p Policy, round int64, format func(int64) string, guards *[]string) int64 {
	guard := func(g string) {
		if guards != nil {
			*guards = append(*guards, g)
		}
	}
	if target >= cur {
		return target
	}
	if float64(cur-target) < float64(cur)*p.MinChangePct {
		guard("min_change")
		return cur // < MinChangePct reduction: not worth a reviewer's time
	}
	floor := roundUp(ceilMul(cur, 1-p.MaxReductionPerPR), round)
	if floor >= cur {
		guard("max_reduction_per_pr")
		return cur // rounding the floor up reached the current value: no reduction allowed this PR
	}
	if target < floor {
		guard("max_reduction_per_pr")
		o.addReason("%s: capped at -%.0f%% per PR → %s (target %s in a later PR)", what, p.MaxReductionPerPR*100, format(floor), format(target))
		return floor
	}
	return target
}

// hpaReplicas models how an HPA reacts to new requests: for each utilization target (CPU,
// memory) the steady state is ceil(total usage / (request × target)), the HPA runs at the
// largest, clamped to [min, max]. KEDA external triggers (and HPAs on custom metrics only) are
// not modeled: both counts stay at the current replicas, with a reason.
func hpaReplicas(w domain.Workload, outs []containerOutcome, p Policy) (oldR, newR int32, reason string) {
	oldR, newR = w.Replicas, w.Replicas
	if ext := externalTriggers(w.KEDA); len(ext) > 0 {
		return oldR, newR, fmt.Sprintf("keda: ScaledObject %s scales on external triggers (%s); replica changes are not modeled", w.KEDA.Name, strings.Join(ext, ", "))
	}
	if !w.HPA.Enabled {
		return oldR, newR, ""
	}
	cpuT, memT := targetFrac(w.HPA.CPUTargetPct), targetFrac(w.HPA.MemTargetPct)
	if cpuT == 0 && memT == 0 {
		return oldR, newR, "hpa: scales on custom or external metrics; replica changes are not modeled"
	}
	t := sumPod(outs, p)
	if cpuT > 0 {
		var done bool
		if cpuT, newR, reason, done = undefinedCPU(w, outs, t, memT); done {
			return oldR, newR, reason
		}
	}
	if cpuT == 0 || t.oldCPU == 0 || t.newCPU == 0 {
		cpuT = 0 // no CPU target, or no CPU request: utilization is undefined
	}
	if memT == 0 || t.oldMem == 0 || t.newMem == 0 {
		memT = 0
	}
	if (cpuT == 0 || t.oldCPU == t.newCPU) && (memT == 0 || t.oldMem == t.newMem) {
		return oldR, newR, "" // nothing the HPA scales on changes
	}
	oldR = hpaSteady(w, cpuT, memT, t.cpuUse, t.memUse, t.oldCPU, t.oldMem)
	newR = hpaSteady(w, cpuT, memT, t.cpuUse, t.memUse, t.newCPU, t.newMem)
	return oldR, newR, fmt.Sprintf("hpa: %s → expected replicas %d → %d", strings.Join(hpaTargets(w, cpuT, memT), ", "), oldR, newR)
}

// podTotals sums usage and requests over a pod's containers (the HPA's per-pod view).
type podTotals struct{ cpuUse, memUse, oldCPU, newCPU, oldMem, newMem int64 }

func sumPod(outs []containerOutcome, p Policy) podTotals {
	var t podTotals
	for _, o := range outs {
		stat, _ := cpuStat(o.rec.Usage, p.CPUPercentile)
		t.cpuUse += stat
		t.memUse += o.rec.Usage.MemP95Bytes
		t.oldCPU, t.newCPU = t.oldCPU+o.rec.Current.CPURequestMilli, t.newCPU+o.rec.Proposed.CPURequestMilli
		t.oldMem, t.newMem = t.oldMem+o.rec.Current.MemRequestBytes, t.newMem+o.rec.Proposed.MemRequestBytes
	}
	return t
}

// undefinedCPU handles a CPU target while a container has no CPU request today: Kubernetes
// computes CPU utilization only when every container has one (the admitted one counts:
// LimitRange defaults), otherwise the HPA does not act on CPU. done means the model's answer
// is final (newR, reason); otherwise cpuT is what the model continues with.
func undefinedCPU(w domain.Workload, outs []containerOutcome, t podTotals, memT float64) (cpuT float64, newR int32, reason string, done bool) {
	cpuT, newR = targetFrac(w.HPA.CPUTargetPct), w.Replicas
	oldMissing := missingCPURequest(outs, false)
	if oldMissing == "" {
		return cpuT, newR, "", false
	}
	if missingCPURequest(outs, true) == "" {
		// Proposed requests switch the HPA on: today's replicas are what it runs at now.
		newR = hpaSteady(w, cpuT, 0, t.cpuUse, t.memUse, t.newCPU, t.newMem)
		return cpuT, newR, fmt.Sprintf("hpa: the proposed CPU request for container %q makes CPU utilization defined: the HPA starts scaling on CPU (target %d%%) → expected replicas %d → %d", oldMissing, *w.HPA.CPUTargetPct, w.Replicas, newR), true
	}
	if memT == 0 {
		return cpuT, newR, fmt.Sprintf("hpa: CPU utilization is undefined (container %q has no CPU request), so the HPA does not scale on CPU; replicas stay %d", oldMissing, w.Replicas), true
	}
	return 0, newR, "", false
}

func hpaTargets(w domain.Workload, cpuT, memT float64) []string {
	var targets []string
	if cpuT > 0 {
		targets = append(targets, fmt.Sprintf("CPU target %d%%", *w.HPA.CPUTargetPct))
	}
	if memT > 0 {
		targets = append(targets, fmt.Sprintf("memory target %d%%", *w.HPA.MemTargetPct))
	}
	return targets
}

// hpaSteady is the HPA's steady state for per-pod requests: for each target,
// ceil(total usage / (request × target)), the largest of them, clamped to [min, max].
func hpaSteady(w domain.Workload, cpuT, memT float64, cpuUse, memUse, cpuReq, memReq int64) int32 {
	pods := float64(max(1, w.Replicas))
	var n int32 = 1
	if cpuT > 0 && cpuReq > 0 {
		n = max(n, int32(math.Ceil(float64(cpuUse)*pods/(float64(cpuReq)*cpuT))))
	}
	if memT > 0 && memReq > 0 {
		n = max(n, int32(math.Ceil(float64(memUse)*pods/(float64(memReq)*memT))))
	}
	return min(max(n, w.HPA.MinReplicas), max(w.HPA.MaxReplicas, w.HPA.MinReplicas, 1))
}

// missingCPURequest names the first container without a CPU request today (or, with proposed,
// after the change), counting what the running pod was admitted with; "" when all have one.
func missingCPURequest(outs []containerOutcome, proposed bool) string {
	for _, o := range outs {
		req := o.rec.Current.CPURequestMilli
		if proposed {
			req = o.rec.Proposed.CPURequestMilli
		}
		if req == 0 && o.admitted.CPURequestMilli == 0 {
			return o.rec.Container
		}
	}
	return ""
}

func targetFrac(pct *int32) float64 {
	if pct == nil || *pct <= 0 {
		return 0
	}
	return float64(*pct) / 100
}

func memTarget(w domain.Workload) string {
	if w.HPA.MemTargetPct != nil {
		return fmt.Sprintf("%d%%", *w.HPA.MemTargetPct)
	}
	return "KEDA memory trigger"
}

// monthlyCost is the request cost of all containers (current or proposed) × replicas × 730h.
func monthlyCost(outs []containerOutcome, replicas int32, r Rates, proposed bool) float64 {
	res := make([]domain.Resources, 0, len(outs))
	for _, o := range outs {
		if proposed {
			res = append(res, effective(o.rec.Proposed, o.admitted))
		} else {
			res = append(res, effective(o.rec.Current, o.admitted))
		}
	}
	return MonthlyRequestCost(res, replicas, r)
}

// effective is what a container reserves: the declared values, and for any value the manifest
// leaves unset, what the running pod was admitted with (LimitRange defaults).
func effective(declared, admitted domain.Resources) domain.Resources {
	fill := func(v, a int64) int64 {
		if v == 0 {
			return a
		}
		return v
	}
	return domain.Resources{
		CPURequestMilli: fill(declared.CPURequestMilli, admitted.CPURequestMilli),
		CPULimitMilli:   fill(declared.CPULimitMilli, admitted.CPULimitMilli),
		MemRequestBytes: fill(declared.MemRequestBytes, admitted.MemRequestBytes),
		MemLimitBytes:   fill(declared.MemLimitBytes, admitted.MemLimitBytes),
	}
}

// qosChange compares the pod's QoS class before and after ("" when it does not change).
func qosChange(outs []containerOutcome) string {
	before, after := make([]domain.Resources, 0, len(outs)), make([]domain.Resources, 0, len(outs))
	for _, o := range outs {
		before = append(before, effective(o.rec.Current, o.admitted))
		after = append(after, effective(o.rec.Proposed, o.admitted))
	}
	if b, a := qosClass(before), qosClass(after); b != a {
		return b + " → " + a
	}
	return ""
}

// qosClass is Kubernetes' pod QoS class for these containers: BestEffort with no request or
// limit anywhere, Guaranteed when every container's cpu and memory requests equal their limits
// (an unset request defaults to its limit), else Burstable.
func qosClass(cs []domain.Resources) string {
	set, guaranteed := false, true
	for _, r := range cs {
		set = set || r.CPURequestMilli != 0 || r.CPULimitMilli != 0 || r.MemRequestBytes != 0 || r.MemLimitBytes != 0
		cpuReq, memReq := cmp.Or(r.CPURequestMilli, r.CPULimitMilli), cmp.Or(r.MemRequestBytes, r.MemLimitBytes)
		if r.CPULimitMilli == 0 || r.MemLimitBytes == 0 || cpuReq != r.CPULimitMilli || memReq != r.MemLimitBytes {
			guaranteed = false
		}
	}
	switch {
	case !set:
		return "BestEffort"
	case guaranteed:
		return "Guaranteed"
	default:
		return "Burstable"
	}
}

// missingCPU handles a container without a CPU request. A limit alone makes Kubernetes use the
// limit as the request, so such containers are never touched (an explicit lower request could
// change the pod's QoS class). Otherwise a request is proposed only when the policy says so,
// and never with a limit.
func (o *containerOutcome) missingCPU(u domain.UsageStats, p Policy) {
	cur := o.rec.Current
	switch {
	case cur.CPULimitMilli > 0:
		o.addReason("cpu: no request but a limit of %s: Kubernetes uses the limit as the request — left unchanged", fmtCPU(cur.CPULimitMilli))
		return
	case p.MissingRequests != "propose":
		o.missingLeft = true
		o.addReason("cpu: no request set — left unchanged (policy.missingRequests: propose suggests one)")
		return
	}
	stat, label := cpuStat(u, p.CPUPercentile)
	target := max(p.MinCPUMilli, roundUp(ceilMul(stat, 1+p.CPUHeadroom), p.RoundCPUMilli))
	o.rec.Proposed.CPURequestMilli = target
	o.proposedMissing = true
	o.addReason("cpu: no request set — proposing %s (%s %s, +%.0f%% headroom); no limit is added", fmtCPU(target), label, fmtCPU(stat), p.CPUHeadroom*100)
	if a := o.admitted.CPURequestMilli; a > 0 {
		o.addReason("cpu: LimitRange default currently applies: %s (as admitted on the running pod)", fmtCPU(a))
	}
}

// missingMemory is missingCPU for memory; the target never goes below the observed peak.
func (o *containerOutcome) missingMemory(u domain.UsageStats, p Policy) {
	cur := o.rec.Current
	switch {
	case cur.MemLimitBytes > 0:
		o.addReason("memory: no request but a limit of %s: Kubernetes uses the limit as the request — left unchanged", fmtMem(cur.MemLimitBytes))
		return
	case p.MissingRequests != "propose":
		o.missingLeft = true
		o.addReason("memory: no request set — left unchanged (policy.missingRequests: propose suggests one)")
		return
	}
	var target int64
	if o.oom {
		target = max(p.MinMemBytes, roundUp(ceilMul(u.MemMaxBytes, oomMemFactor), p.RoundMemBytes))
		o.addReason("memory: no request set and OOMKilled in the window — proposing max %s × %.1f → %s; no limit is added", fmtMem(u.MemMaxBytes), oomMemFactor, fmtMem(target))
	} else {
		peak := max(u.MemP99Bytes, u.MemMaxBytes)
		target = max(p.MinMemBytes, roundUp(ceilMul(peak, 1+p.MemHeadroom), p.RoundMemBytes))
		o.addReason("memory: no request set — proposing %s (p99 %s, max %s, +%.0f%% headroom); no limit is added", fmtMem(target), fmtMem(u.MemP99Bytes), fmtMem(u.MemMaxBytes), p.MemHeadroom*100)
	}
	o.rec.Proposed.MemRequestBytes = target
	o.proposedMissing = true
	if a := o.admitted.MemRequestBytes; a > 0 {
		o.addReason("memory: LimitRange default currently applies: %s (as admitted on the running pod)", fmtMem(a))
	}
}

// MonthlyRequestCost is the cost of the CPU and memory requests of one pod's containers ×
// replicas × 730 h/month at rates r. It is the one cost formula: the recommender and
// `trikor check` both use it. Limits are not counted.
//
// The float64(...) conversions are deliberate: Go may fuse x*y+z into one FMA instruction (arm64
// does), which rounds differently, so two "identical" costs could differ in the last bit (a
// saving of -2e-17 instead of 0) and results could differ between amd64 and arm64. An explicit
// conversion forces each product to be rounded on its own, so the numbers are reproducible.
func MonthlyRequestCost(containers []domain.Resources, replicas int32, r Rates) float64 {
	var perPod float64
	for _, res := range containers {
		cpu := float64(float64(res.CPURequestMilli) / 1000 * r.CPUCoreHour)
		mem := float64(float64(res.MemRequestBytes) / bytesPerGiB * r.MemGiBHour)
		perPod = float64(perPod + cpu + mem)
	}
	return float64(perPod * float64(replicas) * hoursPerMonth)
}

// confidence: High = no caveats; Medium = one; Low = two or more (§8.8). Each caveat kind counts
// once and is named in the returned reasons (first container that has it).
func confidence(w domain.Workload, outs []containerOutcome) (domain.Confidence, []string) {
	var reasons []string
	switch {
	case w.KEDA != nil:
		reasons = append(reasons, fmt.Sprintf("KEDA ScaledObject %s (triggers: %s) scales this workload: the replica count may change after the PR", w.KEDA.Name, strings.Join(w.KEDA.Triggers, ", ")))
	case w.HPA.Enabled:
		reasons = append(reasons, "HPA scales this workload: the replica count may change after the PR")
	}
	first := func(has func(o containerOutcome) bool, reason func(o containerOutcome) string) {
		for _, o := range outs {
			if has(o) {
				reasons = append(reasons, reason(o))
				return
			}
		}
	}
	lowest := -1
	for i, o := range outs {
		if o.rec.Usage.DataCoverage < highCoverage && (lowest < 0 || o.rec.Usage.DataCoverage < outs[lowest].rec.Usage.DataCoverage) {
			lowest = i
		}
	}
	if lowest >= 0 {
		o := outs[lowest]
		reasons = append(reasons, fmt.Sprintf("data coverage %.0f%% (< %.0f%%) for container %q", o.rec.Usage.DataCoverage*100, highCoverage*100, o.rec.Container))
	}
	first(func(o containerOutcome) bool { return o.oom }, func(o containerOutcome) string {
		return fmt.Sprintf("container %q was OOMKilled in the window: its memory is not reduced", o.rec.Container)
	})
	first(func(o containerOutcome) bool { return o.throttled }, func(o containerOutcome) string {
		if math.IsNaN(o.rec.Usage.CPUThrottlePct) {
			return fmt.Sprintf("container %q CPU throttling data unavailable (treated as throttled): its CPU request is not reduced", o.rec.Container)
		}
		return fmt.Sprintf("container %q CPU throttled %.1f%% of periods: its CPU request is not reduced", o.rec.Container, o.rec.Usage.CPUThrottlePct*100)
	})
	first(func(o containerOutcome) bool { return o.proposedMissing }, func(o containerOutcome) string {
		return fmt.Sprintf("container %q had no requests: trikor proposes some (policy.missingRequests: propose)", o.rec.Container)
	})
	first(func(o containerOutcome) bool { return o.jvmMem }, func(o containerOutcome) string {
		return fmt.Sprintf("container %q is a JVM: its heap flags may also need changing", o.rec.Container)
	})
	switch len(reasons) {
	case 0:
		return domain.High, nil
	case 1:
		return domain.Medium, reasons
	default:
		return domain.Low, reasons
	}
}

func cpuStat(u domain.UsageStats, percentile int) (int64, string) {
	switch percentile {
	case 50:
		return u.CPUP50Milli, "p50"
	case 99:
		return u.CPUP99Milli, "p99"
	default:
		return u.CPUP95Milli, "p95"
	}
}

func roundUp(v, step int64) int64 {
	if step <= 1 {
		return v
	}
	return (v + step - 1) / step * step
}

// ceilMul returns ceil(v × f) using integer math on f rounded to 1e-6, so results are
// exact and reproducible (float64 would turn 320Mi × 1.2 into 402653184.00000006).
// Safe for v up to ~9 TB.
func ceilMul(v int64, f float64) int64 {
	const scale = 1_000_000
	m := int64(math.Round(f * scale))
	return (v*m + scale - 1) / scale
}

func fmtCPU(m int64) string { return fmt.Sprintf("%dm", m) }

func fmtMem(b int64) string { return fmt.Sprintf("%dMi", (b+(1<<20)-1)>>20) }

// tooYoung: a workload created less than one window ago has no full window of history, so its
// percentiles describe only part of its life (e.g. no weekly peak yet). Unknown creation time
// (zero CreatedAt) or an unset Now/Window disables the guard.
func tooYoung(w domain.Workload, p Policy) (bool, time.Duration) {
	if w.CreatedAt.IsZero() || p.Now.IsZero() || p.Window <= 0 {
		return false, 0
	}
	age := p.Now.Sub(w.CreatedAt)
	return age < p.Window, age
}

// shortDuration renders whole days and hours ("3d", "1d12h", "6h"), or minutes under an hour.
func shortDuration(d time.Duration) string {
	switch {
	case d < 0:
		return "0m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	days, hours := int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour)
	if hours == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd%dh", days, hours)
}

// finishReceipt records the final values and each limit's outcome.
func (o *containerOutcome) finishReceipt(p Policy) {
	rc, cur, prop := o.rec.Receipt, o.rec.Current, o.rec.Proposed
	for _, v := range []*domain.ValueReceipt{&rc.CPURequest, &rc.MemRequest} {
		if v.Basis == "" {
			v.Basis = "no current request"
		}
	}
	rc.CPURequest.Proposed, rc.MemRequest.Proposed = prop.CPURequestMilli, prop.MemRequestBytes
	rc.CPULimit = domain.LimitReceipt{Rule: p.CPULimits, Outcome: limitOutcome(cur.CPULimitMilli, prop.CPULimitMilli), Proposed: prop.CPULimitMilli, Guards: o.limitGuards.cpu}
	rc.MemLimit = domain.LimitReceipt{Rule: "equal-to-request", Outcome: limitOutcome(cur.MemLimitBytes, prop.MemLimitBytes), Proposed: prop.MemLimitBytes, Guards: o.limitGuards.mem}
}

func limitOutcome(cur, prop int64) string {
	switch {
	case cur == 0 && prop == 0:
		return "none"
	case cur == 0:
		return "added"
	case prop == 0:
		return "removed"
	case prop > cur:
		return "raised"
	case prop < cur:
		return "lowered"
	default:
		return "kept"
	}
}
