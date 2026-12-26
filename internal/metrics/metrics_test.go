package metrics

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

func sampleSnapshot() Snapshot {
	front := domain.WorkloadRef{Cluster: "lab", Namespace: "shop", Kind: domain.Deployment, Name: "frontend"}
	cart := domain.WorkloadRef{Cluster: "lab", Namespace: "shop", Kind: domain.Deployment, Name: "cart"}
	return Snapshot{
		Cluster:      "lab",
		Version:      "v0.1.0",
		Window:       time.Hour,
		ScanTime:     time.Unix(1798200000, 0),
		ScanDuration: 1500 * time.Millisecond,
		Success:      true,
		ScansOK:      3,
		ScansFailed:  1,
		Containers: []Container{
			{
				Workload: front, Container: "server", IdleCost: 4.25,
				Current: domain.Resources{CPURequestMilli: 200, CPULimitMilli: 400, MemRequestBytes: 128 << 20},
				Usage:   domain.UsageStats{CPUP95Milli: 31, CPUMaxMilli: 60, MemP95Bytes: 20 << 20, MemMaxBytes: 30 << 20, DataCoverage: 1},
			},
			{
				Workload: cart, Container: "server", IdleCost: math.NaN(), // NaN must never reach the output
				Current: domain.Resources{CPURequestMilli: 100, MemRequestBytes: 64 << 20},
				Usage:   domain.UsageStats{DataCoverage: 0.33},
			},
		},
		Workloads: []Workload{
			{Rec: domain.Recommendation{
				Workload: front, MonthlySavings: 12.5, Confidence: domain.High,
				Containers: []domain.ContainerRec{{
					Container: "server",
					Proposed:  domain.Resources{CPURequestMilli: 50, CPULimitMilli: 100, MemRequestBytes: 64 << 20},
				}},
			}},
			{Rec: domain.Recommendation{Workload: cart, Skipped: true}, SkipCategory: "low_coverage"},
		},
	}
}

// TestRenderGolden pins the exposition text; run with -update to rewrite the golden file.
func TestRenderGolden(t *testing.T) {
	var buf bytes.Buffer
	if err := Render(&buf, sampleSnapshot()); err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "metrics.golden")
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(golden, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if buf.String() != string(want) {
		t.Errorf("render mismatch (UPDATE_GOLDEN=1 to refresh):\n%s", buf.String())
	}
}

func TestRenderRules(t *testing.T) {
	var buf bytes.Buffer
	if err := Render(&buf, sampleSnapshot()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	tests := []struct {
		name, want string
		present    bool
	}{
		{"skip reason is the bounded category", `reason="low_coverage"`, true},
		{"skipped workloads still export current requests", `trikor_container_requests{cluster="lab",container="server",kind="Deployment",namespace="shop",resource="cpu",workload="cart"} 0.1`, true},
		{"skipped workloads still export coverage", `trikor_container_data_coverage_ratio{cluster="lab",container="server",kind="Deployment",namespace="shop",workload="cart"} 0.33`, true},
		{"NaN is dropped, not exported", `NaN`, false},
		{"zero limit means no limit: not exported", `trikor_container_limits{cluster="lab",container="server",kind="Deployment",namespace="shop",resource="memory",workload="frontend"}`, false},
		{"cpu in cores", `resource="cpu",workload="frontend"} 0.2`, true},
		{"memory in bytes", `resource="memory",workload="frontend"} 134217728`, true},
		{"skipped workloads have no recommendation series", `trikor_container_recommended_requests{cluster="lab",container="server",kind="Deployment",namespace="shop",resource="cpu",workload="cart"}`, false},
		{"cluster total counts only recommended", `trikor_monthly_savings_dollars{cluster="lab"} 12.5`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Contains(out, tt.want); got != tt.present {
				t.Errorf("contains(%q) = %v, want %v", tt.want, got, tt.present)
			}
		})
	}
}

func TestEscapeLabel(t *testing.T) {
	tests := []struct{ in, want string }{
		{`plain`, `plain`},
		{`a"b`, `a\"b`},
		{`a\b`, `a\\b`},
		{"a\nb", `a\nb`},
	}
	for _, tt := range tests {
		if got := escape(tt.in); got != tt.want {
			t.Errorf("escape(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestRenderWriteError(t *testing.T) {
	if err := Render(failWriter{}, sampleSnapshot()); err == nil {
		t.Fatal("want write error")
	}
}

// Kubernetes label keys become valid, prefixed Prometheus label names (kube-state-metrics style).
func TestLabelName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"team", "label_team"},
		{"app.kubernetes.io/part-of", "label_app_kubernetes_io_part_of"},
		{"Team-Name_2", "label_Team_Name_2"},
		{"example.com/ünïcode", "label_example_com__n_code"},
	}
	for _, tt := range tests {
		if got := LabelName(tt.in); got != tt.want {
			t.Errorf("LabelName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// One info series per workload; Kubernetes keys sanitized; allocation_group = first key's value
// (or "(unallocated)") so a dashboard can group without knowing the configured keys.
func TestRenderAllocation(t *testing.T) {
	s := sampleSnapshot()
	s.AllocationLabels = []string{"team", "app.kubernetes.io/part-of"}
	s.Workloads[0].Rec.Allocation = map[string]string{"team": "payments", "app.kubernetes.io/part-of": "shop"}
	var buf bytes.Buffer
	if err := Render(&buf, s); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"# TYPE trikor_workload_allocation gauge",
		`trikor_workload_allocation{allocation_group="payments",cluster="lab",kind="Deployment",label_app_kubernetes_io_part_of="shop",label_team="payments",namespace="shop",workload="frontend"} 1`,
		`trikor_workload_allocation{allocation_group="(unallocated)",cluster="lab",kind="Deployment",namespace="shop",workload="cart"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	buf.Reset()
	if err := Render(&buf, sampleSnapshot()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "trikor_workload_allocation") {
		t.Error("no allocation series without configured labels")
	}
}
