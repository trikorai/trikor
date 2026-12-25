package cli

import (
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/domain"
)

func TestPolicySet(t *testing.T) {
	c := config.Default().Policy
	half, seven := 0.5, 7.0
	c.Profiles.Stateful = config.Profile{MemHeadroom: &half, MinMonthlySaving: &seven}
	c.MinCPU, c.RoundMemory = "25m", "16Mi"
	s := policiesFromConfig(c)

	dep := s.forWorkload(domain.Workload{Ref: domain.WorkloadRef{Kind: domain.Deployment}})
	if dep.Profile != "stateless" || dep.MinCPUMilli != 25 || dep.RoundMemBytes != 16<<20 || dep.MinChangePct != 0.10 {
		t.Errorf("base tunables not mapped: %+v", dep)
	}
	sts := s.forWorkload(domain.Workload{Ref: domain.WorkloadRef{Kind: domain.StatefulSet}})
	if sts.MemHeadroom != 0.5 || sts.MaxReductionPerPR != 0.25 || sts.MinMonthlySaving != 7 {
		t.Errorf("stateful profile (user over shipped defaults) = %+v", sts)
	}
	// --min-saving wins over every profile.
	if got := s.withMinSaving(0).forWorkload(domain.Workload{Ref: domain.WorkloadRef{Kind: domain.StatefulSet}}); got.MinMonthlySaving != 0 {
		t.Errorf("flag override lost: %v", got.MinMonthlySaving)
	}
}

func TestSplitReportOnly(t *testing.T) {
	recs := []domain.Recommendation{
		{Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"}},
		{Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.CronJob, Name: "backup"}, ReportOnly: "CronJobs and Jobs are report-only in v0.1"},
	}
	pr, skips := splitReportOnly(recs)
	if len(pr) != 1 || pr[0].Workload.Name != "api" || len(skips) != 1 ||
		!strings.Contains(skips[0].Reason, "report-only: CronJobs and Jobs") {
		t.Errorf("pr = %v, skips = %+v", pr, skips)
	}
}

func TestRenderMarksReportOnly(t *testing.T) {
	recs := []domain.Recommendation{{
		Workload:   domain.WorkloadRef{Namespace: "shop", Kind: domain.CronJob, Name: "backup"},
		Containers: []domain.ContainerRec{{Container: "dump", Current: domain.Resources{CPURequestMilli: 500}, Proposed: domain.Resources{CPURequestMilli: 250}}},
		Confidence: domain.Medium, ReportOnly: "CronJobs and Jobs are report-only in v0.1",
	}}
	for name, render := range map[string]renderer{"table": renderTable, "md": renderMarkdown} {
		var b strings.Builder
		if err := render(&b, recs, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), "Report-only (no PR)") || !strings.Contains(b.String(), "shop/CronJob/backup: CronJobs and Jobs are report-only in v0.1") {
			t.Errorf("%s:\n%s", name, b.String())
		}
	}
}
