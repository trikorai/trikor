package recommender

import "strings"

// categories maps the fixed start of each rejection message in Recommend to a stable,
// snake_case category, for bounded labels (e.g. trikor serve's /metrics). Keep in sync with
// the reject(...) calls; TestRejectionCategory covers every one.
var categories = []struct{ prefix, category string }{
	{"opted out via annotation", "opted_out"},
	{"autoscaler not checked or not modeled", "autoscaler_unknown"},
	{"VerticalPodAutoscaler ", "vpa_active"},
	{"no containers", "no_containers"},
	{"no usage data", "no_usage_data"},
	{"not enough data", "low_coverage"},
	{"no meaningful change", "already_rightsized"},
	{"HPA would scale out", "hpa_no_saving"},
	{"saving $", "below_min_saving"},
	{"workload is younger than the usage window", "too_young"},
	{"no requests set", "no_requests"},
}

// RejectionCategory returns the category of a rejection reason, or "other".
func RejectionCategory(reason string) string {
	for _, c := range categories {
		if strings.HasPrefix(reason, c.prefix) {
			return c.category
		}
	}
	return "other"
}
