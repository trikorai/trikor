// Package recommender is the only place gitsize computes requests, limits, and dollar amounts.
// Everything here is a pure function (docs/architecture.md §8).
package recommender

import "github.com/gitsize/gitsize/internal/domain"

const (
	hoursPerMonth = 730
	bytesPerGiB   = 1 << 30
)

// IdleBreakdown splits idle monthly cost into CPU and memory components (USD).
type IdleBreakdown struct {
	CPU    float64
	Memory float64
}

// Total is CPU + Memory.
func (b IdleBreakdown) Total() float64 { return b.CPU + b.Memory }

// IdleMonthlyBreakdown is the monthly USD cost of requested-but-unused resources for one
// container, summed over replicas, split by resource. Idle CPU = request − p95; idle memory =
// request − max observed (memory is never considered idle below its peak). Unset requests and
// negative idle count as 0.
func IdleMonthlyBreakdown(req domain.Resources, u domain.UsageStats, replicas int32, cpuCoreHour, memGiBHour float64) IdleBreakdown {
	reps := float64(max(0, replicas)) * hoursPerMonth
	idleCores := float64(max(0, req.CPURequestMilli-u.CPUP95Milli)) / 1000
	idleGiB := float64(max(0, req.MemRequestBytes-u.MemMaxBytes)) / bytesPerGiB
	return IdleBreakdown{ // float64(...): no FMA fusion into Total(); see monthlyCost
		CPU:    float64(idleCores * cpuCoreHour * reps),
		Memory: float64(idleGiB * memGiBHour * reps),
	}
}

// IdleMonthlyCost is IdleMonthlyBreakdown(...).Total().
func IdleMonthlyCost(req domain.Resources, u domain.UsageStats, replicas int32, cpuCoreHour, memGiBHour float64) float64 {
	return IdleMonthlyBreakdown(req, u, replicas, cpuCoreHour, memGiBHour).Total()
}
