package cli

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAllocationFor(t *testing.T) {
	wl := map[string]string{"team": "payments", "app": "api"}
	ns := map[string]string{"team": "web", "cost-center": "cc-1"}
	tests := []struct {
		name     string
		keys     []string
		fallback bool
		wl, ns   map[string]string
		want     map[string]string
	}{
		{"no keys configured: nil", nil, true, wl, ns, nil},
		{"workload label wins over namespace", []string{"team"}, true, wl, ns, map[string]string{"team": "payments"}},
		{"namespace fallback fills a missing key", []string{"team", "cost-center"}, true, wl, ns, map[string]string{"team": "payments", "cost-center": "cc-1"}},
		{"fallback off: only workload labels", []string{"team", "cost-center"}, false, wl, ns, map[string]string{"team": "payments"}},
		{"only configured keys are copied", []string{"team"}, true, wl, ns, map[string]string{"team": "payments"}},
		{"nothing found: empty, not nil", []string{"owner"}, true, wl, ns, map[string]string{}},
		{"empty value counts as unset", []string{"team"}, true, map[string]string{"team": ""}, ns, map[string]string{"team": "web"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := allocationFor(tt.keys, tt.fallback, tt.wl, tt.ns)
			if (got == nil) != (tt.want == nil) || !maps.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// End to end: checkout has its own team label; frontend inherits its namespace's.
func TestRecommendJSONV1Allocation(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	cfg := filepath.Join(t.TempDir(), "trikor.yaml")
	writeFile(t, cfg, "costAllocation:\n  labels: [team]\n")
	out, err := run(t, "recommend", "--config", cfg, "--context", "kind-gitsize", "--prometheus", "http://p", "--confidence", "low", "--min-saving", "0", "--show-skipped", "-o", "json-v1")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Recommendations []struct {
			Workload   struct{ Name string } `json:"workload"`
			Allocation map[string]string     `json:"allocation"`
		} `json:"recommendations"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range doc.Recommendations {
		got[r.Workload.Name] = r.Allocation["team"]
	}
	if got["checkout"] != "payments" || got["frontend"] != "web" {
		t.Errorf("team allocation = %v, want checkout=payments frontend=web", got)
	}
}

func TestScanGroupBy(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	cfg := filepath.Join(t.TempDir(), "trikor.yaml")
	writeFile(t, cfg, "costAllocation:\n  labels: [team]\n")
	out, err := run(t, "scan", "--config", cfg, "--context", "kind-gitsize", "--prometheus", "http://prom:9090", "--window", "7d", "--group-by", "team")
	if err != nil {
		t.Fatal(err)
	}
	// Same idle numbers as TestScanWithUsage, totalled per team.
	for _, want := range []string{"Idle by team:", "payments  $61.32/month (1 containers)", "web       $2.19/month (1 containers)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	plain, err := run(t, "scan", "--config", cfg, "--context", "kind-gitsize", "--prometheus", "http://prom:9090", "--window", "7d")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "Idle by") {
		t.Errorf("scan groups only when --group-by is given:\n%s", plain)
	}
}

// The CLI passes the scan time and window to the recommender: a workload created an hour ago
// is skipped with a 7d window; with zero CreatedAt (the default stub) it is not.
func TestRecommendAgeGuard(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	stubCreatedAt = time.Now().Add(-time.Hour)
	t.Cleanup(func() { stubCreatedAt = time.Time{} })
	out, err := run(t, "recommend", "--context", "kind-gitsize", "--prometheus", "http://p", "--window", "7d", "--confidence", "low", "--min-saving", "0", "--show-skipped")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "younger than the usage window: created ") || !strings.Contains(out, "ago, window 7d") {
		t.Errorf("checkout must be skipped as too young:\n%s", out)
	}
}
