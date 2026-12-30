package prom

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// Key names one container of one workload.
type Key struct {
	Workload  domain.WorkloadRef
	Container string
}

// BatchQueries builds one namespace's queries. Each returns a series per (pod, container), so a
// namespace costs a fixed number of queries instead of 12 per container. They are Queries'
// inner expressions without the per-workload pod selector, owner exclusion and cross-pod max:
// NamespaceUsage applies those in Go with the same rules. Exported to be testable.
func BatchQueries(namespace string, window time.Duration) []NamedQuery {
	sel := fmt.Sprintf(`namespace=%s,container!=""`, strconv.Quote(namespace))
	win := promDuration(window)
	sub := "[" + win + ":" + promDuration(Step) + "]"
	cpu := fmt.Sprintf(`sum by (pod, container) (rate(container_cpu_usage_seconds_total{%s}[5m]))`, sel)
	mem := fmt.Sprintf(`max by (pod, container) (container_memory_working_set_bytes{%s})`, sel)
	throttle := fmt.Sprintf(`sum by (pod, container) (rate(container_cpu_cfs_throttled_periods_total{%s}[5m])) / sum by (pod, container) (rate(container_cpu_cfs_periods_total{%s}[5m]))`, sel, sel)
	q := func(fn, inner string) string { return fmt.Sprintf(`%s((%s)%s)`, fn, inner, sub) }
	qq := func(p, inner string) string { return fmt.Sprintf(`quantile_over_time(%s, (%s)%s)`, p, inner, sub) }
	ns := strconv.Quote(namespace)
	return []NamedQuery{
		{"cpu_p50", qq("0.5", cpu)},
		{"cpu_p95", qq("0.95", cpu)},
		{"cpu_p99", qq("0.99", cpu)},
		{"cpu_max", q("max_over_time", cpu)},
		{"mem_p50", qq("0.5", mem)},
		{"mem_p95", qq("0.95", mem)},
		{"mem_p99", qq("0.99", mem)},
		{"mem_max", fmt.Sprintf(`max by (pod, container) (max_over_time(container_memory_working_set_bytes{%s}[%s]))`, sel, win)},
		{"throttle", q("avg_over_time", throttle)},
		{"restarts", fmt.Sprintf(`sum by (pod, container) (increase(kube_pod_container_status_restarts_total{%s}[%s]))`, sel, win)},
		{"oom_kills", fmt.Sprintf(`sum by (pod, container) (increase(kube_pod_container_status_restarts_total{%s}[%s]) and on (namespace, pod, container) max_over_time(kube_pod_container_status_last_terminated_reason{reason="OOMKilled",%s}[%s]) > 0)`, sel, win, sel, win)},
		{"owners", fmt.Sprintf(`max by (pod, owner_kind, owner_name) (max_over_time(kube_pod_owner{namespace=%s}[%s]))`, ns, win)},
		{"gpu_requested", fmt.Sprintf(`sum by (pod, container) (kube_pod_container_resource_requests{namespace=%s,resource="nvidia_com_gpu",unit="integer"})`, ns)},
	}
}

// statKinds says how each batched stat combines across a workload's pods, as Queries does in
// PromQL: the busiest pod (max) for usage, the total (sum) for restarts and GPU requests.
var statKinds = map[string]bool{ // true = sum
	"cpu_p50": false, "cpu_p95": false, "cpu_p99": false, "cpu_max": false,
	"mem_p50": false, "mem_p95": false, "mem_p99": false, "mem_max": false, "throttle": false,
	"restarts": true, "oom_kills": true, "gpu_requested": true,
}

// NamespaceUsage returns the usage of every container of ws, all in namespace ns, in a fixed
// number of queries plus one coverage query per container (coverage counts the steps where any of
// a workload's pods ran, which per-pod series cannot rebuild). Values equal Usage's.
//
// Usage drops another owner's pods step by step (kube_pod_owner at each step), which per-pod
// series over the window cannot rebuild. So a workload whose pod-name pattern also matches a pod
// that another controller owned in the window (a Job api-db next to a Deployment api) is read
// with Usage itself; every other workload's pods are all its own, and the batch is exact.
func (s *Source) NamespaceUsage(ctx context.Context, ns string, ws []domain.Workload, window time.Duration) (map[Key]domain.UsageStats, error) {
	if window < Step {
		return nil, fmt.Errorf("usage %s: window %s is shorter than the %s step", ns, window, Step)
	}
	out := map[Key]domain.UsageStats{}
	if !slices.ContainsFunc(ws, func(w domain.Workload) bool { return len(w.Containers) > 0 }) {
		return out, nil
	}
	at := s.now()
	vecs, err := s.runAllVec(ctx, BatchQueries(ns, window), at)
	if err != nil {
		return nil, fmt.Errorf("usage of namespace %s %w", ns, err)
	}
	owners := map[string][][2]string{} // pod → its owners (kind, name) seen in the window
	for _, smp := range vecs["owners"] {
		p := smp.Labels["pod"]
		owners[p] = append(owners[p], [2]string{smp.Labels["owner_kind"], smp.Labels["owner_name"]})
	}
	type job struct {
		key  Key
		pods *regexp.Regexp
	}
	var jobs []job
	var covQs []NamedQuery
	for _, w := range ws {
		if len(w.Containers) == 0 {
			continue
		}
		pods := regexp.MustCompile(`^(?:` + PodRegex(w.Ref) + `)$`)
		if sharesPods(w.Ref, pods, owners) {
			for _, c := range w.Containers {
				u, err := s.Usage(ctx, w.Ref, c.Name, window)
				if err != nil {
					return nil, err
				}
				out[Key{w.Ref, c.Name}] = u
			}
			continue
		}
		for _, c := range w.Containers {
			cq, err := coverageQuery(w.Ref, c.Name, window)
			if err != nil {
				return nil, err
			}
			covQs = append(covQs, NamedQuery{Name: strconv.Itoa(len(jobs)), PromQL: cq})
			jobs = append(jobs, job{Key{w.Ref, c.Name}, pods})
		}
	}
	cov, err := s.runAll(ctx, covQs, at)
	if err != nil {
		return nil, fmt.Errorf("usage of namespace %s coverage %w", ns, err)
	}
	for i, j := range jobs {
		mine := func(smp Sample) bool {
			return smp.Labels["container"] == j.key.Container && j.pods.MatchString(smp.Labels["pod"])
		}
		vals := map[string]float64{"coverage": cov[strconv.Itoa(i)]}
		for name, sum := range statKinds {
			vals[name] = combine(vecs[name], mine, sum)
		}
		u := statsFrom(vals, window)
		gpus := int64(math.Round(vals["gpu_requested"]))
		if err := s.attachGPUWith(ctx, j.key.Workload, j.key.Container, window, gpus, at, &u); err != nil {
			return nil, err
		}
		out[j.key] = u
	}
	return out, nil
}

// sharesPods reports whether a pod that w's name pattern matches had an owner other than w in
// the window (kube-state-metrics' kube_pod_owner). Pods without a record match by name alone, as
// in Queries.
func sharesPods(w domain.WorkloadRef, pods *regexp.Regexp, owners map[string][][2]string) bool {
	ours := ownerMatch(w)
	for p, os := range owners {
		if !pods.MatchString(p) {
			continue
		}
		for _, o := range os {
			if !ours(o[0], o[1]) {
				return true
			}
		}
	}
	return false
}

// combine folds the samples keep selects, as PromQL's max or sum would, then as scalar reads the
// result: max skips NaN unless every value is NaN; a NaN or infinite result (or none) is 0.
func combine(samples []Sample, keep func(Sample) bool, sum bool) float64 {
	acc, seen := 0.0, false
	for _, smp := range samples {
		if !keep(smp) {
			continue
		}
		v := smp.Value
		switch {
		case sum:
			acc += v
		case math.IsNaN(v):
			if !seen {
				acc = v
			}
		case !seen || math.IsNaN(acc) || v > acc:
			acc = v
		}
		seen = true
	}
	if math.IsNaN(acc) || math.IsInf(acc, 0) {
		return 0
	}
	return acc
}

// coverageQuery is Queries' coverage query for one container.
func coverageQuery(w domain.WorkloadRef, container string, window time.Duration) (string, error) {
	for _, q := range Queries(w, container, window) {
		if q.Name == "coverage" {
			return q.PromQL, nil
		}
	}
	return "", fmt.Errorf("usage %s/%s: no coverage query", w, container)
}

// ownerMatch is ownerSelector in Go: whether a kube_pod_owner (kind, name) is w.
func ownerMatch(w domain.WorkloadRef) func(kind, name string) bool {
	name := regexp.QuoteMeta(w.Name)
	switch w.Kind {
	case domain.Deployment:
		re := regexp.MustCompile(`^` + name + `-[a-z0-9]+$`)
		return func(k, n string) bool { return k == "ReplicaSet" && re.MatchString(n) }
	case domain.CronJob:
		re := regexp.MustCompile(`^` + name + `-[0-9]+$`)
		return func(k, n string) bool { return k == "Job" && re.MatchString(n) }
	case domain.StatefulSet:
		return func(k, n string) bool { return k == "StatefulSet" && n == w.Name }
	case domain.Job:
		return func(k, n string) bool { return k == "Job" && n == w.Name }
	default:
		return func(k, n string) bool { return k == "DaemonSet" && n == w.Name }
	}
}

// runAllVec evaluates qs at one instant like runAll, keeping every series of each result.
func (s *Source) runAllVec(ctx context.Context, qs []NamedQuery, at time.Time) (map[string][]Sample, error) {
	results := make([][]Sample, len(qs))
	errs := make([]error, len(qs))
	sem := make(chan struct{}, max(1, s.limit))
	var wg sync.WaitGroup
	for i, q := range qs {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			results[i], errs[i] = s.q.Query(ctx, q.PromQL, at)
		}()
	}
	wg.Wait()
	out := make(map[string][]Sample, len(qs))
	for i, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("%s: %w", qs[i].Name, err)
		}
		out[qs[i].Name] = results[i]
	}
	return out, nil
}
