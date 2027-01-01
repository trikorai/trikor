package prom

import (
	"context"
	"fmt"
	"slices"
)

// Metric families trikor reads, by what is lost without them. A collector (Grafana Alloy, an
// agent with an allowlist) may drop any of them; a missing family reads as zero, so it is
// checked first (MissingMetrics) rather than trusted.
var (
	// UsageMetrics: without both, usage cannot be measured at all.
	UsageMetrics = []string{"container_cpu_usage_seconds_total", "container_memory_working_set_bytes"}
	// ThrottleMetrics: without them, CPU throttling is unknown (cAdvisor exports them only for
	// containers with a CPU limit).
	ThrottleMetrics = []string{"container_cpu_cfs_throttled_periods_total", "container_cpu_cfs_periods_total"}
	// OOMMetrics: without them, OOM kills and restarts are unknown (kube-state-metrics).
	OOMMetrics = []string{"kube_pod_container_status_restarts_total", "kube_pod_container_status_last_terminated_reason"}
	// OwnerMetric: without it, pods are matched by name alone (kube-state-metrics).
	OwnerMetric = "kube_pod_owner"
)

// preflightLookback is how far back a family must have a series to count as present.
const preflightLookback = "10m"

func preflightQueries() []NamedQuery {
	var qs []NamedQuery
	for _, m := range slices.Concat(UsageMetrics, ThrottleMetrics, OOMMetrics, []string{OwnerMetric}) {
		qs = append(qs, NamedQuery{Name: m, PromQL: fmt.Sprintf("count(last_over_time(%s{}[%s]))", m, preflightLookback)})
	}
	return qs
}

// MissingMetrics returns the families above with no series in the last 10 minutes (through the
// selector, when one is set), sorted. One query per family.
func (s *Source) MissingMetrics(ctx context.Context) ([]string, error) {
	qs := preflightQueries()
	vals, err := s.runAll(ctx, qs, s.now())
	if err != nil {
		return nil, fmt.Errorf("check which metrics Prometheus has: %w", err)
	}
	var missing []string
	for _, q := range qs {
		if vals[q.Name] <= 0 {
			missing = append(missing, q.Name)
		}
	}
	slices.Sort(missing)
	return missing, nil
}
