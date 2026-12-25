package recommender

import (
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

func TestPolicyFor(t *testing.T) {
	base := DefaultPolicy()
	jvm := domain.Container{Name: "api", IsJVM: true}
	gpu := domain.Container{Name: "train", GPUs: 1}
	plain := domain.Container{Name: "web"}
	tests := []struct {
		name    string
		kind    domain.WorkloadKind
		cs      []domain.Container
		profile string
		check   func(p Policy) bool
	}{
		{"deployment is stateless", domain.Deployment, []domain.Container{plain}, "stateless", func(p Policy) bool {
			return p.MemHeadroom == base.MemHeadroom && p.MaxReductionPerPR == base.MaxReductionPerPR && !p.ReportOnly
		}},
		{"daemonset is stateless", domain.DaemonSet, []domain.Container{plain}, "stateless", func(p Policy) bool { return !p.ReportOnly }},
		{"statefulset is stateful (more margin, smaller steps)", domain.StatefulSet, []domain.Container{plain}, "stateful", func(p Policy) bool {
			return p.MemHeadroom == 0.30 && p.MaxReductionPerPR == 0.25 && p.MinCoverage == 0.90
		}},
		{"jvm overlays the kind profile", domain.Deployment, []domain.Container{plain, jvm}, "stateless+jvm", func(p Policy) bool {
			return p.MemHeadroom == 0.30 && p.MaxReductionPerPR == 0.25
		}},
		{"gpu is report-only by default", domain.Deployment, []domain.Container{gpu}, "stateless+gpu", func(p Policy) bool { return p.ReportOnly }},
		{"cronjob is report-only and accepts sparse data", domain.CronJob, []domain.Container{plain}, "cronjob", func(p Policy) bool {
			return p.ReportOnly && p.MinCoverage == 0.02
		}},
		{"job uses the cronjob profile", domain.Job, []domain.Container{plain}, "cronjob", func(p Policy) bool { return p.ReportOnly }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := domain.Workload{Ref: domain.WorkloadRef{Kind: tt.kind}, Containers: tt.cs}
			p := DefaultProfiles().PolicyFor(base, w)
			if p.Profile != tt.profile || !tt.check(p) {
				t.Errorf("profile %q, policy %+v", p.Profile, p)
			}
		})
	}
}

func TestProfilesMerge(t *testing.T) {
	half, yes, p99 := 0.5, false, 99
	user := Profiles{Stateful: Overrides{MemHeadroom: &half, CPUPercentile: &p99}, GPU: Overrides{ReportOnly: &yes}}
	ps := DefaultProfiles().Merge(user)
	sts := ps.PolicyFor(DefaultPolicy(), domain.Workload{Ref: domain.WorkloadRef{Kind: domain.StatefulSet}})
	if sts.MemHeadroom != 0.5 || sts.CPUPercentile != 99 || sts.MaxReductionPerPR != 0.25 {
		t.Errorf("user override must win per field, defaults stay: %+v", sts)
	}
	g := ps.PolicyFor(DefaultPolicy(), domain.Workload{Ref: domain.WorkloadRef{Kind: domain.Deployment}, Containers: []domain.Container{{GPUs: 1}}})
	if g.ReportOnly {
		t.Error("gpu reportOnly: false must be honoured")
	}
}

// CronJobs and Jobs are report-only in v0.1 whatever the profile says, with no cost estimate
// (their pods are short-lived, so requests × replicas × 730 h would overstate the cost).
func TestCronJobReportOnly(t *testing.T) {
	w, u := base()
	w.Ref.Kind = domain.CronJob
	w.Replicas = 1
	p := DefaultProfiles().Merge(Profiles{CronJob: Overrides{ReportOnly: new(bool)}}).PolicyFor(DefaultPolicy(), w)
	rec := Recommend(w, u, p, testRates)
	if rec.Skipped || !strings.Contains(rec.ReportOnly, "CronJobs and Jobs are report-only") {
		t.Fatalf("rec = %+v", rec)
	}
	if rec.MonthlySavings != 0 || rec.CPURequestChangeMilli != 0 || rec.MemRequestChangeBytes != 0 {
		t.Errorf("no cost or totals for transient pods: %+v", rec)
	}
	if !strings.Contains(strings.Join(rec.Containers[0].Reasons, "\n"), "cost: not estimated") {
		t.Errorf("reasons = %q", rec.Containers[0].Reasons)
	}
}
