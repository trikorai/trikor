package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixedClock(t *testing.T) {
	t.Helper()
	old := reportNow
	reportNow = func() time.Time { return time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC) }
	t.Cleanup(func() { reportNow = old })
}

// Stub data (scan_test.go): checkout/api saves via the recommender (see recommend_test.go);
// frontend/web is below the $5 minimum so it is skipped. Idle: checkout 61.32, frontend 2.19.
func TestReport(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	fixedClock(t)
	base := []string{"report", "--context", "kind-gitsize", "--prometheus", "http://prom:9090", "--window", "7d"}

	tests := []struct {
		name     string
		args     []string
		want     []string
		dontWant []string
	}{
		{"html default", nil, []string{"<!DOCTYPE html>", "trikor waste audit", "kind-gitsize", "Window: 7d", "1000m → 500m", "2048Mi → 1232Mi", "61.32", "below the $5.00 minimum"}, nil},
		{"md", []string{"-o", "md"}, []string{"# trikor waste audit", "| shop | 1 |", "## Idle cost", "- shop/frontend: saving $1.09/month is below the $5.00 minimum"}, []string{"<html"}},
		{"no skipped", []string{"-o", "md", "--show-skipped=false"}, []string{"shop/checkout"}, []string{"## Skipped"}},
		{"confidence filter", []string{"-o", "md", "--confidence", "high"}, []string{"No recommendations."}, nil},
		{"min-saving override", []string{"-o", "md", "--min-saving", "0"}, []string{"shop/frontend | web"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run(t, append(append([]string{}, base...), tt.args...)...)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q:\n%s", w, out)
				}
			}
			for _, w := range tt.dontWant {
				if strings.Contains(out, w) {
					t.Errorf("unexpected %q:\n%s", w, out)
				}
			}
		})
	}
}

func TestReportJSON(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	fixedClock(t)
	out, err := run(t, "report", "--context", "kind-gitsize", "--prometheus", "http://p", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Cluster     string
		GeneratedAt time.Time
		TotalSaving float64
		TotalIdle   float64
		ByNamespace []struct {
			Namespace string
			IdleCost  float64
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}
	if got.Cluster != "kind-gitsize" || got.TotalSaving <= 0 || got.TotalIdle < 63.5 || got.TotalIdle > 63.52 || len(got.ByNamespace) != 1 {
		t.Errorf("json = %+v", got)
	}
}

func TestReportErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no prometheus", []string{"report", "--context", "kind-gitsize"}, "needs usage data"},
		{"bad output", []string{"report", "--context", "kind-gitsize", "-o", "pdf"}, "--output"},
		{"bad confidence", []string{"report", "--context", "kind-gitsize", "--confidence", "x"}, "--confidence"},
		{"prod context", []string{"report", "--context", "EKS-PROD", "--prometheus", "http://p"}, "not allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := run(t, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestReportGroupBy(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	fixedClock(t)
	cfg := filepath.Join(t.TempDir(), "trikor.yaml")
	writeFile(t, cfg, "costAllocation:\n  labels: [team, cost-center]\n")
	base := []string{"report", "--config", cfg, "--context", "kind-gitsize", "--prometheus", "http://prom:9090", "--window", "7d", "-o", "md"}
	tests := []struct {
		name    string
		args    []string
		want    []string
		wantErr string
	}{
		// checkout: own label team=payments; frontend: namespace label team=web.
		{"defaults to the first configured key", nil, []string{"## By team", "| payments | 1 |", "| web | 0 |"}, ""},
		{"explicit key", []string{"--group-by", "cost-center"}, []string{"## By cost-center", "| (unallocated) |"}, ""},
		{"key must be configured", []string{"--group-by", "owner"}, nil, "costAllocation.labels"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run(t, append(append([]string{}, base...), tt.args...)...)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q:\n%s", w, out)
				}
			}
		})
	}
	// Without costAllocation config, --group-by is refused rather than silently ignored.
	if _, err := run(t, "report", "--context", "kind-gitsize", "--prometheus", "http://prom:9090", "-o", "md", "--group-by", "team"); err == nil || !strings.Contains(err.Error(), "costAllocation.labels") {
		t.Errorf("err = %v", err)
	}
}
