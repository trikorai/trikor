package verify

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/schema"
	"github.com/trikorai/trikor/internal/testutil"
)

var (
	ref    = schema.Workload{Cluster: "kind-gitsize", Namespace: "shop", Kind: "Deployment", Name: "api"}
	before = schema.Resources{CPURequestMillicores: 1000, MemoryRequestBytes: 1 << 30, MemoryLimitBytes: 1 << 30}
	expect = schema.Resources{CPURequestMillicores: 500, MemoryRequestBytes: 512 << 20, MemoryLimitBytes: 512 << 20}
	rates  = recommender.Rates{CPUCoreHour: 0.03, MemGiBHour: 0.004}
	now    = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
)

func baseline() schema.Baseline {
	return schema.Baseline{
		Schema: schema.BaselineV1, ID: "abc123", RecordedAt: "2026-12-18T12:00:00Z",
		Workloads: []schema.BaselineWorkload{{
			Workload: ref, Confidence: "high", EstimatedMonthlySavingUSD: 25.55,
			Containers: []schema.BaselineContainer{{
				Name: "app", Before: before, Expected: expect,
				Usage: schema.Usage{WindowSeconds: 14 * 86400, DataCoverage: 1, CPUP95Millicores: 300, MemoryMaxBytes: 300 << 20, Restarts: 1, CPUThrottledFraction: 0.01},
			}},
		}},
	}
}

func opts() Options {
	return Options{Window: 24 * time.Hour, MinCoverage: 0.8, ThrottleThreshold: 0.05, Now: now}
}

// healthy is post-change usage with no problems.
func healthy() domain.UsageStats {
	return domain.UsageStats{Window: 24 * time.Hour, DataCoverage: 1, CPUP95Milli: 320, MemMaxBytes: 310 << 20, CPUThrottlePct: 0.01}
}

func liveWith(r schema.Resources, u domain.UsageStats) map[schema.Workload]Live {
	return map[schema.Workload]Live{ref: {Replicas: 2, Rates: rates, Containers: map[string]LiveContainer{
		"app": {Resources: domain.Resources{CPURequestMilli: r.CPURequestMillicores, CPULimitMilli: r.CPULimitMillicores, MemRequestBytes: r.MemoryRequestBytes, MemLimitBytes: r.MemoryLimitBytes}, Usage: u},
	}}}
}

func TestEvaluate(t *testing.T) {
	tests := []struct {
		name       string
		live       map[schema.Workload]Live
		wantStatus string
		wantResult string
		wantRules  []string
		reason     string
	}{
		{"deployed and healthy", liveWith(expect, healthy()), Verified, Verified, nil, "no regression"},
		{"not deployed yet", liveWith(before, healthy()), NotDeployed, "inconclusive", nil, "still the values from before the PR"},
		{"drifted", liveWith(schema.Resources{CPURequestMillicores: 700, MemoryRequestBytes: 512 << 20, MemoryLimitBytes: 512 << 20}, healthy()), Drifted, "inconclusive", nil, "cpu 700m/-"},
		{"missing", map[schema.Workload]Live{}, Missing, "inconclusive", nil, "not found"},
		{"container gone", map[schema.Workload]Live{ref: {Replicas: 1, Containers: map[string]LiveContainer{}}}, Drifted, "inconclusive", nil, `container "app" is gone`},
		{
			name: "OOM kill is a regression", live: liveWith(expect, func() domain.UsageStats { u := healthy(); u.OOMKills, u.Restarts = 2, 2; return u }()),
			wantStatus: Regressed, wantResult: Regressed, wantRules: []string{"error:oom-kill"}, reason: "regressed",
		},
		{
			name: "throttling above threshold and worse than before", live: liveWith(expect, func() domain.UsageStats { u := healthy(); u.CPUThrottlePct = 0.12; return u }()),
			wantStatus: Regressed, wantResult: Regressed, wantRules: []string{"error:cpu-throttling"}, reason: "regressed",
		},
		{
			name: "throttling no worse than before is not a regression",
			live: liveWith(expect, func() domain.UsageStats { u := healthy(); u.CPUThrottlePct = 0.01; return u }()), wantStatus: Verified, wantResult: Verified,
		},
		{
			name: "restarts rate up is a warning", live: liveWith(expect, func() domain.UsageStats { u := healthy(); u.Restarts = 3; return u }()),
			wantStatus: Verified, wantResult: Verified, wantRules: []string{"warn:restarts"},
		},
		{
			name:       "usage above new requests and near limit are warnings",
			live:       liveWith(expect, func() domain.UsageStats { u := healthy(); u.MemMaxBytes = 480 << 20; u.CPUP95Milli = 600; return u }()),
			wantStatus: Verified, wantResult: Verified, wantRules: []string{"warn:memory-near-limit", "warn:cpu-above-request"},
		},
		{
			name: "low coverage is inconclusive", live: liveWith(expect, func() domain.UsageStats { u := healthy(); u.DataCoverage = 0.5; return u }()),
			wantStatus: InsufficientData, wantResult: "inconclusive", reason: "50% data coverage",
		},
		{
			name: "NaN coverage fails closed as inconclusive", live: liveWith(expect, func() domain.UsageStats { u := healthy(); u.DataCoverage = math.NaN(); return u }()),
			wantStatus: InsufficientData, wantResult: "inconclusive", reason: "data coverage",
		},
		{
			name: "NaN throttling fraction fails closed as inconclusive", live: liveWith(expect, func() domain.UsageStats { u := healthy(); u.CPUThrottlePct = math.NaN(); return u }()),
			wantStatus: InsufficientData, wantResult: "inconclusive", reason: "no CPU throttling data",
		},
		{
			name: "an OOM kill counts even with low coverage", live: liveWith(expect, func() domain.UsageStats {
				u := healthy()
				u.DataCoverage = 0.3
				u.OOMKills, u.Restarts = 1, 1
				return u
			}()),
			wantStatus: Regressed, wantResult: Regressed, wantRules: []string{"error:oom-kill"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := Evaluate(baseline(), tt.live, opts())
			checkEvaluate(t, v, tt.wantStatus, tt.wantResult, tt.wantRules, tt.reason)
		})
	}
}

// A healthy change is not verified when Prometheus lacks the metrics that would show its
// regression (Options.Unobserved); an observed regression still counts.
func TestEvaluateUnobserved(t *testing.T) {
	o := opts()
	o.Unobserved = []string{"Prometheus has no OOM-kill metrics"}
	v := Evaluate(baseline(), liveWith(expect, healthy()), o)
	checkEvaluate(t, v, InsufficientData, "inconclusive", nil, "Prometheus has no OOM-kill metrics")
	throttled := healthy()
	throttled.CPUThrottlePct = 0.12
	v = Evaluate(baseline(), liveWith(expect, throttled), o)
	checkEvaluate(t, v, Regressed, Regressed, []string{"error:cpu-throttling"}, "regressed")
}

func checkEvaluate(t *testing.T, v schema.Verification, wantStatus, wantResult string, wantRules []string, reason string) {
	t.Helper()
	w := v.Workloads[0]
	if w.Status != wantStatus || v.Result != wantResult {
		t.Fatalf("status %s result %s, want %s %s (%s)", w.Status, v.Result, wantStatus, wantResult, w.Reason)
	}
	var rules []string
	for _, f := range w.Findings {
		rules = append(rules, f.Severity+":"+f.Rule)
	}
	if strings.Join(rules, ",") != strings.Join(wantRules, ",") {
		t.Errorf("findings = %v, want %v", rules, wantRules)
	}
	if !strings.Contains(w.Reason, reason) {
		t.Errorf("reason = %q, want %q", w.Reason, reason)
	}
	if strings.Contains(w.Reason, "NaN%") {
		t.Errorf("literal NaN%% leaked into reason = %q", w.Reason)
	}
	if (w.Rollback != nil) != (w.Status == Regressed) {
		t.Errorf("rollback = %+v for status %s", w.Rollback, w.Status)
	}
}

func TestRequestedVerification(t *testing.T) {
	// Deployed: -500m and -512Mi per pod × 2 live replicas.
	r := Evaluate(baseline(), liveWith(expect, healthy()), opts()).Requested
	if r.ExpectedCPUChangeMillicores != -1000 || r.LiveCPUChangeMillicores != -1000 || r.LiveMemoryChangeBytes != -1<<30 {
		t.Errorf("deployed: %+v", r)
	}
	// (0.5 × 0.03 + 0.5 × 0.004) × 2 × 730 = 24.82
	if r.EstimatedMonthlySavingUSD != 24.82 || r.RecordedMonthlySavingUSD != 25.55 || r.Kind != "estimate" {
		t.Errorf("cost: %+v", r)
	}
	// Not deployed: nothing changed live.
	r = Evaluate(baseline(), liveWith(before, healthy()), opts()).Requested
	if r.ExpectedCPUChangeMillicores != -1000 || r.LiveCPUChangeMillicores != 0 || r.EstimatedMonthlySavingUSD != 0 {
		t.Errorf("not deployed: %+v", r)
	}
	v := Evaluate(baseline(), liveWith(expect, healthy()), opts())
	if v.VerifiedBilling.Available || v.ReclaimableInfrastructure.Available {
		t.Error("billing and reclaimable savings must stay unavailable")
	}
}

func TestRollbackRestoresBefore(t *testing.T) {
	u := healthy()
	u.OOMKills, u.Restarts = 1, 1
	w := Evaluate(baseline(), liveWith(expect, u), opts()).Workloads[0]
	if w.Rollback == nil || len(w.Rollback.Containers) != 1 || w.Rollback.Containers[0].Restore != before {
		t.Fatalf("rollback = %+v", w.Rollback)
	}
	if !strings.Contains(w.Rollback.Advice, "never changes the cluster") {
		t.Errorf("advice = %q", w.Rollback.Advice)
	}
}

func TestVerificationJSONGolden(t *testing.T) {
	u := healthy()
	u.OOMKills, u.Restarts, u.MemMaxBytes = 1, 1, 512<<20
	o := opts()
	o.WindowNotes = []string{"window clamped to 24h0m0s (time since the baseline was recorded)"}
	var b bytes.Buffer
	if err := schema.Encode(&b, Evaluate(baseline(), liveWith(expect, u), o)); err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "schema/verification-v1.json", b.Bytes())
}

// A workload's profile thresholds win (stateful: minCoverage 0.90).
func TestPerWorkloadThresholds(t *testing.T) {
	u := healthy()
	u.DataCoverage = 0.85
	live := liveWith(expect, u)
	if w := Evaluate(baseline(), live, opts()).Workloads[0]; w.Status != Verified {
		t.Errorf("base threshold 0.80: %s", w.Status)
	}
	l := live[ref]
	l.MinCoverage = 0.9
	live[ref] = l
	if w := Evaluate(baseline(), live, opts()).Workloads[0]; w.Status != InsufficientData {
		t.Errorf("profile threshold 0.90: %s", w.Status)
	}
}
