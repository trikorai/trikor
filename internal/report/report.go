// Package report renders a shareable waste audit (HTML, Markdown, JSON) from recommendations.
//
// It only displays numbers it is given: savings and idle cost come from internal/recommender,
// and this package merely sums them per namespace. It performs no I/O besides the io.Writer.
package report

import (
	"cmp"
	"slices"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// IdleRow is the idle (requested but unused) monthly cost of one container,
// as computed by recommender.IdleMonthlyBreakdown.
type IdleRow struct {
	Workload    domain.WorkloadRef
	Container   string
	MonthlyCost float64 // CPUCost + MemCost
	CPUCost     float64 // USD/month
	MemCost     float64 // USD/month
}

// GPURow is report-only idle/underused GPU evidence (architecture §17). No PRs.
type GPURow struct {
	Workload     domain.WorkloadRef
	Container    string
	Requested    int64
	UtilP95Pct   float64
	IdleHoursPct float64
	MonthlyCost  float64 // from pricing.GPUIdleMonthly
}

// Data is the input to every renderer.
type Data struct {
	GeneratedAt     time.Time
	Window          string // e.g. "14d"; display only
	Cluster         string // e.g. "kind-gitsize"; display only
	Recommendations []domain.Recommendation
	Skipped         []domain.Recommendation
	Idle            []IdleRow // optional
	GPU             []GPURow  // optional, report-only
}

// NamespaceTotal sums the shown recommendations and idle rows of one namespace.
type NamespaceTotal struct {
	Namespace  string
	Workloads  int     // recommendations shown
	Saving     float64 // USD/month
	IdleCost   float64 // USD/month (CPU + memory)
	IdleCPU    float64
	IdleMemory float64
}

// Summary is Data plus the sums the renderers display. Slices are sorted deterministically.
type Summary struct {
	Data
	TotalSaving  float64
	TotalIdle    float64
	TotalIdleCPU float64
	TotalIdleMem float64
	TotalGPU     float64
	ByNamespace  []NamespaceTotal
}

// Summarize sorts a copy of d (biggest saving / idle cost first, then by name) and computes totals.
func Summarize(d Data) Summary {
	s := Summary{Data: d}
	s.Recommendations = slices.Clone(d.Recommendations)
	s.Skipped = slices.Clone(d.Skipped)
	s.Idle = slices.Clone(d.Idle)
	s.GPU = slices.Clone(d.GPU)

	slices.SortStableFunc(s.Recommendations, func(a, b domain.Recommendation) int {
		return cmp.Or(cmp.Compare(b.MonthlySavings, a.MonthlySavings), cmp.Compare(a.Workload.String(), b.Workload.String()))
	})
	slices.SortStableFunc(s.Skipped, func(a, b domain.Recommendation) int {
		return cmp.Compare(a.Workload.String(), b.Workload.String())
	})
	slices.SortStableFunc(s.Idle, func(a, b IdleRow) int {
		return cmp.Or(cmp.Compare(b.MonthlyCost, a.MonthlyCost), cmp.Compare(a.Workload.String(), b.Workload.String()), cmp.Compare(a.Container, b.Container))
	})
	slices.SortStableFunc(s.GPU, func(a, b GPURow) int {
		return cmp.Or(cmp.Compare(b.MonthlyCost, a.MonthlyCost), cmp.Compare(a.Workload.String(), b.Workload.String()), cmp.Compare(a.Container, b.Container))
	})

	byNS := map[string]*NamespaceTotal{}
	get := func(ns string) *NamespaceTotal {
		if byNS[ns] == nil {
			byNS[ns] = &NamespaceTotal{Namespace: ns}
		}
		return byNS[ns]
	}
	for _, r := range s.Recommendations {
		t := get(r.Workload.Namespace)
		t.Workloads++
		t.Saving += r.MonthlySavings
		s.TotalSaving += r.MonthlySavings
	}
	for _, r := range s.Idle {
		t := get(r.Workload.Namespace)
		t.IdleCost += r.MonthlyCost
		t.IdleCPU += r.CPUCost
		t.IdleMemory += r.MemCost
		s.TotalIdle += r.MonthlyCost
		s.TotalIdleCPU += r.CPUCost
		s.TotalIdleMem += r.MemCost
	}
	for _, r := range s.GPU {
		s.TotalGPU += r.MonthlyCost
	}
	for _, t := range byNS {
		s.ByNamespace = append(s.ByNamespace, *t)
	}
	slices.SortFunc(s.ByNamespace, func(a, b NamespaceTotal) int {
		return cmp.Or(cmp.Compare(b.Saving, a.Saving), cmp.Compare(b.IdleCost, a.IdleCost), cmp.Compare(a.Namespace, b.Namespace))
	})
	return s
}
