package recommender

import (
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

// noRequests is base() with the container's requests and limits removed (BestEffort).
func noRequests() (domain.Workload, map[string]domain.UsageStats) {
	w, u := base()
	w.Containers[0].Current = domain.Resources{}
	return w, u
}

func TestMissingRequests(t *testing.T) {
	propose := func(p *Policy) { p.MissingRequests = "propose" }
	tests := []struct {
		name       string
		mutate     func(w *domain.Workload, u map[string]domain.UsageStats, p *Policy)
		wantSkip   string
		want       domain.Resources
		wantQoS    string
		wantConf   domain.Confidence
		wantReason string // substring in container 0 reasons
	}{
		{
			name:     "leave (default): skipped with a hint, never 'right-sized'",
			mutate:   func(*domain.Workload, map[string]domain.UsageStats, *Policy) {},
			wantSkip: "no requests set; trikor leaves them alone unless policy.missingRequests is propose",
		},
		{
			name: "propose: requests from usage, no limits added, BestEffort → Burstable",
			// cpu p95 200m × 1.15 = 230m; memory max(300, 320)Mi × 1.2 = 384Mi.
			mutate:  func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) { propose(p) },
			want:    domain.Resources{CPURequestMilli: 230, MemRequestBytes: 384 * mi},
			wantQoS: "BestEffort → Burstable", wantConf: domain.Medium,
			wantReason: "cpu: no request set — proposing 230m (p95 200m, +15% headroom)",
		},
		{
			name: "propose with cpuLimits=match-request still adds no limit",
			mutate: func(_ *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				propose(p)
				p.CPULimits = "match-request"
			},
			want:    domain.Resources{CPURequestMilli: 230, MemRequestBytes: 384 * mi},
			wantQoS: "BestEffort → Burstable", wantConf: domain.Medium,
		},
		{
			name: "limits-only container: its request is the limit, left alone",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				propose(p)
				p.MinMonthlySaving = 0 // the point here is cpu; the memory saving alone is small
				w.Containers[0].Current = domain.Resources{CPULimitMilli: 500, MemRequestBytes: gi, MemLimitBytes: gi}
			},
			// memory is rightsized as usual (512Mi after the 50% cap); cpu stays limit-only.
			want:       domain.Resources{CPULimitMilli: 500, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
			wantConf:   domain.High,
			wantReason: "cpu: no request but a limit of 500m",
		},
		{
			name: "OOMKilled: memory from the OOM rule",
			mutate: func(_ *domain.Workload, u map[string]domain.UsageStats, p *Policy) {
				propose(p)
				setUsage(u, func(s *domain.UsageStats) { s.OOMKills = 1 })
			},
			want:    domain.Resources{CPURequestMilli: 230, MemRequestBytes: 416 * mi}, // 320Mi × 1.3 (oomMemFactor)
			wantQoS: "BestEffort → Burstable", wantConf: domain.Low,
		},
		{
			name: "LimitRange already sets requests: no QoS change",
			mutate: func(w *domain.Workload, _ map[string]domain.UsageStats, p *Policy) {
				propose(p)
				w.Containers[0].PodRequests = domain.Resources{CPURequestMilli: 100, MemRequestBytes: 128 * mi}
			},
			want: domain.Resources{CPURequestMilli: 230, MemRequestBytes: 384 * mi}, wantConf: domain.Medium,
			wantReason: "LimitRange default currently applies",
		},
		{
			name: "another container has requests: the pod is Burstable already",
			mutate: func(w *domain.Workload, u map[string]domain.UsageStats, p *Policy) {
				propose(p)
				w.Containers = append(w.Containers, domain.Container{Name: "sidecar", Current: domain.Resources{CPURequestMilli: 50, MemRequestBytes: 64 * mi}})
				u["sidecar"] = domain.UsageStats{DataCoverage: 1, CPUP95Milli: 40, MemP99Bytes: 50 * mi, MemMaxBytes: 50 * mi}
			},
			want: domain.Resources{CPURequestMilli: 230, MemRequestBytes: 384 * mi}, wantConf: domain.Medium,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, u := noRequests()
			p := DefaultPolicy()
			tt.mutate(&w, u, &p)
			rec := Recommend(w, u, p, testRates)
			if tt.wantSkip != "" {
				if !rec.Skipped || !strings.Contains(string(rec.SkipReason), tt.wantSkip) {
					t.Fatalf("skip = %v %q, want %q", rec.Skipped, rec.SkipReason, tt.wantSkip)
				}
				return
			}
			if rec.Skipped {
				t.Fatalf("unexpected skip: %v", rec.Rejections)
			}
			c := rec.Containers[0]
			if c.Proposed != tt.want {
				t.Errorf("proposed = %+v, want %+v", c.Proposed, tt.want)
			}
			if rec.QoSChange != tt.wantQoS {
				t.Errorf("QoSChange = %q, want %q", rec.QoSChange, tt.wantQoS)
			}
			if rec.Confidence != tt.wantConf {
				t.Errorf("confidence = %s (%v), want %s", rec.Confidence, rec.ConfidenceReasons, tt.wantConf)
			}
			if tt.wantReason != "" && !strings.Contains(strings.Join(c.Reasons, "\n"), tt.wantReason) {
				t.Errorf("reasons %q missing %q", c.Reasons, tt.wantReason)
			}
		})
	}
}

// Cost is measured from what the pod reserves today: with a LimitRange default the saving is
// proposed − default, not proposed − 0; a container left unchanged contributes nothing.
func TestMissingRequestsCost(t *testing.T) {
	w, u := noRequests()
	p := DefaultPolicy()
	p.MissingRequests = "propose"
	fresh := Recommend(w, u, p, testRates)
	w.Containers[0].PodRequests = domain.Resources{CPURequestMilli: 100, MemRequestBytes: 128 * mi}
	withDefault := Recommend(w, u, p, testRates)
	// (0.23 core × 0.03 + 0.375 GiB × 0.004) × 2 replicas × 730 h = 12.26 more requested.
	if fresh.MonthlySavings > -12.2 || fresh.MonthlySavings < -12.3 {
		t.Errorf("from nothing: saving = %.2f, want ≈ -12.26", fresh.MonthlySavings)
	}
	if !(withDefault.MonthlySavings > fresh.MonthlySavings) {
		t.Errorf("a LimitRange default already reserves part of it: %.2f must be > %.2f", withDefault.MonthlySavings, fresh.MonthlySavings)
	}
	if withDefault.CPURequestChangeMilli != (230-100)*2 {
		t.Errorf("request change = %dm, want %dm (from the admitted 100m)", withDefault.CPURequestChangeMilli, (230-100)*2)
	}
}
