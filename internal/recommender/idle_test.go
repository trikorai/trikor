package recommender

import (
	"math"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

func TestIdleMonthlyCost(t *testing.T) {
	const cpuRate, memRate = 0.03, 0.004 // $/core-h, $/GiB-h
	tests := []struct {
		name     string
		req      domain.Resources
		usage    domain.UsageStats
		replicas int32
		want     float64
		wantCPU  float64
		wantMem  float64
	}{
		{
			name:     "cpu and memory idle",
			req:      domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 2 << 30},
			usage:    domain.UsageStats{CPUP95Milli: 200, MemMaxBytes: 1 << 30},
			replicas: 3,
			// (0.8 core × 0.03 + 1 GiB × 0.004) × 3 × 730 = 0.028 × 2190 = 61.32
			want: 61.32, wantCPU: 0.8 * 0.03 * 3 * 730, wantMem: 1 * 0.004 * 3 * 730,
		},
		{
			name:     "usage above request is not negative",
			req:      domain.Resources{CPURequestMilli: 100, MemRequestBytes: 128 << 20},
			usage:    domain.UsageStats{CPUP95Milli: 300, MemMaxBytes: 512 << 20},
			replicas: 2,
			want:     0,
		},
		{
			name:     "unset requests cost nothing",
			usage:    domain.UsageStats{CPUP95Milli: 50},
			replicas: 5,
			want:     0,
		},
		{
			name:     "memory idle measured against max, not p99",
			req:      domain.Resources{MemRequestBytes: 1 << 30},
			usage:    domain.UsageStats{MemP99Bytes: 256 << 20, MemMaxBytes: 768 << 20},
			replicas: 1,
			// 0.25 GiB × 0.004 × 730 = 0.73
			want: 0.73, wantMem: 0.73,
		},
		{
			name:     "zero replicas",
			req:      domain.Resources{CPURequestMilli: 1000},
			replicas: 0,
			want:     0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts := IdleMonthlyBreakdown(tt.req, tt.usage, tt.replicas, cpuRate, memRate)
			got := IdleMonthlyCost(tt.req, tt.usage, tt.replicas, cpuRate, memRate)
			if math.Abs(got-tt.want) > 1e-9 || math.Abs(parts.Total()-tt.want) > 1e-9 {
				t.Errorf("got %.6f parts.Total=%.6f, want %.6f", got, parts.Total(), tt.want)
			}
			if math.Abs(parts.CPU-tt.wantCPU) > 1e-9 || math.Abs(parts.Memory-tt.wantMem) > 1e-9 {
				t.Errorf("parts = %+v, want cpu=%.6f mem=%.6f", parts, tt.wantCPU, tt.wantMem)
			}
		})
	}
}
