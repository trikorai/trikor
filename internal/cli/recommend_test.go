package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/schema"
)

// With the stubs in scan_test.go:
//   - checkout/api: 1000m/2Gi, 3 replicas, p95 200m, max 1Gi, 90% coverage
//     → cpu 500m (capped), mem 1232Mi (1Gi × 1.2, 8Mi rounding),
//     confidence low (two caveats: HPA present + coverage < 95%)
//   - frontend/web: saving ~$1/month → skipped below the $5 minimum
func TestRecommend(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	base := []string{"recommend", "--context", "kind-gitsize", "--prometheus", "http://prom:9090"}

	tests := []struct {
		name     string
		args     []string
		want     []string
		dontWant []string
	}{
		{"table", nil, []string{"1000m → 500m", "2048Mi → 1232Mi", "low", "1 recommendation(s)"}, []string{"frontend"}},
		{"show skipped", []string{"--show-skipped"}, []string{"Skipped (1)", "frontend", "below the $5.00 minimum"}, nil},
		{"confidence filter", []string{"--confidence", "high"}, []string{"0 recommendation(s)"}, []string{"checkout"}},
		{"min-saving override", []string{"--min-saving", "0"}, []string{"2 recommendation(s)", "frontend"}, nil},
		{"markdown", []string{"-o", "md"}, []string{"| Workload |", "## shop/checkout (Deployment)", "capped at -50% per PR"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run(t, append(base, tt.args...)...)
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

func TestRecommendJSON(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	out, err := run(t, "recommend", "--context", "kind-gitsize", "--prometheus", "http://p", "-o", "json", "--show-skipped")
	if err != nil {
		t.Fatal(err)
	}
	var recs []struct {
		Skipped        bool
		MonthlySavings float64
	}
	if err := json.Unmarshal([]byte(out), &recs); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}
	if len(recs) != 2 || recs[0].Skipped || !recs[1].Skipped || recs[0].MonthlySavings <= 0 {
		t.Errorf("recs = %+v", recs)
	}
}

// Nothing to show must still be a JSON list, not null (found on the lab when every workload
// was skipped for low coverage).
func TestRecommendJSONEmptyIsList(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	out, err := run(t, "recommend", "--context", "kind-gitsize", "--prometheus", "http://p", "-o", "json", "--confidence", "high")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Errorf("got %q, want []", out)
	}
}

// -o json-v1 is the versioned document: assumptions, honest savings split, evidence. -o json
// stays the legacy list (TestRecommendJSON).
func TestRecommendJSONV1(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	out, err := run(t, "recommend", "--context", "kind-gitsize", "--prometheus", "http://p", "-o", "json-v1", "--show-skipped")
	if err != nil {
		t.Fatal(err)
	}
	var doc schema.Recommendations
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}
	if doc.Schema != schema.RecommendationsV1 || doc.Counts.Recommendations != 1 || doc.Counts.Skipped != 1 {
		t.Errorf("doc = %+v", doc)
	}
	p := doc.Assumptions.Policy
	if p.CPUPercentile != 95 || p.CPUHeadroomPct != 15 || p.MemHeadroomPct != 20 || p.MaxReductionPerPRPct != 50 || p.MinCoveragePct != 80 {
		t.Errorf("policy = %+v", p)
	}
	if doc.Assumptions.Pricing.Source == "" || doc.Assumptions.Pricing.ClusterCPUCoreHourUSD <= 0 {
		t.Errorf("pricing = %+v", doc.Assumptions.Pricing)
	}
	if doc.Savings.VerifiedBilling.Available || doc.Savings.RequestedResourceCost.Kind != "estimate" {
		t.Errorf("savings = %+v", doc.Savings)
	}
	r := doc.Recommendations[0]
	if r.Workload.Name != "checkout" || len(r.ConfidenceReasons) != 2 || r.CPURequestChangeMillicores >= 0 {
		t.Errorf("rec = %+v", r)
	}
	if !strings.Contains(out, "(< 95%)") {
		t.Errorf("json-v1 must not HTML-escape:\n%s", out)
	}
}

func TestRecommendErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no prometheus", []string{"recommend", "--context", "kind-gitsize"}, "needs usage data"},
		{"bad output", []string{"recommend", "--context", "kind-gitsize", "-o", "xml"}, "table|explain|json|json-v1|md"},
		{"bad confidence", []string{"recommend", "--context", "kind-gitsize", "--confidence", "very"}, "--confidence"},
		{"prod context", []string{"recommend", "--context", "EKS-PROD", "--prometheus", "http://p"}, "not allowed"},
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

func TestPolicyFromConfig(t *testing.T) {
	c := config.Default().Policy
	c.CPUPercentile, c.CPUHeadroom, c.CPULimits, c.MinMonthlySaving = 99, 0.3, "remove", 12
	p := policiesFromConfig(c).base
	if p.CPUPercentile != 99 || p.CPUHeadroom != 0.3 || p.CPULimits != "remove" || p.MinMonthlySaving != 12 {
		t.Errorf("policy = %+v", p)
	}
	if p.RoundMemBytes == 0 || p.MinChangePct == 0 {
		t.Error("recommender-only defaults must be kept")
	}
}
