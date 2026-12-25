package recommender

import (
	"fmt"
	"math"

	"github.com/gitsize/gitsize/internal/domain"
)

// SkipAnnotation opts a workload out of recommendations when set to "true".
const SkipAnnotation = "gitsize.io/skip"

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
	MinCPUMilli       int64
	RoundCPUMilli     int64
	MinMemBytes       int64
	RoundMemBytes     int64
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
	highCoverage        = 0.95
)

// containerOutcome is a ContainerRec plus the flags that drive confidence and filters.
type containerOutcome struct {
	rec       domain.ContainerRec
	increase  bool // any request goes up (safety or under-provisioning)
	throttled bool
	oom       bool
	jvmMem    bool // JVM container whose memory changes
}

// Recommend computes the recommendation for one workload. It is pure and deterministic.
// usage is keyed by container name.
func Recommend(w domain.Workload, usage map[string]domain.UsageStats, p Policy, r Rates) domain.Recommendation {
	rec := domain.Recommendation{Workload: w.Ref}
	skip := func(format string, args ...any) domain.Recommendation {
		rec.Skipped = true
		rec.SkipReason = domain.SkipReason(fmt.Sprintf(format, args...))
		rec.Containers = nil
		rec.MonthlySavings = 0
		return rec
	}

	if w.Annotations[SkipAnnotation] == "true" {
		return skip("opted out via annotation %s", SkipAnnotation)
	}
	if len(w.Containers) == 0 {
		return skip("no containers")
	}

	var outs []containerOutcome
	for _, c := range w.Containers {
		u, ok := usage[c.Name]
		if !ok {
			return skip("no usage data for container %q", c.Name)
		}
		if !(u.DataCoverage >= p.MinCoverage) { // also catches NaN
			return skip("not enough data: container %q has %.0f%% coverage, need %.0f%%", c.Name, u.DataCoverage*100, p.MinCoverage*100)
		}
		outs = append(outs, recommendContainer(c, u, p))
	}

	changed, increase := false, false
	for _, o := range outs {
		rec.Containers = append(rec.Containers, o.rec)
		changed = changed || o.rec.Proposed != o.rec.Current
		increase = increase || o.increase
	}
	if !changed {
		return skip("no meaningful change (already right-sized or within %.0f%%)", p.MinChangePct*100)
	}

	oldReplicas, newReplicas, hpaReason := hpaReplicas(w, outs, p)
	if hpaReason != "" {
		rec.Containers[0].Reasons = append(rec.Containers[0].Reasons, hpaReason)
	}
	rec.MonthlySavings = monthlyCost(outs, oldReplicas, r, false) - monthlyCost(outs, newReplicas, r, true)

	if w.HPA.Enabled && !increase && rec.MonthlySavings <= 0 {
		return skip("HPA would scale out — no net saving")
	}
	if !increase && rec.MonthlySavings < p.MinMonthlySaving {
		return skip("saving $%.2f/month is below the $%.2f minimum", rec.MonthlySavings, p.MinMonthlySaving)
	}
	rec.Confidence = confidence(w, outs)
	return rec
}

func recommendContainer(c domain.Container, u domain.UsageStats, p Policy) containerOutcome {
	cur := c.Current
	o := containerOutcome{
		rec:       domain.ContainerRec{Container: c.Name, Current: cur, Proposed: cur, Usage: u},
		throttled: u.CPUThrottlePct > p.ThrottleThreshold,
		oom:       u.OOMKills > 0,
	}
	o.recommendCPU(u, p)
	o.recommendMemory(u, p)
	prop := o.rec.Proposed
	// Adding a CPU limit where none existed (match-request) is a constraint, not an increase.
	o.increase = prop.CPURequestMilli > cur.CPURequestMilli || prop.MemRequestBytes > cur.MemRequestBytes ||
		(cur.CPULimitMilli > 0 && prop.CPULimitMilli > cur.CPULimitMilli)
	o.jvmMem = c.IsJVM && prop.MemRequestBytes != cur.MemRequestBytes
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
		o.addReason("cpu: no request set — left unchanged")
		return
	}

	stat, label := cpuStat(u, p.CPUPercentile)
	target := max(p.MinCPUMilli, roundUp(ceilMul(stat, 1+p.CPUHeadroom), p.RoundCPUMilli))
	if o.throttled && target < cur.CPURequestMilli {
		target = cur.CPURequestMilli
		o.addReason("cpu: throttled %.1f%% of periods (> %.0f%%) — request not reduced", u.CPUThrottlePct*100, p.ThrottleThreshold*100)
	} else {
		o.addReason("cpu: %s %s, +%.0f%% headroom → %s (was %s)", label, fmtCPU(stat), p.CPUHeadroom*100, fmtCPU(target), fmtCPU(cur.CPURequestMilli))
	}
	prop.CPURequestMilli = o.limitStep("cpu request", cur.CPURequestMilli, target, p, p.RoundCPUMilli, fmtCPU)

	if cur.CPULimitMilli == 0 && p.CPULimits != "match-request" {
		return
	}
	switch p.CPULimits {
	case "remove":
		prop.CPULimitMilli = 0
		if cur.CPULimitMilli > 0 {
			o.addReason("cpu limit: removed (policy cpuLimits=remove)")
		}
		return
	case "match-request":
		prop.CPULimitMilli = prop.CPURequestMilli
	default: // keep-ratio
		ratio := float64(cur.CPULimitMilli) / float64(cur.CPURequestMilli)
		prop.CPULimitMilli = roundUp(ceilMul(prop.CPURequestMilli, ratio), p.RoundCPUMilli)
	}
	if o.throttled && cur.CPULimitMilli > 0 {
		raised := roundUp(ceilMul(max(cur.CPULimitMilli, u.CPUMaxMilli), throttleLimitFactor), p.RoundCPUMilli)
		if raised > prop.CPULimitMilli {
			prop.CPULimitMilli = raised
			o.addReason("cpu limit: throttled — raised to %s (was %s)", fmtCPU(raised), fmtCPU(cur.CPULimitMilli))
		}
	}
	if cur.CPULimitMilli > 0 {
		prop.CPULimitMilli = o.limitStep("cpu limit", cur.CPULimitMilli, prop.CPULimitMilli, p, p.RoundCPUMilli, fmtCPU)
	}
}

func (o *containerOutcome) recommendMemory(u domain.UsageStats, p Policy) {
	cur := o.rec.Current
	prop := &o.rec.Proposed
	if cur.MemRequestBytes == 0 {
		o.addReason("memory: no request set — left unchanged")
		return
	}

	var target int64
	if o.oom {
		target = max(cur.MemRequestBytes, roundUp(ceilMul(u.MemMaxBytes, oomMemFactor), p.RoundMemBytes))
		o.addReason("memory: %d restart(s) in window, at least one OOMKilled — max %s × %.1f → %s, never reduced (was %s)",
			u.OOMKills, fmtMem(u.MemMaxBytes), oomMemFactor, fmtMem(target), fmtMem(cur.MemRequestBytes))
	} else {
		peak := max(u.MemP99Bytes, u.MemMaxBytes) // never below the max observed working set
		target = max(p.MinMemBytes, roundUp(ceilMul(peak, 1+p.MemHeadroom), p.RoundMemBytes))
		o.addReason("memory: p99 %s, max %s, +%.0f%% headroom → %s (was %s)",
			fmtMem(u.MemP99Bytes), fmtMem(u.MemMaxBytes), p.MemHeadroom*100, fmtMem(target), fmtMem(cur.MemRequestBytes))
	}
	prop.MemRequestBytes = o.limitStep("memory request", cur.MemRequestBytes, target, p, p.RoundMemBytes, fmtMem)

	// Memory limit = request (guaranteed memory), but only where a limit already exists,
	// and never cut by more than the step cap. After an OOM kill the limit is never reduced:
	// the sampled max can miss the spike that hit it. Nor when the request is raised: usage
	// outgrew the request, so the headroom above it is kept for this PR.
	switch {
	case cur.MemLimitBytes == 0:
	case o.oom:
		prop.MemLimitBytes = max(cur.MemLimitBytes, prop.MemRequestBytes)
	case prop.MemRequestBytes > cur.MemRequestBytes:
		prop.MemLimitBytes = max(cur.MemLimitBytes, prop.MemRequestBytes)
		if prop.MemLimitBytes == cur.MemLimitBytes {
			o.addReason("memory limit: request raised, limit kept at %s", fmtMem(cur.MemLimitBytes))
		}
	default:
		prop.MemLimitBytes = max(prop.MemRequestBytes, o.limitStep("memory limit", cur.MemLimitBytes, prop.MemRequestBytes, p, p.RoundMemBytes, fmtMem))
	}
}

// limitStep applies the per-PR reduction cap and the noise filter to one value.
// Increases pass through unchanged.
func (o *containerOutcome) limitStep(what string, cur, target int64, p Policy, round int64, format func(int64) string) int64 {
	if target >= cur {
		return target
	}
	if float64(cur-target) < float64(cur)*p.MinChangePct {
		return cur // < MinChangePct reduction: not worth a reviewer's time
	}
	floor := roundUp(ceilMul(cur, 1-p.MaxReductionPerPR), round)
	if floor >= cur {
		return cur // rounding the floor up reached the current value: no reduction allowed this PR
	}
	if target < floor {
		o.addReason("%s: capped at -%.0f%% per PR → %s (target %s in a later PR)", what, p.MaxReductionPerPR*100, format(floor), format(target))
		return floor
	}
	return target
}

// hpaReplicas models how a CPU-utilization HPA reacts to new requests.
// Without such an HPA both values are the current replica count.
func hpaReplicas(w domain.Workload, outs []containerOutcome, p Policy) (oldR, newR int32, reason string) {
	oldR, newR = w.Replicas, w.Replicas
	if !w.HPA.Enabled || w.HPA.CPUTargetPct == nil || *w.HPA.CPUTargetPct <= 0 {
		return oldR, newR, ""
	}
	var podUsage, oldReq, newReq int64
	for _, o := range outs {
		stat, _ := cpuStat(o.rec.Usage, p.CPUPercentile)
		podUsage += stat
		oldReq += o.rec.Current.CPURequestMilli
		newReq += o.rec.Proposed.CPURequestMilli
	}
	if oldReq == 0 || newReq == 0 || oldReq == newReq {
		return oldR, newR, ""
	}
	target := float64(*w.HPA.CPUTargetPct) / 100
	totalUsage := float64(podUsage) * float64(max(1, w.Replicas))
	steady := func(req int64) int32 {
		n := int32(math.Ceil(totalUsage / (float64(req) * target)))
		return min(max(n, w.HPA.MinReplicas, 1), max(w.HPA.MaxReplicas, w.HPA.MinReplicas, 1))
	}
	oldR, newR = steady(oldReq), steady(newReq)
	return oldR, newR, fmt.Sprintf("hpa: CPU target %d%% → expected replicas %d → %d", *w.HPA.CPUTargetPct, oldR, newR)
}

// monthlyCost is the request cost of all containers (current or proposed) × replicas × 730h.
//
// The float64(...) conversions are deliberate: Go may fuse x*y+z into one FMA instruction (arm64
// does), which rounds differently, so two "identical" costs could differ in the last bit (a
// saving of -2e-17 instead of 0) and results could differ between amd64 and arm64. An explicit
// conversion forces each product to be rounded on its own, so the numbers are reproducible.
func monthlyCost(outs []containerOutcome, replicas int32, r Rates, proposed bool) float64 {
	var perPod float64
	for _, o := range outs {
		res := o.rec.Current
		if proposed {
			res = o.rec.Proposed
		}
		cpu := float64(float64(res.CPURequestMilli) / 1000 * r.CPUCoreHour)
		mem := float64(float64(res.MemRequestBytes) / bytesPerGiB * r.MemGiBHour)
		perPod = float64(perPod + cpu + mem)
	}
	return float64(perPod * float64(replicas) * hoursPerMonth)
}

// confidence: High = no caveats; Medium = one; Low = two or more (§8.8).
func confidence(w domain.Workload, outs []containerOutcome) domain.Confidence {
	caveats := 0
	if w.HPA.Enabled {
		caveats++
	}
	lowCoverage, oom, throttled, jvm := false, false, false, false
	for _, o := range outs {
		lowCoverage = lowCoverage || o.rec.Usage.DataCoverage < highCoverage
		oom = oom || o.oom
		throttled = throttled || o.throttled
		jvm = jvm || o.jvmMem
	}
	for _, b := range []bool{lowCoverage, oom, throttled, jvm} {
		if b {
			caveats++
		}
	}
	switch caveats {
	case 0:
		return domain.High
	case 1:
		return domain.Medium
	default:
		return domain.Low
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
