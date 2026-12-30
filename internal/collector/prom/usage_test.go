package prom

import (
	"context"
	"errors"
	"math"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// fakeQuerier answers each PromQL string with a canned value (absent = empty vector).
type fakeQuerier struct {
	answers map[string]float64
	err     error
}

func (f fakeQuerier) Query(_ context.Context, q string, _ time.Time) ([]Sample, error) {
	if f.err != nil {
		return nil, f.err
	}
	v, ok := f.answers[q]
	if !ok {
		return nil, nil
	}
	return []Sample{{Value: v}}, nil
}

var checkout = domain.WorkloadRef{Cluster: "kind-gitsize", Namespace: "shop", Kind: domain.Deployment, Name: "checkout"}

func answers(byName map[string]float64, window time.Duration) map[string]float64 {
	out := map[string]float64{}
	for _, q := range Queries(checkout, "api", window) {
		if v, ok := byName[q.Name]; ok {
			out[q.PromQL] = v
		}
	}
	return out
}

func TestUsage(t *testing.T) {
	window := 14 * 24 * time.Hour // 4032 five-minute steps
	tests := []struct {
		name string
		vals map[string]float64
		want domain.UsageStats
	}{
		{
			name: "full data",
			vals: map[string]float64{
				"cpu_p50": 0.1, "cpu_p95": 0.2341, "cpu_p99": 0.3, "cpu_max": 0.9,
				"mem_p50": 150 << 20, "mem_p95": 200 << 20, "mem_p99": 210 << 20, "mem_max": 250<<20 + 0.4,
				"throttle": 0.02, "coverage": 4032, "restarts": 3, "oom_kills": 1.0000001,
			},
			want: domain.UsageStats{
				Window: window, DataCoverage: 1,
				CPUP50Milli: 100, CPUP95Milli: 235, CPUP99Milli: 300, CPUMaxMilli: 900, // rounded up
				MemP50Bytes: 150 << 20, MemP95Bytes: 200 << 20, MemP99Bytes: 210 << 20, MemMaxBytes: 250<<20 + 1,
				OOMKills: 1, Restarts: 3, CPUThrottlePct: 0.02,
			},
		},
		{
			name: "half coverage, no OOM series",
			vals: map[string]float64{"cpu_p95": 0.05, "coverage": 2016},
			want: domain.UsageStats{Window: window, DataCoverage: 0.5, CPUP95Milli: 50},
		},
		{
			name: "coverage capped at 1, NaN treated as 0",
			vals: map[string]float64{"coverage": 5000, "throttle": math.NaN()},
			want: domain.UsageStats{Window: window, DataCoverage: 1},
		},
		{
			name: "no data at all",
			vals: nil,
			want: domain.UsageStats{Window: window},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := NewSource(fakeQuerier{answers: answers(tt.vals, window)}, nil)
			got, err := src.Usage(context.Background(), checkout, "api", window)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestUsageError(t *testing.T) {
	src := NewSource(fakeQuerier{err: errors.New("boom")}, nil)
	_, err := src.Usage(context.Background(), checkout, "api", time.Hour)
	if err == nil || !strings.Contains(err.Error(), "shop/Deployment/checkout") {
		t.Errorf("err = %v, want workload context", err)
	}
}

func TestPodRegex(t *testing.T) {
	tests := []struct {
		ref   domain.WorkloadRef
		match []string
		miss  []string
	}{
		{domain.WorkloadRef{Kind: domain.Deployment, Name: "checkout"},
			[]string{"checkout-7d9f8b6c5-x2kqp"}, []string{"checkout-x2kqp", "checkout-api-7d9f8b6c5-x2kqp", "checkout-0"}},
		{domain.WorkloadRef{Kind: domain.StatefulSet, Name: "redis"},
			[]string{"redis-0", "redis-12"}, []string{"redis-abc", "redis-cart-0"}},
		{domain.WorkloadRef{Kind: domain.DaemonSet, Name: "node.agent"},
			[]string{"node.agent-x2kqp"}, []string{"nodexagent-x2kqp"}},
		{domain.WorkloadRef{Kind: domain.CronJob, Name: "backup"},
			[]string{"backup-29000000-x2kqp"}, []string{"backup-x2kqp", "backup-db-29000000-x2kqp"}},
		{domain.WorkloadRef{Kind: domain.Job, Name: "migrate"},
			[]string{"migrate-x2kqp", "migrate-3-x2kqp"}, []string{"migrate", "migrate-db-x2kqp-x"}},
	}
	for _, tt := range tests {
		t.Run(tt.ref.Name, func(t *testing.T) {
			re := regexp.MustCompile("^(?:" + PodRegex(tt.ref) + ")$") // PromQL regexes are fully anchored
			for _, p := range tt.match {
				if !re.MatchString(p) {
					t.Errorf("%s should match %s", re, p)
				}
			}
			for _, p := range tt.miss {
				if re.MatchString(p) {
					t.Errorf("%s should not match %s", re, p)
				}
			}
		})
	}
}

func TestQueries(t *testing.T) {
	ref := domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "web.v2"}
	qs := Queries(ref, "app", 14*24*time.Hour)
	byName := map[string]string{}
	for _, q := range qs {
		byName[q.Name] = q.PromQL
	}
	want := map[string][]string{
		"cpu_p95": {"max(quantile_over_time(0.95, ((sum by (pod) (rate(container_cpu_usage_seconds_total{", "[1209600s:300s]"},
		// The peak comes from every raw sample (a spike between subquery steps must count).
		"mem_max":   {`max(max by (pod) (max_over_time(container_memory_working_set_bytes{namespace="shop",container="app",pod=~"web\\.v2-[a-z0-9]+-[a-z0-9]+"}[1209600s])) unless on (pod) `},
		"mem_p50":   {"max(quantile_over_time(0.5, ((max by (pod) (container_memory_working_set_bytes{"},
		"coverage":  {"count_over_time((sum((sum by (pod) (rate("},
		"oom_kills": {`reason="OOMKilled"`, "[1209600s]"},
	}
	for name, subs := range want {
		for _, s := range subs {
			if !strings.Contains(byName[name], s) {
				t.Errorf("%s query missing %q:\n%s", name, s, byName[name])
			}
		}
	}
	// mem_max uses no subquery; the percentiles still sample instants (the HPA model expects
	// instant usage, and quantiles of 5-minute maxima would be biased upward).
	if strings.Contains(byName["mem_max"], ":300s]") {
		t.Errorf("mem_max must read raw samples, not a 5m subquery:\n%s", byName["mem_max"])
	}
	for _, q := range []string{"mem_p50", "mem_p95", "mem_p99"} {
		if !strings.Contains(byName[q], "(max by (pod) (container_memory_working_set_bytes{") || !strings.Contains(byName[q], ":300s]") {
			t.Errorf("%s must keep the instant-sampled subquery:\n%s", q, byName[q])
		}
	}
	// The dot in the name must be regex-escaped and then string-escaped for PromQL.
	if !strings.Contains(byName["cpu_p95"], `pod=~"web\\.v2-[a-z0-9]+-[a-z0-9]+"`) {
		t.Errorf("pod selector not escaped: %s", byName["cpu_p95"])
	}
	if len(qs) != 12 {
		t.Errorf("got %d queries, want 12", len(qs))
	}
}

// A window shorter than one step would make coverage 0/0 = NaN, which passes a `<` guard.
func TestUsageWindowShorterThanStep(t *testing.T) {
	src := NewSource(fakeQuerier{answers: answers(map[string]float64{"coverage": 0}, time.Minute)}, nil)
	_, err := src.Usage(context.Background(), checkout, "api", time.Minute)
	if err == nil || !strings.Contains(err.Error(), "shorter than") {
		t.Fatalf("err = %v, want window-too-short error", err)
	}
}

// Pods that match the name pattern but belong to another owner (a Job api-db, a CronJob's
// pods, a bare pod) are excluded via kube-state-metrics' kube_pod_owner; without it the
// exclusion set is empty and the queries match by name as before.
func TestQueriesExcludeOtherOwners(t *testing.T) {
	tests := []struct {
		kind domain.WorkloadKind
		ours string
	}{
		{domain.Deployment, `owner_kind="ReplicaSet",owner_name=~"api-[a-z0-9]+"`},
		{domain.StatefulSet, `owner_kind="StatefulSet",owner_name="api"`},
		{domain.DaemonSet, `owner_kind="DaemonSet",owner_name="api"`},
		{domain.Job, `owner_kind="Job",owner_name="api"`},
		{domain.CronJob, `owner_kind="Job",owner_name=~"api-[0-9]+"`},
	}
	for _, tt := range tests {
		t.Run(string(tt.kind), func(t *testing.T) {
			ref := domain.WorkloadRef{Namespace: "shop", Kind: tt.kind, Name: "api"}
			for _, q := range Queries(ref, "app", 14*24*time.Hour) {
				if !strings.Contains(q.PromQL, "unless on (pod)") || !strings.Contains(q.PromQL, tt.ours) {
					t.Errorf("%s must exclude other owners' pods (ours: %s):\n%s", q.Name, tt.ours, q.PromQL)
				}
			}
		})
	}
	// The peak still reads raw samples: the exclusion is applied after the range, per pod.
	ref := domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"}
	for _, q := range Queries(ref, "app", time.Hour) {
		if q.Name == "mem_max" && (strings.Contains(q.PromQL, ":300s]") || !strings.Contains(q.PromQL, "max by (pod) (max_over_time(container_memory_working_set_bytes{")) {
			t.Errorf("mem_max must stay a raw-sample range, excluded per pod:\n%s", q.PromQL)
		}
	}
}

// slowQuerier answers after a pause and records the most queries in flight at once.
type slowQuerier struct {
	fakeQuerier
	mu            sync.Mutex
	inFlight, max int
	fail          map[string]error // by query name prefix match on PromQL
}

func (s *slowQuerier) Query(ctx context.Context, q string, ts time.Time) ([]Sample, error) {
	s.mu.Lock()
	s.inFlight++
	s.max = max(s.max, s.inFlight)
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.inFlight--; s.mu.Unlock() }()
	select {
	case <-time.After(20 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	for sub, err := range s.fail {
		if strings.Contains(q, sub) {
			return nil, err
		}
	}
	return s.fakeQuerier.Query(ctx, q, ts)
}

// A container's queries run at most queryConcurrency at a time, with the same results as one by
// one, and the first failing query (in list order) is the error reported.
func TestUsageQueryConcurrency(t *testing.T) {
	win := 14 * 24 * time.Hour
	ans := answers(map[string]float64{"coverage": 4032, "cpu_p95": 0.2, "mem_max": 300 << 20}, win)
	seq, err := NewSource(fakeQuerier{answers: ans}, nil).Usage(context.Background(), checkout, "api", win)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{1, 4, 12} {
		q := &slowQuerier{fakeQuerier: fakeQuerier{answers: ans}}
		got, err := NewSource(q, nil).WithQueryConcurrency(n).Usage(context.Background(), checkout, "api", win)
		if err != nil || got != seq {
			t.Fatalf("concurrency %d: %+v, %v; want %+v", n, got, err, seq)
		}
		if q.max > n || (n > 1 && q.max < 2) {
			t.Errorf("concurrency %d: %d queries in flight at most", n, q.max)
		}
	}
	// Two queries fail: the error names the earlier one in Queries order, whatever finishes first.
	q := &slowQuerier{fakeQuerier: fakeQuerier{answers: ans}, fail: map[string]error{
		"kube_pod_container_status_restarts_total":                         errors.New("restarts down"),
		"quantile_over_time(0.5, ((sum by (pod) (rate(container_cpu_usage": errors.New("cpu_p50 down"),
	}}
	_, err = NewSource(q, nil).WithQueryConcurrency(12).Usage(context.Background(), checkout, "api", win)
	if err == nil || !strings.Contains(err.Error(), "cpu_p50") || !strings.Contains(err.Error(), "cpu_p50 down") {
		t.Errorf("err = %v, want the first query's failure (cpu_p50)", err)
	}
}
