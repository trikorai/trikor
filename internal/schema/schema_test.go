package schema

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/testutil"
)

const mi = int64(1) << 20

func sample() []domain.Recommendation {
	return []domain.Recommendation{
		{
			Workload: domain.WorkloadRef{Cluster: "kind-gitsize", Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
			Containers: []domain.ContainerRec{{
				Container: "api",
				Current:   domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000, MemRequestBytes: 2048 * mi, MemLimitBytes: 2048 * mi},
				Proposed:  domain.Resources{CPURequestMilli: 500, CPULimitMilli: 1000, MemRequestBytes: 1232 * mi, MemLimitBytes: 1232 * mi},
				Usage: domain.UsageStats{
					Window: 14 * 24 * time.Hour, DataCoverage: 0.9,
					CPUP50Milli: 100, CPUP95Milli: 200, CPUP99Milli: 300, CPUMaxMilli: 400,
					MemP50Bytes: 800 * mi, MemP95Bytes: 900 * mi, MemP99Bytes: 950 * mi, MemMaxBytes: 1024 * mi,
					Restarts: 1, CPUThrottlePct: 0.01,
				},
				Reasons: []string{"cpu: p95 200m, +15% headroom → 230m (was 1000m)"},
				Receipt: &domain.Receipt{
					CPURequest: domain.ValueReceipt{Basis: "p95", Observed: 200, Headroom: 0.15, Target: 230, Proposed: 500, Guards: []string{"max_reduction_per_pr"}},
					MemRequest: domain.ValueReceipt{Basis: "max(p99, peak)", Observed: 1024 * mi, Headroom: 0.2, Target: 1232 * mi, Proposed: 1232 * mi},
					CPULimit:   domain.LimitReceipt{Rule: "keep-ratio", Outcome: "lowered", Proposed: 1000},
					MemLimit:   domain.LimitReceipt{Rule: "equal-to-request", Outcome: "lowered", Proposed: 1232 * mi},
				},
			}},
			MonthlySavings:        40.5,
			Allocation:            map[string]string{"team": "payments"},
			QoSChange:             "BestEffort → Burstable",
			Confidence:            domain.Medium,
			ConfidenceReasons:     []string{`data coverage 90% (< 95%) for container "api"`},
			CPURequestChangeMilli: -1500,
			MemRequestChangeBytes: -2448 * mi,
		},
		{
			Workload:   domain.WorkloadRef{Cluster: "kind-gitsize", Namespace: "shop", Kind: domain.Deployment, Name: "web"},
			Skipped:    true,
			SkipReason: "no usage data for container \"web\"",
			Rejections: []string{`no usage data for container "web"`, `not enough data: container "nginx" has 40% coverage, need 80%`},
		},
	}
}

var assumptions = Assumptions{
	Pricing: Pricing{
		Source:                "embedded on-demand list-price tables (GCP, AWS, Azure); spot nodes discounted",
		ClusterCPUCoreHourUSD: 0.0218, ClusterMemGiBHourUSD: 0.0029, PerWorkloadNodeBlend: true,
		UnpricedInstanceTypes: []string{"(no instance-type label)"},
		Regions:               []string{"AWS: us-east-1 list prices used for nodes in ap-south-1 (no embedded table for that region; real prices there differ)"},
	},
	Policy: Policy{CPUPercentile: 95, CPUHeadroomPct: 15, MemHeadroomPct: 20, MaxReductionPerPRPct: 50, MinCoveragePct: 80, MinMonthlySavingUSD: 5, CPULimits: "keep-ratio"},
}

func TestRecommendationsGolden(t *testing.T) {
	doc := NewRecommendations(sample(), 14*24*time.Hour, assumptions)
	var b bytes.Buffer
	if err := Encode(&b, doc); err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "schema/recommendations-v1.json", b.Bytes())
}

func TestRecommendationsContract(t *testing.T) {
	recs := sample()
	recs[0].ReportOnly = "policy profile stateless+gpu is report-only"
	doc := NewRecommendations(recs, 14*24*time.Hour, assumptions)
	if r := doc.Recommendations[0]; !r.ReportOnly || r.ReportOnlyReason != recs[0].ReportOnly || doc.Recommendations[1].ReportOnly {
		t.Errorf("report-only = %+v", r)
	}
	if doc.Schema != RecommendationsV1 || RecommendationsV1 != "trikor.recommendations/v1" {
		t.Errorf("schema = %q", doc.Schema)
	}
	s := doc.Savings
	// Totals come only from the recommender's numbers, summed over shown (non-skipped) recs.
	if s.RequestedResourceCost.EstimatedMonthlySavingUSD != 40.5 || s.CPURequestChangeMillicores != -1500 || s.MemoryRequestChangeBytes != -2448*mi {
		t.Errorf("totals = %+v", s)
	}
	if s.RequestedResourceCost.Kind != "estimate" || s.ReclaimableInfrastructure.Available || s.VerifiedBilling.Available ||
		!strings.Contains(s.ReclaimableInfrastructure.Reason, "no billing") {
		t.Errorf("savings scope = %+v", s)
	}
	if doc.Counts.Recommendations != 1 || doc.Counts.Skipped != 1 {
		t.Errorf("counts = %+v", doc.Counts)
	}
}

// Empty input still yields lists ([]), never null, at every level.
func TestRecommendationsEmptyListsAreNotNull(t *testing.T) {
	recs := []domain.Recommendation{{Workload: domain.WorkloadRef{Name: "x"}, Containers: []domain.ContainerRec{{Container: "c"}}}}
	for _, in := range [][]domain.Recommendation{nil, recs} {
		b, err := json.Marshal(NewRecommendations(in, time.Hour, Assumptions{}))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "null") {
			t.Errorf("null in %s", b)
		}
	}
}

// The node-consolidation estimate fills reclaimable_infrastructure additively: available,
// with the after − before delta, per-pool detail and the assumptions; unavailable keeps only
// available + reason (the v1 shape).
func TestRecommendationsConsolidation(t *testing.T) {
	doc := NewRecommendations(sample(), 14*24*time.Hour, assumptions)
	doc.SetConsolidation(domain.Consolidation{
		Available: true,
		Pools: []domain.PoolConsolidation{
			{Pool: "default-pool", Nodes: 4, FreeableBefore: 1, FreeableAfter: 2, FreedNodes: []string{"n3"}, MonthlyNodeUSD: 70.08, Priced: true},
			{Pool: "gpu", Nodes: 2, FreeableBefore: 1, FreeableAfter: 0}, // a raise uses up slack: never negative credit
		},
		Assumptions: []string{"PodDisruptionBudgets are not checked"},
	})
	var b bytes.Buffer
	if err := Encode(&b, doc); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Savings struct {
			Reclaimable map[string]any `json:"reclaimable_infrastructure"`
		} `json:"savings"`
	}
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	r := got.Savings.Reclaimable
	for k, want := range map[string]any{
		"available": true, "reason": "", "kind": "estimate",
		"nodes_freeable_before": 2.0, "nodes_freeable_after": 2.0, "nodes_freed": 1.0,
		"estimated_monthly_node_cost_usd": 70.08,
	} {
		if r[k] != want {
			t.Errorf("%s = %v, want %v", k, r[k], want)
		}
	}
	pools, _ := r["pools"].([]any)
	if len(pools) != 2 {
		t.Fatalf("pools = %v", r["pools"])
	}
	p0 := pools[0].(map[string]any)
	if p0["pool"] != "default-pool" || p0["freed_nodes"].([]any)[0] != "n3" || p0["priced"] != true || p0["monthly_node_cost_usd"] != 70.08 {
		t.Errorf("pool = %v", p0)
	}
	if p1 := pools[1].(map[string]any); len(p1["freed_nodes"].([]any)) != 0 {
		t.Errorf("freed_nodes must be [] not null: %v", p1)
	}
	if a, _ := r["assumptions"].([]any); len(a) != 1 {
		t.Errorf("assumptions = %v", r["assumptions"])
	}

	doc.SetConsolidation(domain.Consolidation{Reason: "list pods in all namespaces: forbidden"})
	b.Reset()
	if err := Encode(&b, doc); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), `"reclaimable_infrastructure": {
      "available": false,
      "reason": "node-consolidation estimate unavailable: list pods in all namespaces: forbidden"
    }`) {
		t.Errorf("unavailable must keep the v1 shape:\n%s", b.String())
	}
}
