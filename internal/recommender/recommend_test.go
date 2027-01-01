package recommender

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

const (
	mi = int64(1) << 20
	gi = int64(1) << 30
)

var testRates = Rates{CPUCoreHour: 0.03, MemGiBHour: 0.004}

// testNow is a fixed scan time for the age guard.
var testNow = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

// base: 2 replicas, api requests 1000m/1Gi with limits 2000m/1Gi; uses p95 200m, max 320Mi.
func base() (domain.Workload, map[string]domain.UsageStats) {
	w := domain.Workload{
		Ref:      domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
		Replicas: 2,
		Containers: []domain.Container{{Name: "api", Current: domain.Resources{
			CPURequestMilli: 1000, CPULimitMilli: 2000, MemRequestBytes: gi, MemLimitBytes: gi,
		}}},
	}
	u := map[string]domain.UsageStats{"api": {
		DataCoverage: 1, CPUP50Milli: 100, CPUP95Milli: 200, CPUP99Milli: 300, CPUMaxMilli: 400,
		MemP95Bytes: 290 * mi, MemP99Bytes: 300 * mi, MemMaxBytes: 320 * mi,
	}}
	return w, u
}

func TestRecommend(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(w *domain.Workload, u map[string]domain.UsageStats, p *Policy)
		wantSkip    string // substring of SkipReason; "" = not skipped
		want        domain.Resources
		wantSavings float64 // checked when > 0
		wantConf    domain.Confidence
		wantReason  string // substring expected in container 0 reasons
	}{
		{
			name: "reduction capped at 50% per PR",
			// cpu 230m target → floor 500m; limit keeps 2x ratio; mem 384Mi target → floor 512Mi; mem limit = request.
			// savings: (1×0.03 + 1×0.004 − 0.5×0.03 − 0.5×0.004) × 2 × 730 = 24.82
			want:        domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantSavings: 24.82, wantConf: domain.High, wantReason: "capped at -50% per PR",
		},
		{
			name: "uncapped reduction with headroom and rounding",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.Replicas = 10
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 300, CPULimitMilli: 600, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi}
			},
			// cpu 200×1.15 = 230m, limit 460m; mem max(300,320)Mi × 1.2 = 384Mi.
			// savings: (0.3×0.03 + 0.5×0.004 − 0.23×0.03 − 0.375×0.004) × 10 × 730 = 18.98
			want:        domain.Resources{CPURequestMilli: 230, CPULimitMilli: 600, MemRequestBytes: 384 * mi, MemLimitBytes: 384 * mi},
			wantSavings: 18.98, wantConf: domain.High, wantReason: "p95 200m, +15% headroom → 230m (was 300m)",
		},
		{
			name: "opt-out annotation",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.Annotations = map[string]string{SkipAnnotation: "true"}
			},
			wantSkip: "opted out",
		},
		{
			name: "cpu limit is kept when the request goes down, and says so",
			// request 1000m → 500m (capped); the 2000m limit is not lowered (it costs nothing).
			want:       domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.High,
			wantReason: "cpu limit: kept at 2000m — a lower CPU limit saves nothing",
		},
		{
			name: "memory limit follows the request down, and says so",
			// 1Gi request = 1Gi limit; target 384Mi capped at 512Mi; the limit matches it.
			want:       domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.High,
			wantReason: "memory limit: matches the request → 512Mi (was 1024Mi)",
		},
		{
			name:   "cpu limit set to the request under match-request, and says so",
			mutate: func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) { p.CPULimits = "match-request" },
			// the 500m request covers the 400m peak × 1.25, so the limit follows it (capped at −50%).
			want:       domain.Resources{CPURequestMilli: 500, CPULimitMilli: 1000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.High,
			wantReason: "cpu limit: set to the request (policy cpuLimits=match-request) → 500m",
		},
		{
			name: "age guard: younger than the window is skipped",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.Now, p.Window = testNow, 14*24*time.Hour
				w.CreatedAt = testNow.Add(-3 * 24 * time.Hour)
			},
			wantSkip: "younger than the usage window: created 3d ago, window 14d",
		},
		{
			name: "age guard: exactly the window old is allowed",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.Now, p.Window = testNow, 14*24*time.Hour
				w.CreatedAt = testNow.Add(-14 * 24 * time.Hour)
			},
			want:        domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantSavings: 24.82, wantConf: domain.High,
		},
		{
			name: "age guard: unknown creation time (zero CreatedAt) is not guarded",
			mutate: func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.Now, p.Window = testNow, 14*24*time.Hour
			},
			want:        domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantSavings: 24.82, wantConf: domain.High,
		},
		{
			name: "age guard: zero Policy.Now is not guarded",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.Window = 14 * 24 * time.Hour
				w.CreatedAt = testNow.Add(-time.Hour)
			},
			want:        domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantSavings: 24.82, wantConf: domain.High,
		},
		{
			name: "age guard: hours for short windows",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.Now, p.Window = testNow, 6*time.Hour
				w.CreatedAt = testNow.Add(-90 * time.Minute)
			},
			wantSkip: "created 1h ago, window 6h",
		},
		{
			name: "not enough data",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				setUsage(u, func(s *domain.UsageStats) { s.DataCoverage = 0.5 })
			},
			wantSkip: "50% coverage, need 80%",
		},
		{
			name:     "missing usage",
			mutate:   func(_ *domain.Workload, u map[string]domain.UsageStats, _ *Policy) { delete(u, "api") },
			wantSkip: "no usage data",
		},
		{
			name:     "no containers",
			mutate:   func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) { w.Containers = nil },
			wantSkip: "no containers",
		},
		{
			name: "OOM kills raise memory, never reduce",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				setUsage(u, func(s *domain.UsageStats) { s.OOMKills = 1; s.MemMaxBytes = gi })
			},
			// 1Gi × 1.3 = 1331.2Mi → rounded up to 8Mi = 1336Mi; CPU still reduced.
			want:       domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 1336 * mi, MemLimitBytes: 1336 * mi},
			wantConf:   domain.Medium,
			wantReason: "1 restart(s) in window, at least one OOMKilled",
		},
		{
			name: "CPU throttling: request kept, limit raised",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				setUsage(u, func(s *domain.UsageStats) { s.CPUThrottlePct = 0.2; s.CPUMaxMilli = 1900 })
			},
			// limit = max(2000, 1900) × 1.25 = 2500m
			want:       domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2500, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.Medium,
			wantReason: "request not reduced",
		},
		{
			name: "NaN throttling fails closed: treated as throttled",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				setUsage(u, func(s *domain.UsageStats) { s.CPUThrottlePct = math.NaN(); s.CPUMaxMilli = 1900 })
			},
			want:       domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2500, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.Medium,
			wantReason: "throttling data unavailable",
		},
		{
			// The throttling metrics are missing from Prometheus (e.g. dropped by a collector's
			// allowlist): throttling is unknown for every container, so it counts as throttled.
			name: "throttling metrics missing: CPU not reduced, memory still is",
			mutate: func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.ThrottleUnknown, p.MinMonthlySaving = true, 0 // memory alone saves $2.92
			},
			want:       domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.Medium,
			wantReason: "throttling metrics missing from Prometheus",
		},
		{
			// OOM kills cannot be seen: neither the memory request nor its limit is lowered.
			name: "OOM-kill metrics missing: memory request and limit not reduced, CPU still is",
			mutate: func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.OOMUnknown = true
			},
			want:       domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: gi, MemLimitBytes: gi},
			wantReason: "OOM-kill metrics missing from Prometheus",
		},
		{
			name: "both missing: nothing to reduce",
			mutate: func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.ThrottleUnknown, p.OOMUnknown = true, true
			},
			wantSkip: "no meaningful change",
		},
		{
			// An increase is still proposed: the guards only stop reductions.
			name: "metrics missing never block an increase",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.ThrottleUnknown, p.OOMUnknown = true, true
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 100, MemRequestBytes: 128 * mi, MemLimitBytes: 128 * mi}
			},
			want:     domain.Resources{CPURequestMilli: 230, MemRequestBytes: 384 * mi, MemLimitBytes: 384 * mi},
			wantConf: domain.Medium,
		},
		{
			// No CPU limit in Git, yet throttled (e.g. a LimitRange injects one into the pods): a new
			// limit at the request would throttle it harder, so match-request adds none.
			name: "throttled without a CPU limit: match-request adds no limit",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, p *Policy) {
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 1024 * mi, MemLimitBytes: 1024 * mi}
				p.CPULimits, p.MinMonthlySaving = "match-request", 0
				setUsage(u, func(s *domain.UsageStats) { s.CPUThrottlePct = 0.2 })
			},
			want:       domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 0, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.Medium,
			wantReason: "cpu limit: not added",
		},
		{
			name: "under-provisioned container gets an increase despite negative savings",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 100, MemRequestBytes: 128 * mi}
				setUsage(u, func(s *domain.UsageStats) { s.CPUP95Milli = 400; s.MemP99Bytes = 290 * mi; s.MemMaxBytes = 300 * mi })
			},
			// cpu 400×1.15 = 460m; mem 300Mi × 1.2 = 360Mi; no limits added
			want:     domain.Resources{CPURequestMilli: 460, MemRequestBytes: 360 * mi},
			wantConf: domain.High,
		},
		{
			name: "changes under 10% are noise",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 250, MemRequestBytes: 400 * mi}
			},
			wantSkip: "no meaningful change",
		},
		{
			name: "unset requests are left alone (default policy.missingRequests: leave), with a hint",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.Containers[0].Current = domain.Resources{}
			},
			wantSkip: "no requests set; trikor leaves them alone unless policy.missingRequests is propose",
		},
		{
			name:        "cpuLimits=remove drops the CPU limit",
			mutate:      func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) { p.CPULimits = "remove" },
			want:        domain.Resources{CPURequestMilli: 500, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantSavings: 24.82, wantConf: domain.High, wantReason: "cpu limit: removed",
		},
		{
			name:   "cpuLimits=match-request, limit cut still capped",
			mutate: func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) { p.CPULimits = "match-request" },
			want:   domain.Resources{CPURequestMilli: 500, CPULimitMilli: 1000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
		},
		{
			name: "cpuPercentile=99 uses p99",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.CPUPercentile = 99
				w.Replicas = 10
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 500, MemRequestBytes: 384 * mi}
			},
			// 300×1.15 = 345m
			want:       domain.Resources{CPURequestMilli: 345, MemRequestBytes: 384 * mi},
			wantReason: "p99 300m",
		},
		{
			name: "HPA would scale out: skipped",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				w.Replicas = 4
				w.HPA = domain.HPAInfo{Enabled: true, MinReplicas: 2, MaxReplicas: 10, CPUTargetPct: ptr[int32](70)}
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 1000, MemRequestBytes: gi}
				setUsage(u, func(s *domain.UsageStats) { s.CPUP95Milli = 700; s.MemP99Bytes = 800 * mi; s.MemMaxBytes = 800 * mi })
			},
			// cpu → 805m; replicas 4 → 5; cost goes up
			wantSkip: "HPA would scale out",
		},
		{
			name: "HPA with net saving after scale-out",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				w.Replicas = 4
				w.HPA = domain.HPAInfo{Enabled: true, MinReplicas: 2, MaxReplicas: 10, CPUTargetPct: ptr[int32](70)}
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 1000, MemRequestBytes: gi}
				setUsage(u, func(s *domain.UsageStats) { s.MemP99Bytes = 800 * mi; s.MemMaxBytes = 800 * mi })
			},
			// cpu 1000 → 500 (capped); usage 200×4 = 800m → replicas 2 → 3.
			// (0.034 × 2) − (0.019 × 3) = 0.011 × 730 = 8.03
			want:        domain.Resources{CPURequestMilli: 500, MemRequestBytes: gi},
			wantSavings: 8.03, wantConf: domain.Medium, wantReason: "expected replicas 2 → 3",
		},
		{
			name:       "JVM memory change lowers confidence",
			mutate:     func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) { w.Containers[0].IsJVM = true },
			want:       domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.Medium,
			wantReason: "jvm: heap flag",
		},
		{
			// Limit cut alone still changes what -XX:MaxRAMPercentage computes for a JVM heap.
			name: "JVM memory limit-only change lowers confidence",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, p *Policy) {
				w.Containers[0].IsJVM = true
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 500, MemRequestBytes: 512 * mi, MemLimitBytes: gi}
				setUsage(u, func(s *domain.UsageStats) { s.CPUP95Milli = 430; s.MemP99Bytes = 420 * mi; s.MemMaxBytes = 420 * mi })
				p.MinMonthlySaving = 0
			},
			want:       domain.Resources{CPURequestMilli: 500, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.Medium,
			wantReason: "jvm: heap flag",
		},
		{
			name: "two caveats → low confidence",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				w.Containers[0].IsJVM = true
				setUsage(u, func(s *domain.UsageStats) { s.DataCoverage = 0.9 })
			},
			want:     domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf: domain.Low,
		},
		{
			name: "saving below minimum",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 300, MemRequestBytes: 512 * mi}
			},
			wantSkip: "below the $5.00 minimum",
		},
		{
			name: "OOM never reduces the memory limit",
			// OOM: request max(256Mi, ceil(300Mi×1.3)=390Mi→392Mi) = 392Mi. The 1Gi limit is NOT cut:
			// the sampled max (300Mi) can miss the spike that hit the limit.
			// cpu: 230m target capped at 500m, limit keeps the 2x ratio.
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				w.Containers[0].Current.MemRequestBytes = 256 * mi
				setUsage(u, func(s *domain.UsageStats) { s.MemMaxBytes = 300 * mi; s.OOMKills = 1 })
			},
			want:     domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 392 * mi, MemLimitBytes: gi},
			wantConf: domain.Medium,
		},
		{
			name: "memory request raised: limit not reduced in the same PR",
			// Lab emailservice shape: request 64Mi, limit 128Mi, max 66Mi → request ceil(66×1.2)=79.2→80Mi.
			// The request grows, so the 128Mi limit is kept, not cut to 80Mi (= request).
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				w.Containers[0].Current.MemRequestBytes = 64 * mi
				w.Containers[0].Current.MemLimitBytes = 128 * mi
				setUsage(u, func(s *domain.UsageStats) { s.MemP99Bytes = 64 * mi; s.MemMaxBytes = 66 * mi })
			},
			want:       domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 80 * mi, MemLimitBytes: 128 * mi},
			wantConf:   domain.High,
			wantReason: "memory limit: request raised, limit kept at 128Mi",
		},
		{
			name: "memory request raised past the limit: limit follows the request",
			// request 64Mi, limit 64Mi, max 66Mi → request 80Mi; limit must rise to 80Mi (limit ≥ request).
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				w.Containers[0].Current.MemRequestBytes = 64 * mi
				w.Containers[0].Current.MemLimitBytes = 64 * mi
				setUsage(u, func(s *domain.UsageStats) { s.MemP99Bytes = 64 * mi; s.MemMaxBytes = 66 * mi })
			},
			want:     domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 80 * mi, MemLimitBytes: 80 * mi},
			wantConf: domain.High,
		},
		{
			name: "match-request adding a CPU limit is not an increase",
			// Same small reduction as "saving below minimum"; adding a limit (0 → 230m) must not
			// bypass the $5 minimum.
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 300, MemRequestBytes: 512 * mi}
				p.CPULimits = "match-request"
			},
			wantSkip: "below the $5.00 minimum",
		},
		{
			name: "NaN coverage is not enough data",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats, _ *Policy) {
				setUsage(u, func(s *domain.UsageStats) { s.DataCoverage = math.NaN() })
			},
			wantSkip: "not enough data",
		},
		{
			name: "VPA in Auto mode: never fight it",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.VPA = &domain.VPAInfo{Name: "api-vpa", UpdateMode: "Auto"}
			},
			wantSkip: "VerticalPodAutoscaler api-vpa (updateMode Auto) manages this workload's requests",
		},
		{
			name: "VPA in Initial mode also rewrites requests",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.VPA = &domain.VPAInfo{Name: "v", UpdateMode: "Initial"}
			},
			wantSkip: "updateMode Initial",
		},
		{
			name: "VPA in Off mode only recommends: no conflict",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.VPA = &domain.VPAInfo{Name: "v", UpdateMode: "Off"}
			},
			want:     domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf: domain.High, wantReason: "vpa: v in Off mode (recommendations only)",
		},
		{
			name: "autoscaler detection gap fails closed",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.DetectionGaps = []string{"no permission to list verticalpodautoscalers.autoscaling.k8s.io"}
			},
			wantSkip: "autoscaler not checked or not modeled: no permission to list verticalpodautoscalers",
		},
		{
			name: "HPA on memory: memory request and limit are not reduced",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.HPA = domain.HPAInfo{Enabled: true, MinReplicas: 1, MaxReplicas: 10, MemTargetPct: ptr[int32](80)}
			},
			// cpu still capped to 500m; memory target 384Mi < 1Gi is refused. HPA memory model:
			// memory is unchanged and the HPA has no CPU target, so replicas are not modeled (stay 2).
			want:     domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: gi, MemLimitBytes: gi},
			wantConf: domain.Medium, wantReason: "memory: HPA scales on memory utilization (target 80%) — request not reduced",
		},
		{
			name: "KEDA with external triggers: replicas not modeled",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, _ *Policy) {
				w.Replicas = 4
				w.HPA = domain.HPAInfo{Enabled: true, MinReplicas: 1, MaxReplicas: 20, CPUTargetPct: ptr[int32](70)}
				w.KEDA = &domain.KEDAInfo{Name: "api", Triggers: []string{"cpu", "prometheus"}, MinReplicas: 1, MaxReplicas: 20}
			},
			// Same as the base, at the current 4 replicas (not the CPU model's count).
			// savings: (1×0.03 + 1×0.004 − 0.5×0.03 − 0.5×0.004) × 4 × 730 = 49.64
			want:        domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantSavings: 49.64, wantConf: domain.Medium,
			wantReason: "keda: ScaledObject api scales on external triggers (prometheus); replica changes are not modeled",
		},
		{
			name: "report-only profile still computes, marks no PR",
			mutate: func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				p.ReportOnly, p.Profile = true, "stateless+gpu"
			},
			want:        domain.Resources{CPURequestMilli: 500, CPULimitMilli: 2000, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantSavings: 24.82, wantConf: domain.High, wantReason: "policy profile: stateless+gpu",
		},
		{
			name: "step cap never turns a reduction into an increase",
			// maxReductionPerPR 10%: cpu floor ceil(12×0.9)=11 → 15m > 12m; mem floor 32.4Mi → 40Mi > 36Mi.
			// Both must stay at the current value, not rise.
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, p *Policy) {
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 12, MemRequestBytes: 36 * mi}
				setUsage(u, func(s *domain.UsageStats) { s.CPUP95Milli = 1; s.MemP99Bytes = 10 * mi; s.MemMaxBytes = 10 * mi })
				p.MaxReductionPerPR = 0.1
			},
			wantSkip: "no meaningful change",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, u := base()
			p := DefaultPolicy()
			if tt.mutate != nil {
				tt.mutate(&w, u, &p)
			}
			got := Recommend(w, u, p, testRates)

			if tt.wantSkip != "" {
				if !got.Skipped || !strings.Contains(string(got.SkipReason), tt.wantSkip) {
					t.Fatalf("want skip %q, got skipped=%v reason=%q", tt.wantSkip, got.Skipped, got.SkipReason)
				}
				if len(got.Containers) != 0 || got.MonthlySavings != 0 {
					t.Errorf("skipped rec must be empty: %+v", got)
				}
				return
			}
			if got.Skipped {
				t.Fatalf("unexpected skip: %s", got.SkipReason)
			}
			if p := got.Containers[0].Proposed; p != tt.want {
				t.Errorf("proposed = %s\nwant       %s", show(p), show(tt.want))
			}
			if tt.wantSavings > 0 && math.Abs(got.MonthlySavings-tt.wantSavings) > 0.005 {
				t.Errorf("savings = %.4f, want %.2f", got.MonthlySavings, tt.wantSavings)
			}
			if tt.wantConf != "" && got.Confidence != tt.wantConf {
				t.Errorf("confidence = %s, want %s", got.Confidence, tt.wantConf)
			}
			if tt.wantReason != "" && !strings.Contains(strings.Join(got.Containers[0].Reasons, "\n"), tt.wantReason) {
				t.Errorf("reasons missing %q:\n%s", tt.wantReason, strings.Join(got.Containers[0].Reasons, "\n"))
			}
		})
	}
}

func TestRecommendNaNThrottleNoLiteralNaN(t *testing.T) {
	w, u := base()
	setUsage(u, func(s *domain.UsageStats) { s.CPUThrottlePct = math.NaN(); s.CPUMaxMilli = 1900 })
	got := Recommend(w, u, DefaultPolicy(), testRates)
	if got.Skipped {
		t.Fatalf("unexpected skip: %v", got.Rejections)
	}
	all := strings.Join(append(append([]string{}, got.Containers[0].Reasons...), got.ConfidenceReasons...), "\n")
	if strings.Contains(all, "NaN%") {
		t.Errorf("literal NaN%% leaked into output:\n%s", all)
	}
}

func TestRecommendNaNCoverageNoLiteralNaN(t *testing.T) {
	w, u := base()
	setUsage(u, func(s *domain.UsageStats) { s.DataCoverage = math.NaN() })
	got := Recommend(w, u, DefaultPolicy(), testRates)
	if !got.Skipped {
		t.Fatalf("expected skip for NaN coverage")
	}
	all := strings.Join(got.Rejections, "\n")
	if strings.Contains(all, "NaN%") {
		t.Errorf("literal NaN%% leaked into rejections:\n%s", all)
	}
}

func TestRecommendIsDeterministic(t *testing.T) {
	w, u := base()
	a := Recommend(w, u, DefaultPolicy(), testRates)
	b := Recommend(w, u, DefaultPolicy(), testRates)
	if strings.Join(a.Containers[0].Reasons, "|") != strings.Join(b.Containers[0].Reasons, "|") || a.MonthlySavings != b.MonthlySavings {
		t.Error("same input must give identical output")
	}
}

func TestMemoryNeverBelowMax(t *testing.T) {
	// Even with zero headroom and no cap, memory must stay ≥ max observed.
	w, u := base()
	w.Replicas = 50
	p := DefaultPolicy()
	p.MemHeadroom, p.MaxReductionPerPR = 0, 1
	setUsage(u, func(s *domain.UsageStats) { s.MemP99Bytes = 100 * mi; s.MemMaxBytes = 333 * mi })
	got := Recommend(w, u, p, testRates)
	if got.Skipped || got.Containers[0].Proposed.MemRequestBytes < 333*mi {
		t.Errorf("memory below max: %+v", got)
	}
}

func TestHelpers(t *testing.T) {
	if got := ceilMul(320*mi, 1.2); got != 384*mi {
		t.Errorf("ceilMul exactness: %d", got)
	}
	if got := ceilMul(7, 1.15); got != 9 { // 8.05 → 9
		t.Errorf("ceilMul(7, 1.15) = %d", got)
	}
	if roundUp(231, 5) != 235 || roundUp(230, 5) != 230 || roundUp(7, 1) != 7 {
		t.Error("roundUp")
	}
	if fmtMem(300*mi+1) != "301Mi" || fmtCPU(5) != "5m" {
		t.Error("format helpers")
	}
}

func setUsage(u map[string]domain.UsageStats, f func(*domain.UsageStats)) {
	s := u["api"]
	f(&s)
	u["api"] = s
}

func show(r domain.Resources) string {
	return fmtCPU(r.CPURequestMilli) + "/" + fmtCPU(r.CPULimitMilli) + " " + fmtMem(r.MemRequestBytes) + "/" + fmtMem(r.MemLimitBytes)
}

// When no request changes, the saving must be exactly 0 (not -2e-17): limits do not cost money,
// and the result must not depend on whether the compiler fuses multiply-adds (arm64 does).
// Shape taken from the lab: frontend, throttled CPU limit raised, memory limit cut to the request.
func TestSavingExactlyZeroWhenRequestsUnchanged(t *testing.T) {
	w := domain.Workload{
		Ref:      domain.WorkloadRef{Namespace: "boutique", Kind: domain.Deployment, Name: "frontend"},
		Replicas: 1,
		Containers: []domain.Container{{Name: "server", Current: domain.Resources{
			CPURequestMilli: 100, CPULimitMilli: 200, MemRequestBytes: 64 * mi, MemLimitBytes: 128 * mi,
		}}},
	}
	u := map[string]domain.UsageStats{"server": {
		DataCoverage: 1, CPUP95Milli: 4, CPUMaxMilli: 5, CPUThrottlePct: 0.12,
		MemP99Bytes: 50 * mi, MemMaxBytes: 50 * mi, // ×1.2 = 60Mi → rounds to 64Mi = unchanged
	}}
	p := DefaultPolicy()
	p.MinMonthlySaving = 0
	for _, rates := range []Rates{
		testRates,
		{CPUCoreHour: 0.021811, MemGiBHour: 0.002923}, // the lab's blended rates
		{CPUCoreHour: 0.1 / 3, MemGiBHour: 0.7 / 9},
	} {
		got := Recommend(w, u, p, rates)
		if got.Skipped {
			t.Fatalf("skipped: %s", got.SkipReason)
		}
		c := got.Containers[0]
		if c.Proposed.CPURequestMilli != c.Current.CPURequestMilli || c.Proposed.MemRequestBytes != c.Current.MemRequestBytes {
			t.Fatalf("test needs unchanged requests, got %s", show(c.Proposed))
		}
		if got.MonthlySavings != 0 || math.Signbit(got.MonthlySavings) {
			t.Errorf("rates %+v: saving = %v, want exactly 0", rates, got.MonthlySavings)
		}
	}
}

// Every caveat that lowers confidence is named; a high-confidence recommendation has none.
func TestConfidenceReasons(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(w *domain.Workload, u map[string]domain.UsageStats)
		conf   domain.Confidence
		want   []string // substrings, one per reason, in order
	}{
		{name: "no caveats", conf: domain.High},
		{
			name: "coverage below 95%",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats) {
				setUsage(u, func(s *domain.UsageStats) { s.DataCoverage = 0.9 })
			},
			conf: domain.Medium, want: []string{"data coverage 90% (< 95%)"},
		},
		{
			name: "OOM and throttling",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats) {
				setUsage(u, func(s *domain.UsageStats) { s.OOMKills = 2; s.CPUThrottlePct = 0.2 })
			},
			conf: domain.Low, want: []string{"OOMKilled in the window", "CPU throttled"},
		},
		{
			name: "HPA and JVM",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats) {
				w.HPA = domain.HPAInfo{Enabled: true, MinReplicas: 1, MaxReplicas: 5}
				w.Containers[0].IsJVM = true
			},
			conf: domain.Low, want: []string{"HPA scales this workload", "JVM"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, u := base()
			if tt.mutate != nil {
				tt.mutate(&w, u)
			}
			rec := Recommend(w, u, DefaultPolicy(), testRates)
			if rec.Skipped {
				t.Fatalf("skipped: %v", rec.Rejections)
			}
			if rec.Confidence != tt.conf {
				t.Errorf("confidence = %s, want %s", rec.Confidence, tt.conf)
			}
			if len(rec.ConfidenceReasons) != len(tt.want) {
				t.Fatalf("reasons = %q, want %d", rec.ConfidenceReasons, len(tt.want))
			}
			for i, s := range tt.want {
				if !strings.Contains(rec.ConfidenceReasons[i], s) {
					t.Errorf("reason %d = %q, want %q", i, rec.ConfidenceReasons[i], s)
				}
			}
		})
	}
}

// Every reason a workload is skipped is kept, not just the first; SkipReason stays the first.
func TestRejectionsKeepEveryReason(t *testing.T) {
	twoContainers := func(w *domain.Workload, u map[string]domain.UsageStats) {
		w.Containers = append(w.Containers, domain.Container{Name: "sidecar", Current: domain.Resources{CPURequestMilli: 100, MemRequestBytes: 64 * mi}})
		u["sidecar"] = domain.UsageStats{DataCoverage: 0.4}
	}
	tests := []struct {
		name   string
		mutate func(w *domain.Workload, u map[string]domain.UsageStats)
		want   []string
	}{
		{
			name: "two containers without enough data",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats) {
				twoContainers(w, u)
				setUsage(u, func(s *domain.UsageStats) { s.DataCoverage = 0.5 })
			},
			want: []string{`container "api" has 50% coverage`, `container "sidecar" has 40% coverage`},
		},
		{
			name: "missing usage and low coverage",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats) {
				twoContainers(w, u)
				delete(u, "api")
			},
			want: []string{`no usage data for container "api"`, `container "sidecar" has 40% coverage`},
		},
		{
			name: "HPA would scale out and below the minimum",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats) {
				w.Replicas = 4
				w.HPA = domain.HPAInfo{Enabled: true, MinReplicas: 2, MaxReplicas: 10, CPUTargetPct: ptr[int32](70)}
				w.Containers[0].Current = domain.Resources{CPURequestMilli: 1000, MemRequestBytes: gi}
				setUsage(u, func(s *domain.UsageStats) { s.CPUP95Milli = 700; s.MemP99Bytes = 800 * mi; s.MemMaxBytes = 800 * mi })
			},
			want: []string{"HPA would scale out", "below the $5.00 minimum"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, u := base()
			tt.mutate(&w, u)
			rec := Recommend(w, u, DefaultPolicy(), testRates)
			if !rec.Skipped || len(rec.Rejections) != len(tt.want) {
				t.Fatalf("skipped=%v rejections=%q, want %d", rec.Skipped, rec.Rejections, len(tt.want))
			}
			for i, s := range tt.want {
				if !strings.Contains(rec.Rejections[i], s) {
					t.Errorf("rejection %d = %q, want %q", i, rec.Rejections[i], s)
				}
			}
			if string(rec.SkipReason) != rec.Rejections[0] {
				t.Errorf("SkipReason %q != first rejection %q", rec.SkipReason, rec.Rejections[0])
			}
		})
	}
}

// The request change is proposed × new replicas − current × old replicas, summed over containers
// (the same replica model as the savings), so an HPA scale-out shows up honestly.
func TestRequestChange(t *testing.T) {
	w, u := base() // 2 replicas: cpu 1000m → 500m, memory 1Gi → 512Mi
	rec := Recommend(w, u, DefaultPolicy(), testRates)
	if rec.CPURequestChangeMilli != -1000 || rec.MemRequestChangeBytes != -gi {
		t.Errorf("base: change = %dm, %d bytes; want -1000m, -1Gi", rec.CPURequestChangeMilli, rec.MemRequestChangeBytes)
	}

	w, u = base()
	w.Replicas = 4
	w.HPA = domain.HPAInfo{Enabled: true, MinReplicas: 2, MaxReplicas: 10, CPUTargetPct: ptr[int32](70)}
	w.Containers[0].Current = domain.Resources{CPURequestMilli: 1000, MemRequestBytes: gi}
	setUsage(u, func(s *domain.UsageStats) { s.MemP99Bytes = 800 * mi; s.MemMaxBytes = 800 * mi })
	rec = Recommend(w, u, DefaultPolicy(), testRates)
	// HPA model: replicas 2 → 3. cpu 500×3 − 1000×2 = −500m; memory unchanged per pod, +1 pod = +1Gi.
	if rec.CPURequestChangeMilli != -500 || rec.MemRequestChangeBytes != gi {
		t.Errorf("hpa: change = %dm, %d bytes; want -500m, +1Gi", rec.CPURequestChangeMilli, rec.MemRequestChangeBytes)
	}

	w, u = base()
	w.Annotations = map[string]string{SkipAnnotation: "true"}
	if rec = Recommend(w, u, DefaultPolicy(), testRates); rec.CPURequestChangeMilli != 0 || rec.MemRequestChangeBytes != 0 {
		t.Errorf("skipped: change = %dm, %d bytes; want 0", rec.CPURequestChangeMilli, rec.MemRequestChangeBytes)
	}
}

// With both CPU and memory targets the HPA runs at the larger of the two replica counts, and
// trikor models it the same way.
func TestHPAMemoryAndCPUModel(t *testing.T) {
	w, u := base()
	w.Replicas = 4
	w.Containers[0].Current = domain.Resources{CPURequestMilli: 1000, MemRequestBytes: gi}
	w.HPA = domain.HPAInfo{Enabled: true, MinReplicas: 1, MaxReplicas: 10, CPUTargetPct: ptr[int32](70), MemTargetPct: ptr[int32](50)}
	setUsage(u, func(s *domain.UsageStats) {
		s.MemP95Bytes = 700 * mi
		s.MemP99Bytes = 800 * mi
		s.MemMaxBytes = 800 * mi
	})
	rec := Recommend(w, u, DefaultPolicy(), testRates)
	// cpu: 200m×4 = 800m; old 800/(1000×0.7) → 2, new 800/(500×0.7) → 3.
	// memory (not reduced, 1Gi): 700Mi×4 / (1Gi×0.5) = 5.47 → 6 before and after. max → 6 → 6.
	got := strings.Join(rec.Containers[0].Reasons, "\n")
	if !strings.Contains(got, "hpa: CPU target 70%, memory target 50% → expected replicas 6 → 6") {
		t.Errorf("reasons:\n%s", got)
	}
	// Same replicas: the saving is the CPU cut at 6 replicas: 0.5 × 0.03 × 6 × 730 = 65.70.
	if math.Abs(rec.MonthlySavings-65.70) > 0.005 || rec.CPURequestChangeMilli != -3000 || rec.MemRequestChangeBytes != 0 {
		t.Errorf("savings %.2f, change %dm %d bytes", rec.MonthlySavings, rec.CPURequestChangeMilli, rec.MemRequestChangeBytes)
	}
}

func TestMonthlyRequestCost(t *testing.T) {
	r := Rates{CPUCoreHour: 0.03, MemGiBHour: 0.004}
	tests := []struct {
		name     string
		res      []domain.Resources
		replicas int32
		want     float64
	}{
		{"none", nil, 3, 0},
		{"one core one GiB", []domain.Resources{{CPURequestMilli: 1000, MemRequestBytes: 1 << 30}}, 1, (0.03 + 0.004) * 730},
		{"two containers × 2", []domain.Resources{{CPURequestMilli: 500}, {MemRequestBytes: 2 << 30}}, 2, (0.015 + 0.008) * 2 * 730},
		{"limits not counted", []domain.Resources{{CPULimitMilli: 4000, MemLimitBytes: 8 << 30}}, 5, 0},
		{"zero replicas", []domain.Resources{{CPURequestMilli: 1000}}, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MonthlyRequestCost(tt.res, tt.replicas, r); math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("MonthlyRequestCost = %v, want %v", got, tt.want)
			}
		})
	}
}

// The opt-out annotation is public API: users put it on workloads. Changing it breaks them.
func TestSkipAnnotationName(t *testing.T) {
	if SkipAnnotation != "trikor.io/skip" {
		t.Errorf("SkipAnnotation = %q, want trikor.io/skip", SkipAnnotation)
	}
}

func TestShortDuration(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want string
	}{
		{14 * 24 * time.Hour, "14d"}, {36 * time.Hour, "1d12h"}, {6 * time.Hour, "6h"},
		{90 * time.Minute, "1h"}, {45 * time.Minute, "45m"}, {-time.Minute, "0m"},
	}
	for _, tt := range tests {
		if got := shortDuration(tt.in); got != tt.want {
			t.Errorf("shortDuration(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// Kubernetes computes a Resource CPU utilization only when every container in the pod has a CPU
// request; otherwise the HPA does not act on CPU. trikor must not model a CPU-driven replica
// change then, and must say when proposed requests switch the HPA on.
func TestHPAUndefinedCPUUtilization(t *testing.T) {
	setup := func() (domain.Workload, map[string]domain.UsageStats) {
		w, u := base()
		w.Replicas = 4
		w.HPA = domain.HPAInfo{Enabled: true, MinReplicas: 1, MaxReplicas: 10, CPUTargetPct: ptr[int32](70)}
		w.Containers = append(w.Containers, domain.Container{Name: "sidecar", Current: domain.Resources{MemRequestBytes: 64 * mi}})
		u["sidecar"] = domain.UsageStats{DataCoverage: 1, CPUP50Milli: 20, CPUP95Milli: 40, CPUP99Milli: 50, CPUMaxMilli: 60,
			MemP95Bytes: 40 * mi, MemP99Bytes: 45 * mi, MemMaxBytes: 50 * mi}
		return w, u
	}
	reasons := func(r domain.Recommendation) string {
		var all []string
		for _, c := range r.Containers {
			all = append(all, c.Reasons...)
		}
		return strings.Join(all, "\n")
	}

	// Leave: the sidecar keeps no CPU request, so the HPA never scales on CPU: replicas stay 4.
	w, u := setup()
	rec := Recommend(w, u, DefaultPolicy(), testRates)
	if got := reasons(rec); !strings.Contains(got, `hpa: CPU utilization is undefined (container "sidecar" has no CPU request), so the HPA does not scale on CPU; replicas stay 4`) {
		t.Errorf("reasons:\n%s", got)
	}
	if rec.CPURequestChangeMilli != (500-1000)*4 {
		t.Errorf("request change = %dm, want %dm at the same 4 replicas", rec.CPURequestChangeMilli, (500-1000)*4)
	}

	// A LimitRange default gives the running pods a CPU request: utilization is defined.
	w, u = setup()
	w.Containers[1].PodRequests = domain.Resources{CPURequestMilli: 100}
	if got := reasons(Recommend(w, u, DefaultPolicy(), testRates)); strings.Contains(got, "undefined") {
		t.Errorf("admitted request: utilization is defined:\n%s", got)
	}

	// Propose: the sidecar gets a CPU request, which switches the HPA on.
	w, u = setup()
	p := DefaultPolicy()
	p.MissingRequests = "propose"
	got := reasons(Recommend(w, u, p, testRates))
	if !strings.Contains(got, `hpa: the proposed CPU request for container "sidecar" makes CPU utilization defined: the HPA starts scaling on CPU (target 70%)`) {
		t.Errorf("propose must say the HPA switches on:\n%s", got)
	}
}

// CPU limits cost nothing in trikor's model (cost counts requests), and CPUMaxMilli is the highest
// 5-minute average, which cannot show that a lower limit is safe. So a CPU limit is never lowered
// with keep-ratio; match-request sets limit = request only when the request covers the 5-minute
// peak with margin; a throttled container keeps the existing raise.
func TestCPULimitSafety(t *testing.T) {
	tests := []struct {
		name          string
		policy        string
		cur           domain.Resources
		p95, max      int64
		throttle      float64
		wantReq       int64
		wantLimit     int64
		wantReason    string
		wantNoReasons []string
	}{
		{name: "keep-ratio, request lowered: limit kept (the reproduction: peak 1800m under a 2000m limit)", policy: "keep-ratio",
			cur: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000}, p95: 200, max: 1800, wantReq: 500, wantLimit: 2000,
			wantReason: "cpu limit: kept at 2000m"},
		{name: "keep-ratio, request lowered, low peak: limit still kept", policy: "keep-ratio",
			cur: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000}, p95: 200, max: 250, wantReq: 500, wantLimit: 2000,
			wantReason: "a lower CPU limit saves nothing"},
		{name: "keep-ratio, request raised: limit follows the ratio", policy: "keep-ratio",
			cur: domain.Resources{CPURequestMilli: 100, CPULimitMilli: 200}, p95: 180, max: 190, wantReq: 210, wantLimit: 420,
			wantReason: "keeps the 2.0× limit/request ratio"},
		{name: "keep-ratio, no limit: stays absent", policy: "keep-ratio",
			cur: domain.Resources{CPURequestMilli: 1000}, p95: 200, max: 1800, wantReq: 500, wantLimit: 0,
			wantNoReasons: []string{"cpu limit"}},
		{name: "match-request, request covers the 5m peak x 1.25: limit = request", policy: "match-request",
			cur: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 1000}, p95: 200, max: 300, wantReq: 500, wantLimit: 500,
			wantReason: "set to the request"},
		{name: "match-request, peak above the request: limit kept", policy: "match-request",
			cur: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 1000}, p95: 200, max: 1800, wantReq: 500, wantLimit: 1000,
			wantReason: "cpu limit: kept at 1000m"},
		{name: "match-request, no limit, peak above the request: none added", policy: "match-request",
			cur: domain.Resources{CPURequestMilli: 1000}, p95: 200, max: 1800, wantReq: 500, wantLimit: 0,
			wantReason: "cpu limit: not added"},
		{name: "match-request, no limit, peak covered: added at the request", policy: "match-request",
			cur: domain.Resources{CPURequestMilli: 1000}, p95: 200, max: 300, wantReq: 500, wantLimit: 500,
			wantReason: "set to the request"},
		{name: "match-request, peak metric missing: limit kept, and says why", policy: "match-request",
			cur: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 1000}, p95: 200, max: 0, wantReq: 500, wantLimit: 1000,
			wantReason: "cpu limit: kept at 1000m — no CPU peak data in the window", wantNoReasons: []string{"(0m)"}},
		{name: "match-request, no limit, peak metric missing: none added, and says why", policy: "match-request",
			cur: domain.Resources{CPURequestMilli: 1000}, p95: 200, max: 0, wantReq: 500, wantLimit: 0,
			wantReason: "cpu limit: not added — no CPU peak data in the window", wantNoReasons: []string{"(0m)"}},
		{name: "match-request, throttled: raised only, no stale \"set to the request\"", policy: "match-request",
			cur: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 1000}, p95: 200, max: 300, throttle: 0.20, wantReq: 1000, wantLimit: 1250,
			wantReason: "throttled — raised to 1250m", wantNoReasons: []string{"set to the request", "kept at"}},
		{name: "remove, throttled: the limit is still removed (ends the throttling)", policy: "remove",
			cur: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000}, p95: 200, max: 1990, throttle: 0.20, wantReq: 1000, wantLimit: 0,
			wantReason: "cpu limit: removed", wantNoReasons: []string{"raised"}},
		{name: "remove, not throttled: removed, not halved by the step cap", policy: "remove",
			cur: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000}, p95: 200, max: 300, wantReq: 500, wantLimit: 0,
			wantReason: "cpu limit: removed"},
		{name: "throttled: request kept, limit raised above the peak", policy: "keep-ratio",
			cur: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000}, p95: 200, max: 1990, throttle: 0.20, wantReq: 1000, wantLimit: 2500,
			wantReason: "throttled — raised to 2500m"}, // max(limit 2000, peak 1990) × 1.25
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, u := base()
			tt.cur.MemRequestBytes, tt.cur.MemLimitBytes = gi, gi
			w.Containers[0].Current = tt.cur
			setUsage(u, func(s *domain.UsageStats) {
				s.CPUP95Milli, s.CPUP99Milli, s.CPUMaxMilli, s.CPUThrottlePct = tt.p95, tt.p95, tt.max, tt.throttle
			})
			p := DefaultPolicy()
			p.CPULimits = tt.policy
			p.MinMonthlySaving = 0
			r := Recommend(w, u, p, testRates)
			if r.Skipped {
				t.Fatalf("skipped: %v", r.Rejections)
			}
			c := r.Containers[0]
			reasons := strings.Join(c.Reasons, "\n")
			if c.Proposed.CPURequestMilli != tt.wantReq || c.Proposed.CPULimitMilli != tt.wantLimit {
				t.Errorf("cpu request %dm limit %dm, want %dm / %dm\n%s", c.Proposed.CPURequestMilli, c.Proposed.CPULimitMilli, tt.wantReq, tt.wantLimit, reasons)
			}
			if tt.wantReason != "" && !strings.Contains(reasons, tt.wantReason) {
				t.Errorf("reasons lack %q:\n%s", tt.wantReason, reasons)
			}
			for _, no := range tt.wantNoReasons {
				if strings.Contains(reasons, no) {
					t.Errorf("unexpected %q:\n%s", no, reasons)
				}
			}
		})
	}
}

// Every container's receipt records the inputs, the formula's intermediate target and each guard
// that changed the value; Proposed always equals the actual proposal.
func TestReceipt(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(w *domain.Workload, u map[string]domain.UsageStats)
		cpuBasis  string
		cpuObs    int64
		cpuGuards []string
		memBasis  string
		memObs    int64
		memGuards []string
		cpuLimit  [2]string // rule, outcome
		memLimit  [2]string
	}{
		{name: "both requests capped at -50% per PR; cpu limit kept, memory limit follows the request",
			cpuBasis: "p95", cpuObs: 200, cpuGuards: []string{"max_reduction_per_pr"},
			memBasis: "max(p99, peak)", memObs: 320 * mi, memGuards: []string{"max_reduction_per_pr"},
			cpuLimit: [2]string{"keep-ratio", "kept"}, memLimit: [2]string{"equal-to-request", "lowered"}},
		{name: "OOM-killed: memory never reduced",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats) {
				setUsage(u, func(s *domain.UsageStats) { s.OOMKills, s.Restarts = 1, 1 })
			},
			cpuBasis: "p95", cpuObs: 200, cpuGuards: []string{"max_reduction_per_pr"},
			memBasis: "oom: peak × 1.3", memObs: 320 * mi, memGuards: []string{"oom_never_reduced"},
			cpuLimit: [2]string{"keep-ratio", "kept"}, memLimit: [2]string{"equal-to-request", "kept"}},
		{name: "throttled: cpu request not reduced, limit raised",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats) {
				setUsage(u, func(s *domain.UsageStats) { s.CPUThrottlePct = 0.3 })
			},
			cpuBasis: "p95", cpuObs: 200, cpuGuards: []string{"throttled_no_reduction"},
			memBasis: "max(p99, peak)", memObs: 320 * mi, memGuards: []string{"max_reduction_per_pr"},
			cpuLimit: [2]string{"keep-ratio", "raised"}, memLimit: [2]string{"equal-to-request", "lowered"}},
		{name: "a change under the noise threshold is not made",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats) {
				w.Containers[0].Current.CPURequestMilli = 240
				setUsage(u, func(s *domain.UsageStats) { s.CPUP95Milli = 200 })
			},
			cpuBasis: "p95", cpuObs: 200, cpuGuards: []string{"min_change"},
			memBasis: "max(p99, peak)", memObs: 320 * mi, memGuards: []string{"max_reduction_per_pr"},
			cpuLimit: [2]string{"keep-ratio", "kept"}, memLimit: [2]string{"equal-to-request", "lowered"}},
		{name: "no limits: outcome none",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats) {
				w.Containers[0].Current.CPULimitMilli, w.Containers[0].Current.MemLimitBytes = 0, 0
			},
			cpuBasis: "p95", cpuObs: 200, cpuGuards: []string{"max_reduction_per_pr"},
			memBasis: "max(p99, peak)", memObs: 320 * mi, memGuards: []string{"max_reduction_per_pr"},
			cpuLimit: [2]string{"keep-ratio", "none"}, memLimit: [2]string{"equal-to-request", "none"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, u := base()
			if tt.mutate != nil {
				tt.mutate(&w, u)
			}
			p := DefaultPolicy()
			p.MinMonthlySaving = 0
			r := Recommend(w, u, p, testRates)
			if len(r.Containers) == 0 || r.Containers[0].Receipt == nil {
				t.Fatalf("no receipt: skipped=%v %v", r.Skipped, r.Rejections)
			}
			c := r.Containers[0]
			rc := c.Receipt
			check := func(what string, v domain.ValueReceipt, basis string, obs, proposed int64, guards []string) {
				t.Helper()
				if v.Basis != basis || v.Observed != obs || v.Proposed != proposed || !slices.Equal(v.Guards, guards) || v.Target <= 0 {
					t.Errorf("%s receipt = %+v, want basis %q observed %d proposed %d guards %v\n%s", what, v, basis, obs, proposed, guards, strings.Join(c.Reasons, "\n"))
				}
			}
			check("cpu request", rc.CPURequest, tt.cpuBasis, tt.cpuObs, c.Proposed.CPURequestMilli, tt.cpuGuards)
			check("memory request", rc.MemRequest, tt.memBasis, tt.memObs, c.Proposed.MemRequestBytes, tt.memGuards)
			if rc.CPURequest.Headroom != p.CPUHeadroom || (tt.memBasis != "oom: peak × 1.3" && rc.MemRequest.Headroom != p.MemHeadroom) {
				t.Errorf("headroom = %v / %v", rc.CPURequest.Headroom, rc.MemRequest.Headroom)
			}
			if got := [2]string{rc.CPULimit.Rule, rc.CPULimit.Outcome}; got != tt.cpuLimit || rc.CPULimit.Proposed != c.Proposed.CPULimitMilli {
				t.Errorf("cpu limit receipt = %+v, want %v", rc.CPULimit, tt.cpuLimit)
			}
			if got := [2]string{rc.MemLimit.Rule, rc.MemLimit.Outcome}; got != tt.memLimit || rc.MemLimit.Proposed != c.Proposed.MemLimitBytes {
				t.Errorf("memory limit receipt = %+v, want %v", rc.MemLimit, tt.memLimit)
			}
			// A limit the cap stopped short of its rule says so.
			if rc.MemLimit.Outcome == "lowered" && rc.MemLimit.Proposed > rc.MemRequest.Proposed && !slices.Contains(rc.MemLimit.Guards, "max_reduction_per_pr") {
				t.Errorf("memory limit above the request without the cap guard: %+v", rc.MemLimit)
			}
		})
	}
}
