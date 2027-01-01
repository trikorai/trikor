package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/collector/kube"
	"github.com/trikorai/trikor/internal/collector/prom"
	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/recommender"
)

// stubInventory records the filter it was called with and returns canned workloads.
type stubInventory struct{ got *kube.Filter }

func (s stubInventory) ListWorkloads(_ context.Context, f kube.Filter) ([]domain.Workload, error) {
	*s.got = f
	return []domain.Workload{
		{
			Ref:       domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
			Labels:    map[string]string{"team": "payments"},
			CreatedAt: stubCreatedAt,
			Replicas:  3,
			HPA:       domain.HPAInfo{Enabled: true, MinReplicas: 2, MaxReplicas: 10},
			Containers: []domain.Container{{Name: "api", Current: domain.Resources{
				CPURequestMilli: 1000, MemRequestBytes: 2 << 30, MemLimitBytes: 2 << 30,
			}}},
		},
		{
			Ref:        domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "frontend"},
			Replicas:   1,
			Containers: []domain.Container{{Name: "web", Current: domain.Resources{CPURequestMilli: 100}}},
		},
	}, nil
}

func (stubInventory) NodesForWorkloads(context.Context, []domain.Workload, []kube.Node) (map[domain.WorkloadRef][]kube.Node, error) {
	return map[domain.WorkloadRef][]kube.Node{}, nil
}

// podRequestCalls counts AttachPodRequests: the extra pod list must only happen with propose.
var podRequestCalls int

func (stubInventory) AttachPodRequests(context.Context, []domain.Workload) error {
	podRequestCalls++
	return nil
}

func (stubInventory) NamespaceLabels(context.Context) (map[string]map[string]string, error) {
	return map[string]map[string]string{"shop": {"team": "web"}}, nil
}

// stubSched, when set, is the scheduling snapshot (node-consolidation estimate); nil = empty.
var stubSched func() ([]kube.SchedNode, []kube.SchedPod, error)

func (stubInventory) SchedulingSnapshot(context.Context) ([]kube.SchedNode, []kube.SchedPod, error) {
	if stubSched == nil {
		return nil, nil, nil
	}
	return stubSched()
}

// stubBudgets, when set, is the PodDisruptionBudget list; nil = none.
var stubBudgets func() ([]kube.Budget, error)

func (stubInventory) DisruptionBudgets(context.Context) ([]kube.Budget, error) {
	if stubBudgets == nil {
		return nil, nil
	}
	return stubBudgets()
}

// stubVolumes, when set, is the claim → volume placement map; nil = no claims.
var stubVolumes func() (map[string]string, error)

func (stubInventory) VolumePlacement(context.Context) (map[string]string, error) {
	if stubVolumes == nil {
		return map[string]string{}, nil
	}
	return stubVolumes()
}

// listNodesCalls counts ListNodes: with the scheduling snapshot read, pricing reuses its nodes.
var listNodesCalls int

func (stubInventory) ListNodes(context.Context) ([]kube.Node, error) {
	listNodesCalls++
	return []kube.Node{{Name: "n1", InstanceType: "m5.large"}}, nil
}

var lastFilter kube.Filter

// stubCreatedAt is checkout's creation time (zero = unknown, so the age guard is off).
var stubCreatedAt time.Time

func fakeInventory(_, kubeContext string, allowed []string) (Inventory, error) {
	if len(allowed) == 0 {
		allowed = kube.DefaultAllowedContexts
	}
	if err := kube.CheckContext(kubeContext, allowed); err != nil {
		return nil, err
	}
	return stubInventory{got: &lastFilter}, nil
}

// stubMetrics: checkout/api uses 200m CPU and 1GiB memory; anything else uses nothing.
type stubMetrics struct{ err error }

func (s stubMetrics) Usage(_ context.Context, w domain.WorkloadRef, _ string, window time.Duration) (domain.UsageStats, error) {
	if s.err != nil {
		return domain.UsageStats{}, s.err
	}
	if w.Name == "checkout" {
		return domain.UsageStats{Window: window, DataCoverage: 0.9, CPUP95Milli: 200, MemMaxBytes: 1 << 30}, nil
	}
	return domain.UsageStats{Window: window, DataCoverage: 1}, nil
}

var metricsErr error

func fakeMetrics(MetricsConfig) MetricsSource { return stubMetrics{err: metricsErr} }

func fakeRates(nodes []kube.Node) (float64, float64, []string, error) {
	return 0.03, 0.004, []string{nodes[0].InstanceType}, nil
}

func TestScanInventoryOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	out, err := run(t, "scan", "--context", "kind-gitsize", "-n", "shop", "-l", "team=pay")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"CPU LIM", "checkout", "1000m", "2048Mi", "2-10"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if len(lastFilter.Namespaces) != 1 || lastFilter.Namespaces[0] != "shop" || lastFilter.LabelSelector != "team=pay" {
		t.Errorf("filter = %+v", lastFilter)
	}
	if lastFilter.ExcludeNamespaces != nil {
		t.Errorf("explicit -n must override excludes, got %v", lastFilter.ExcludeNamespaces)
	}

	if _, err := run(t, "scan", "--context", "kind-gitsize"); err != nil {
		t.Fatal(err)
	}
	if lastFilter.Namespaces != nil || len(lastFilter.ExcludeNamespaces) == 0 {
		t.Errorf("without -n, config excludes must apply: %+v", lastFilter)
	}
}

func TestScanWithUsage(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	out, err := run(t, "scan", "--context", "kind-gitsize", "--prometheus", "http://prom:9090", "--window", "7d")
	if err != nil {
		t.Fatal(err)
	}
	// checkout idle: (0.8 core × 0.03 + 1 GiB × 0.004) × 3 × 730 = 61.32
	// frontend idle: 0.1 core × 0.03 × 1 × 730 = 2.19
	for _, want := range []string{"IDLE $/MO", "61.32", "2.19", "90%", "Total idle: $63.51/month over 2 containers (window 7d", `"m5.large"`} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "checkout") > strings.Index(out, "frontend") {
		t.Errorf("rows must be sorted by idle cost desc:\n%s", out)
	}
}

func TestScanErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	tests := []struct {
		name    string
		args    []string
		metrics error
		wantErr string
	}{
		{"no context", []string{"scan"}, nil, "context is required"},
		{"prod context", []string{"scan", "--context", "EKS-PROD"}, nil, "not allowed"},
		{"bad window", []string{"scan", "--context", "kind-gitsize", "--prometheus", "http://p", "--window", "x"}, nil, "--window"},
		{"prometheus down", []string{"scan", "--context", "kind-gitsize", "--prometheus", "http://p"}, errors.New("connection refused"), "connection refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metricsErr = tt.metrics
			defer func() { metricsErr = nil }()
			_, err := run(t, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestPrintWorkloadsError(t *testing.T) {
	if err := printWorkloads(failWriter{}, nil); err == nil {
		t.Error("want write error")
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("boom") }

// Unknown instance types come once from the cluster blend and again per workload; the note must
// list each once, and say what an empty type means (nodes without the label, e.g. kind).
func TestPrintUsageUnknownTypesNote(t *testing.T) {
	var out bytes.Buffer
	if err := printUsage(&out, nil, time.Hour, 0.02, 0.003, []string{"", "x1.big", "", "x1.big", ""}, nil, nil); err != nil {
		t.Fatal(err)
	}
	want := `Note: unpriced instance types ["(no instance-type label)" "x1.big"] were priced at the default family.`
	if !strings.Contains(out.String(), want) {
		t.Errorf("output:\n%s\nwant line:\n%s", out.String(), want)
	}
}

// Idle cost uses the workload's own node blend when known, else the cluster blend; `scan` and
// MCP scan_cluster share this, so they cannot disagree.
func TestIdleCostUsesWorkloadRates(t *testing.T) {
	ref := domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"}
	row := usageRow{
		workload:  domain.Workload{Ref: ref, Replicas: 1},
		container: domain.Container{Name: "app", Current: domain.Resources{CPURequestMilli: 1000}},
		usage:     domain.UsageStats{CPUP95Milli: 0},
	}
	d := &clusterData{cpuRate: 0.01, memRate: 0.001}
	cluster := d.idleCost(row)
	d.ratesByRef = map[domain.WorkloadRef]recommender.Rates{ref: {CPUCoreHour: 0.04, MemGiBHour: 0.001}}
	own := d.idleCost(row)
	if cluster <= 0 || own != 4*cluster {
		t.Errorf("idle cost: cluster blend %v, workload blend %v (want 4×)", cluster, own)
	}
}

// TRIKOR_CONTEXT is an explicit default for --context: still allowlisted, and the kubeconfig's
// current-context is still never used.
func TestContextFromEnv(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("TRIKOR_CONTEXT", "kind-gitsize")
	if out, err := run(t, "scan", "-n", "shop"); err != nil {
		t.Fatalf("TRIKOR_CONTEXT=kind-gitsize: %v\n%s", err, out)
	}
	if _, err := run(t, "scan", "--context", "prod", "-n", "shop"); err == nil || !strings.Contains(err.Error(), `"prod" is not allowed`) {
		t.Errorf("--context must override the env var and stay allowlisted: %v", err)
	}
	t.Setenv("TRIKOR_CONTEXT", "prod")
	if _, err := run(t, "scan", "-n", "shop"); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("an env context outside the allowlist must be refused: %v", err)
	}
	t.Setenv("TRIKOR_CONTEXT", "")
	if _, err := run(t, "scan", "-n", "shop"); err == nil || !strings.Contains(err.Error(), "TRIKOR_CONTEXT") {
		t.Errorf("no context: the error must name --context and TRIKOR_CONTEXT: %v", err)
	}
}

// batchMetrics answers NamespaceUsage for namespaces not in fail or broken, and counts both
// paths. fail answers Prometheus' sample-limit error, broken a transport error.
type batchMetrics struct {
	fail, broken  map[string]bool
	batched, once *atomic.Int32 // called from parallel workers
}

func (b batchMetrics) NamespaceUsage(_ context.Context, ns string, ws []domain.Workload, window time.Duration) (map[prom.Key]domain.UsageStats, error) {
	if b.fail[ns] {
		return nil, fmt.Errorf("usage of namespace %s cpu_p95: %w", ns, &prom.APIError{Status: 422, Type: "execution", Msg: "query processing would load too many samples into memory"})
	}
	if b.broken[ns] {
		return nil, errors.New("prometheus query: dial tcp 127.0.0.1:1: connection refused")
	}
	b.batched.Add(1)
	out := map[prom.Key]domain.UsageStats{}
	for _, w := range ws {
		for _, c := range w.Containers {
			out[prom.Key{Workload: w.Ref, Container: c.Name}] = domain.UsageStats{Window: window, DataCoverage: 1, CPUP95Milli: 77}
		}
	}
	return out, nil
}

func (b batchMetrics) Usage(_ context.Context, _ domain.WorkloadRef, _ string, window time.Duration) (domain.UsageStats, error) {
	b.once.Add(1)
	return domain.UsageStats{Window: window, DataCoverage: 1, CPUP95Milli: 11}, nil
}

// Batched per namespace when the source can; a namespace whose batch fails falls back to one
// query set per container; every container gets its usage either way.
func TestCollectUsageBatches(t *testing.T) {
	w := func(ns, name string) domain.Workload {
		return domain.Workload{Ref: domain.WorkloadRef{Namespace: ns, Kind: domain.Deployment, Name: name}, Containers: []domain.Container{{Name: "app"}, {Name: "proxy"}}}
	}
	ws := []domain.Workload{w("a", "x"), w("a", "y"), w("b", "z")}
	var batched, once atomic.Int32
	rows, err := collectUsage(context.Background(), batchMetrics{fail: map[string]bool{"b": true}, batched: &batched, once: &once}, ws, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 6 || batched.Load() != 1 || once.Load() != 2 {
		t.Fatalf("rows %d, batched namespaces %d, per-container calls %d; want 6, 1, 2", len(rows), batched.Load(), once.Load())
	}
	for _, r := range rows {
		want := int64(77)
		if r.workload.Ref.Namespace == "b" {
			want = 11
		}
		if r.usage.CPUP95Milli != want {
			t.Errorf("%s/%s: p95 %d, want %d", r.workload.Ref, r.container.Name, r.usage.CPUP95Milli, want)
		}
	}
	// A canceled run does not fall back: it stops.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := collectUsage(ctx, batchMetrics{fail: map[string]bool{"a": true, "b": true}, batched: &batched, once: &once}, ws, time.Hour); err == nil {
		t.Error("a canceled context must stop, not fall back")
	}
	// A broken Prometheus fails at once: retrying per container would only multiply the failures.
	batched.Store(0)
	once.Store(0)
	_, err = collectUsage(context.Background(), batchMetrics{broken: map[string]bool{"b": true}, batched: &batched, once: &once}, ws, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "connection refused") || once.Load() != 0 {
		t.Errorf("err %v, per-container calls %d; want the connection error and no fallback", err, once.Load())
	}
}
