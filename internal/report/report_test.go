package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gitsize/gitsize/internal/domain"
	"github.com/gitsize/gitsize/internal/testutil"
)

func ref(ns, name string) domain.WorkloadRef {
	return domain.WorkloadRef{Namespace: ns, Kind: domain.Deployment, Name: name}
}

// sample has two namespaces; the reason text contains HTML to prove html/template escapes it.
func sample() Data {
	return Data{
		GeneratedAt: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC),
		Window:      "14d",
		Cluster:     "kind-gitsize",
		Recommendations: []domain.Recommendation{
			{
				Workload: ref("shop", "frontend"), Confidence: domain.High, MonthlySavings: 12.5,
				Containers: []domain.ContainerRec{{
					Container: "web",
					Current:   domain.Resources{CPURequestMilli: 500, MemRequestBytes: 512 << 20},
					Proposed:  domain.Resources{CPURequestMilli: 250, MemRequestBytes: 512 << 20},
					Reasons:   []string{"cpu p95 120m + 20% headroom <b>bold</b>"},
				}},
			},
			{
				Workload: ref("shop", "checkout"), Confidence: domain.Low, MonthlySavings: 40,
				Containers: []domain.ContainerRec{{
					Container: "api",
					Current:   domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 2 << 30, MemLimitBytes: 2 << 30},
					Proposed:  domain.Resources{CPURequestMilli: 500, MemRequestBytes: 1232 << 20, MemLimitBytes: 1232 << 20},
					Reasons:   []string{"capped at -50% per PR"},
				}},
			},
			{
				Workload: ref("data", "etl"), Confidence: domain.Medium, MonthlySavings: 7.25,
				Containers: []domain.ContainerRec{{
					Container: "worker",
					Current:   domain.Resources{CPURequestMilli: 200, MemRequestBytes: 256 << 20},
					Proposed:  domain.Resources{CPURequestMilli: 100, MemRequestBytes: 128 << 20},
				}},
			},
		},
		Skipped: []domain.Recommendation{
			{Workload: ref("shop", "cart"), Skipped: true, SkipReason: "below the $5.00 minimum"},
		},
		Idle: []IdleRow{
			{Workload: ref("data", "etl"), Container: "worker", MonthlyCost: 3.1, CPUCost: 2.0, MemCost: 1.1},
			{Workload: ref("shop", "checkout"), Container: "api", MonthlyCost: 61.32, CPUCost: 52.56, MemCost: 8.76},
		},
	}
}

func TestSummarize(t *testing.T) {
	in := sample()
	s := Summarize(in)

	if s.TotalSaving != 59.75 {
		t.Errorf("TotalSaving = %v, want 59.75", s.TotalSaving)
	}
	if s.TotalIdle != 64.42 || s.TotalIdleCPU != 54.56 || s.TotalIdleMem != 9.86 {
		t.Errorf("idle totals = %v cpu=%v mem=%v", s.TotalIdle, s.TotalIdleCPU, s.TotalIdleMem)
	}
	want := []NamespaceTotal{
		{Namespace: "shop", Workloads: 2, Saving: 52.5, IdleCost: 61.32, IdleCPU: 52.56, IdleMemory: 8.76},
		{Namespace: "data", Workloads: 1, Saving: 7.25, IdleCost: 3.1, IdleCPU: 2.0, IdleMemory: 1.1},
	}
	if len(s.ByNamespace) != len(want) {
		t.Fatalf("ByNamespace = %+v", s.ByNamespace)
	}
	for i, w := range want {
		if s.ByNamespace[i] != w {
			t.Errorf("ByNamespace[%d] = %+v, want %+v", i, s.ByNamespace[i], w)
		}
	}
	if s.Recommendations[0].Workload.Name != "checkout" || s.Idle[0].Workload.Name != "checkout" {
		t.Errorf("not sorted by value desc: %+v", s.Recommendations)
	}
	if in.Recommendations[0].Workload.Name != "frontend" {
		t.Error("Summarize must not reorder the caller's slice")
	}
}

func TestSummarizeEmpty(t *testing.T) {
	s := Summarize(Data{})
	if s.TotalSaving != 0 || len(s.ByNamespace) != 0 {
		t.Errorf("empty summary = %+v", s)
	}
}

func TestSummarizeGPU(t *testing.T) {
	d := sample()
	d.GPU = []GPURow{
		{Workload: ref("ml", "infer"), Container: "server", Requested: 1, UtilP95Pct: 2, IdleHoursPct: 0.9, MonthlyCost: 100},
		{Workload: ref("ml", "train"), Container: "worker", Requested: 2, UtilP95Pct: 10, IdleHoursPct: 0.4, MonthlyCost: 200},
	}
	s := Summarize(d)
	if s.TotalGPU != 300 || s.GPU[0].Workload.Name != "train" {
		t.Fatalf("TotalGPU=%v GPU=%+v", s.TotalGPU, s.GPU)
	}
	var buf bytes.Buffer
	if err := Markdown(&buf, d); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "Idle / underused GPUs") || !strings.Contains(buf.String(), "idle GPU $300.00") {
		t.Fatalf("markdown missing GPU section:\n%s", buf.String())
	}
}

func TestHTMLGolden(t *testing.T) {
	var buf bytes.Buffer
	if err := HTML(&buf, sample()); err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "report/sample.html", buf.Bytes())
}

func TestHTMLEscapesAndEmpty(t *testing.T) {
	var buf bytes.Buffer
	if err := HTML(&buf, sample()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "<b>bold</b>") || !strings.Contains(buf.String(), "&lt;b&gt;bold&lt;/b&gt;") {
		t.Error("reason text must be HTML-escaped")
	}
	buf.Reset()
	if err := HTML(&buf, Data{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "No recommendations.") || strings.Contains(buf.String(), "<script") {
		t.Errorf("empty report:\n%s", buf.String())
	}
}

func TestMarkdown(t *testing.T) {
	var buf bytes.Buffer
	if err := Markdown(&buf, sample()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"# gitsize waste audit",
		"Cluster: `kind-gitsize` · Window: 14d · Generated: 2026-12-01 09:30 UTC",
		"**3 workload(s), total saving ~$59.75/month** · idle cost $64.42/month",
		"| shop | 2 | 52.50 | 61.32 |",
		"| shop/checkout | api | 1000m → 500m | - | 2048Mi → 1232Mi | 2048Mi → 1232Mi | low | 40.00 |",
		"### shop/checkout (Deployment)",
		"- `api` capped at -50% per PR",
		"## Skipped",
		"- shop/cart: below the $5.00 minimum",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("markdown missing %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "shop/checkout | api") > strings.Index(out, "shop/frontend | web") {
		t.Error("recommendations must be sorted by saving desc")
	}
}

func TestMarkdownEscapesPipes(t *testing.T) {
	d := Data{Recommendations: []domain.Recommendation{{
		Workload:   ref("ns", "a|b"),
		Containers: []domain.ContainerRec{{Container: "c"}},
	}}}
	var buf bytes.Buffer
	if err := Markdown(&buf, d); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `ns/a\|b`) {
		t.Errorf("pipe not escaped:\n%s", buf.String())
	}
}

func TestJSON(t *testing.T) {
	var buf bytes.Buffer
	if err := JSON(&buf, sample()); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Cluster         string
		TotalSaving     float64
		TotalIdle       float64
		Recommendations []struct{ MonthlySavings float64 }
		Skipped         []struct{ SkipReason string }
		ByNamespace     []NamespaceTotal
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, buf.String())
	}
	if got.Cluster != "kind-gitsize" || got.TotalSaving != 59.75 || len(got.Recommendations) != 3 ||
		got.Recommendations[0].MonthlySavings != 40 || len(got.Skipped) != 1 || len(got.ByNamespace) != 2 {
		t.Errorf("json = %+v", got)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, bytes.ErrTooLarge }

func TestWriteErrors(t *testing.T) {
	tests := []struct {
		name string
		fn   func(w failWriter) error
	}{
		{"html", func(w failWriter) error { return HTML(w, sample()) }},
		{"markdown", func(w failWriter) error { return Markdown(w, sample()) }},
		{"json", func(w failWriter) error { return JSON(w, sample()) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.fn(failWriter{}); err == nil {
				t.Error("want write error")
			}
		})
	}
}
