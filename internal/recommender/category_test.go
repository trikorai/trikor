package recommender

import "testing"

// Every rejection message Recommend can produce must map to a fixed category, so metric labels
// stay bounded. A new reject(...) needs a case here and a prefix in categories.
func TestRejectionCategory(t *testing.T) {
	tests := []struct{ reason, want string }{
		{"opted out via annotation trikor.io/skip", "opted_out"},
		{"autoscaler not checked or not modeled: list hpa: forbidden", "autoscaler_unknown"},
		{`autoscaler not checked or not modeled: hpa web scales on container "api" cpu utilization (ContainerResource metric), which trikor does not model per container`, "autoscaler_unknown"},
		{"VerticalPodAutoscaler web (updateMode Auto) manages this workload's requests; trikor never fights it", "vpa_active"},
		{"no containers", "no_containers"},
		{`no usage data for container "api"`, "no_usage_data"},
		{`not enough data: container "api" has 33% coverage, need 80%`, "low_coverage"},
		{"no meaningful change (already right-sized or within 10%)", "already_rightsized"},
		{"HPA would scale out — no net saving", "hpa_no_saving"},
		{"saving $0.86/month is below the $5.00 minimum", "below_min_saving"},
		{"workload is younger than the usage window: created 3d ago, window 14d", "too_young"},
		{"no requests set; trikor leaves them alone unless policy.missingRequests is propose", "no_requests"},
		{"something new", "other"},
		{"", "other"},
	}
	for _, tt := range tests {
		if got := RejectionCategory(tt.reason); got != tt.want {
			t.Errorf("RejectionCategory(%q) = %q, want %q", tt.reason, got, tt.want)
		}
	}
}
