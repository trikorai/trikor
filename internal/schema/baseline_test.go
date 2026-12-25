package schema

import (
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

func baselineRec() domain.Recommendation {
	return domain.Recommendation{
		Workload:   domain.WorkloadRef{Cluster: "kind-gitsize", Namespace: "shop", Kind: domain.Deployment, Name: "api--x"},
		Confidence: domain.High, MonthlySavings: 12.5, CPURequestChangeMilli: -500, MemRequestChangeBytes: -1 << 29,
		Containers: []domain.ContainerRec{{
			Container: "app<!-- -->",
			Current:   domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 1 << 30},
			Proposed:  domain.Resources{CPURequestMilli: 500, MemRequestBytes: 1 << 29},
			Usage:     domain.UsageStats{Window: 14 * 24 * time.Hour, DataCoverage: 0.97, CPUP95Milli: 200, MemMaxBytes: 300 << 20, OOMKills: 1},
		}},
	}
}

func TestBaselineRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 18, 9, 30, 0, 0, time.FixedZone("x", 3600))
	b := NewBaseline("abc123", []domain.Recommendation{baselineRec()}, at)
	m, err := BaselineMarker(b)
	if err != nil {
		t.Fatal(err)
	}
	// The marker is one hidden comment: nothing in the data can close it early.
	if strings.Count(m, "-->") != 1 || !strings.HasSuffix(m, "\n-->") || !strings.HasPrefix(m, "<!-- trikor.baseline/v1\n") {
		t.Fatalf("marker = %s", m)
	}
	body := "## Summary\n\ntext\n\n" + m + "\n\n<!-- trikor:id=abc123 -->\n"
	got, err := ParseBaseline([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	w := got.Workloads[0]
	c := w.Containers[0]
	if got.ID != "abc123" || got.RecordedAt != "2026-12-18T08:30:00Z" || w.Workload.Name != "api--x" || c.Name != "app<!-- -->" ||
		c.Before.CPURequestMillicores != 1000 || c.Expected.MemoryRequestBytes != 1<<29 || c.Usage.OOMRestarts != 1 || w.EstimatedMonthlySavingUSD != 12.5 {
		t.Errorf("round trip = %+v", got)
	}
	// A bare JSON document works too, and unknown (newer, additive) fields are ignored.
	raw := strings.TrimSuffix(strings.TrimPrefix(m, "<!-- trikor.baseline/v1\n"), "\n-->")
	raw = strings.Replace(raw, `"schema"`, `"future_field":1,"schema"`, 1)
	if _, err := ParseBaseline([]byte(raw)); err != nil {
		t.Errorf("bare JSON: %v", err)
	}
}

func TestParseBaselineErrors(t *testing.T) {
	m, _ := BaselineMarker(NewBaseline("a", []domain.Recommendation{baselineRec()}, time.Now()))
	empty, _ := BaselineMarker(NewBaseline("a", nil, time.Now()))
	tests := []struct{ name, src, want string }{
		{"no marker", "## a PR written by a human", "no trikor.baseline/v1 marker"},
		{"two markers", m + "\n" + m, "found 2"},
		{"unclosed", "<!-- trikor.baseline/v1\n{", "not closed"},
		{"bad json", "<!-- trikor.baseline/v1\n{nope\n-->", "decode baseline"},
		{"wrong schema", `{"schema":"trikor.baseline/v9","workloads":[{}]}`, `want "trikor.baseline/v1"`},
		{"no workloads", empty, "no workloads"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseBaseline([]byte(tt.src)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}
