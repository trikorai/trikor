package prom

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// Step is the subquery resolution; also the expected sample interval for coverage.
const Step = 5 * time.Minute

// Querier runs an instant query. Implemented by *Client; faked in tests.
type Querier interface {
	Query(ctx context.Context, query string, ts time.Time) ([]Sample, error)
}

// Source implements the MetricsSource seam (docs/architecture.md §5, §6.2).
type Source struct {
	q     Querier
	now   func() time.Time
	limit int // queries in flight per Usage call; 0 or 1 = one at a time
}

// WithQueryConcurrency lets each Usage call run up to n of its queries at once (bounded: the
// caller already runs several containers in parallel, and Prometheus is often shared).
func (s *Source) WithQueryConcurrency(n int) *Source {
	s.limit = n
	return s
}

// NewSource returns a Source. now may be nil (defaults to time.Now).
func NewSource(q Querier, now func() time.Time) *Source {
	if now == nil {
		now = time.Now
	}
	return &Source{q: q, now: now}
}

// Usage returns usage stats for one container of a workload over window.
// Per-pod percentiles are aggregated with max (conservative), never averaged.
func (s *Source) Usage(ctx context.Context, w domain.WorkloadRef, container string, window time.Duration) (domain.UsageStats, error) {
	if window < Step {
		return domain.UsageStats{}, fmt.Errorf("usage %s/%s: window %s is shorter than the %s step", w, container, window, Step)
	}
	qs := Queries(w, container, window)
	vals, err := s.runAll(ctx, qs, s.now())
	if err != nil {
		return domain.UsageStats{}, fmt.Errorf("usage %s/%s %w", w, container, err)
	}

	out := statsFrom(vals, window)
	// GPU is report-only (§17). Missing DCGM is fine; AttachGPU leaves GPU nil.
	if err := s.AttachGPU(ctx, w, container, window, &out); err != nil {
		return domain.UsageStats{}, err
	}
	return out, nil
}

// runAll evaluates qs at one instant, at most s.limit at a time. Every query runs (failures are
// rare, and cancelling siblings would make the reported error depend on timing): the error is
// always the earliest failing query in qs order. The caller's context still stops them all.
func (s *Source) runAll(ctx context.Context, qs []NamedQuery, at time.Time) (map[string]float64, error) {
	vals := make([]float64, len(qs))
	errs := make([]error, len(qs))
	sem := make(chan struct{}, max(1, s.limit))
	var wg sync.WaitGroup
	for i, q := range qs {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			vals[i], errs[i] = s.scalar(ctx, q.PromQL, at)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("%s: %w", qs[i].Name, err)
		}
	}
	out := make(map[string]float64, len(qs))
	for i, q := range qs {
		out[q.Name] = vals[i]
	}
	return out, nil
}

// statsFrom turns the queries' values (by NamedQuery name) into usage stats. Shared by Usage and
// NamespaceUsage, so both engines round the same way.
func statsFrom(vals map[string]float64, window time.Duration) domain.UsageStats {
	expected := float64(window / Step)
	return domain.UsageStats{
		Window:         window,
		DataCoverage:   math.Min(1, vals["coverage"]/expected),
		CPUP50Milli:    cores(vals["cpu_p50"]),
		CPUP95Milli:    cores(vals["cpu_p95"]),
		CPUP99Milli:    cores(vals["cpu_p99"]),
		CPUMaxMilli:    cores(vals["cpu_max"]),
		MemP50Bytes:    int64(math.Ceil(vals["mem_p50"])),
		MemP95Bytes:    int64(math.Ceil(vals["mem_p95"])),
		MemP99Bytes:    int64(math.Ceil(vals["mem_p99"])),
		MemMaxBytes:    int64(math.Ceil(vals["mem_max"])),
		OOMKills:       int(math.Round(vals["oom_kills"])),
		Restarts:       int(math.Round(vals["restarts"])),
		CPUThrottlePct: vals["throttle"],
	}
}

// scalar returns the single value of an aggregated query; empty or NaN results are 0.
func (s *Source) scalar(ctx context.Context, q string, at time.Time) (float64, error) {
	samples, err := s.q.Query(ctx, q, at)
	if err != nil {
		return 0, err
	}
	if len(samples) == 0 || math.IsNaN(samples[0].Value) || math.IsInf(samples[0].Value, 0) {
		return 0, nil
	}
	return samples[0].Value, nil
}

// cores converts CPU cores to millicores, rounding up so usage is never understated.
func cores(v float64) int64 { return int64(math.Ceil(v * 1000)) }

// NamedQuery is one PromQL query and the stat it fills.
type NamedQuery struct {
	Name   string
	PromQL string
}

// Queries builds the PromQL for one container. Exported so the exact queries are testable and documentable.
func Queries(w domain.WorkloadRef, container string, window time.Duration) []NamedQuery {
	sel := fmt.Sprintf(`namespace=%s,container=%s,pod=~%s`,
		strconv.Quote(w.Namespace), strconv.Quote(container), strconv.Quote(PodRegex(w)))
	win := promDuration(window)
	step := promDuration(Step)
	sub := "[" + win + ":" + step + "]"

	// Pods that match the name pattern but belong to another owner (kube-state-metrics'
	// kube_pod_owner): a Job api-db's pods are not Deployment api's. Without kube-state-metrics
	// the set is empty, and pods match by name alone.
	pods := fmt.Sprintf(`namespace=%s,pod=~%s`, strconv.Quote(w.Namespace), strconv.Quote(PodRegex(w)))
	own := pods + "," + ownerSelector(w)
	other := fmt.Sprintf(`(group by (pod) (kube_pod_owner{%s}) unless on (pod) group by (pod) (kube_pod_owner{%s}))`, pods, own)
	otherInWin := fmt.Sprintf(`(group by (pod) (max_over_time(kube_pod_owner{%s}[%s])) unless on (pod) group by (pod) (max_over_time(kube_pod_owner{%s}[%s])))`, pods, win, own, win)
	ours := func(perPod string) string { return "(" + perPod + " unless on (pod) " + other + ")" }

	cpu := ours(fmt.Sprintf(`sum by (pod) (rate(container_cpu_usage_seconds_total{%s}[5m]))`, sel))
	mem := ours(fmt.Sprintf(`max by (pod) (container_memory_working_set_bytes{%s})`, sel))
	throttle := ours(fmt.Sprintf(`sum by (pod) (rate(container_cpu_cfs_throttled_periods_total{%s}[5m])) / sum by (pod) (rate(container_cpu_cfs_periods_total{%s}[5m]))`, sel, sel))
	q := func(fn, inner string) string { return fmt.Sprintf(`max(%s((%s)%s))`, fn, inner, sub) }
	qq := func(p, inner string) string { return fmt.Sprintf(`max(quantile_over_time(%s, (%s)%s))`, p, inner, sub) }

	return []NamedQuery{
		{"cpu_p50", qq("0.5", cpu)},
		{"cpu_p95", qq("0.95", cpu)},
		{"cpu_p99", qq("0.99", cpu)},
		{"cpu_max", q("max_over_time", cpu)},
		{"mem_p50", qq("0.5", mem)},
		{"mem_p95", qq("0.95", mem)},
		{"mem_p99", qq("0.99", mem)},
		// The peak reads every raw sample: an instant lookup per 5m step (as the percentiles use)
		// misses a spike between two steps, and the request must cover the real peak.
		{"mem_max", fmt.Sprintf(`max(max by (pod) (max_over_time(container_memory_working_set_bytes{%s}[%s])) unless on (pod) %s)`, sel, win, otherInWin)},
		{"throttle", q("avg_over_time", throttle)},
		// Collapse pods so rollouts (new pod names) don't reduce coverage.
		{"coverage", fmt.Sprintf(`count_over_time((sum(%s))%s)`, cpu, sub)},
		{"restarts", fmt.Sprintf(`sum(increase(kube_pod_container_status_restarts_total{%s}[%s]) unless on (pod) %s)`, sel, win, otherInWin)},
		// Restarts of containers whose last termination (at any point in the window) was OOMKilled.
		{"oom_kills", fmt.Sprintf(`sum((increase(kube_pod_container_status_restarts_total{%s}[%s]) and on (namespace, pod, container) max_over_time(kube_pod_container_status_last_terminated_reason{reason="OOMKilled",%s}[%s]) > 0) unless on (pod) %s)`, sel, win, sel, win, otherInWin)},
	}
}

// ownerSelector matches kube_pod_owner series whose owner is w: a Deployment's pods belong to
// its ReplicaSets (<name>-<hash>, no further "-"), a CronJob's to its Jobs (<name>-<minutes>).
func ownerSelector(w domain.WorkloadRef) string {
	name := regexp.QuoteMeta(w.Name)
	switch w.Kind {
	case domain.Deployment:
		return `owner_kind="ReplicaSet",owner_name=~` + strconv.Quote(name+`-[a-z0-9]+`)
	case domain.CronJob:
		return `owner_kind="Job",owner_name=~` + strconv.Quote(name+`-[0-9]+`)
	case domain.StatefulSet:
		return `owner_kind="StatefulSet",owner_name=` + strconv.Quote(w.Name)
	case domain.Job:
		return `owner_kind="Job",owner_name=` + strconv.Quote(w.Name)
	default:
		return `owner_kind="DaemonSet",owner_name=` + strconv.Quote(w.Name)
	}
}

// PodRegex matches the pods a workload owns, by the controller's naming scheme.
func PodRegex(w domain.WorkloadRef) string {
	name := regexp.QuoteMeta(w.Name)
	switch w.Kind {
	case domain.Deployment:
		return name + `-[a-z0-9]+-[a-z0-9]+` // <name>-<rs-hash>-<suffix>
	case domain.StatefulSet:
		return name + `-[0-9]+` // <name>-<ordinal>
	case domain.CronJob:
		return name + `-[0-9]+-[a-z0-9]+` // <cronjob>-<schedule time>-<suffix>
	case domain.Job:
		return name + `-([0-9]+-)?[a-z0-9]+` // <job>-<suffix>, indexed: <job>-<index>-<suffix>
	default:
		return name + `-[a-z0-9]+` // DaemonSet: <name>-<suffix>
	}
}

// promDuration formats d as whole seconds, which PromQL always accepts.
func promDuration(d time.Duration) string {
	return strconv.FormatInt(int64(d/time.Second), 10) + "s"
}
