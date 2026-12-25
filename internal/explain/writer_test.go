package explain

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

type fakeComplete struct {
	out string
	err error
	saw string // last user prompt
}

func (f *fakeComplete) Complete(_ context.Context, _, user string) (string, error) {
	f.saw = user
	return f.out, f.err
}

func sampleRecs() []domain.Recommendation {
	return []domain.Recommendation{{
		Workload:       domain.WorkloadRef{Cluster: "kind-gitsize", Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
		MonthlySavings: 24.82,
		Confidence:     domain.High,
		Containers: []domain.ContainerRec{{
			Container: "api",
			Current:   domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 2 << 30},
			Proposed:  domain.Resources{CPURequestMilli: 500, MemRequestBytes: 1232 << 20},
			Usage:     domain.UsageStats{Window: 14 * 24 * time.Hour, CPUP95Milli: 200, MemMaxBytes: 1 << 30},
			Reasons:   []string{"cpu: p95 200m"},
		}},
	}}
}

func TestWriterFallsBackOnInventedNumbers(t *testing.T) {
	fallback := "## Summary\n\nDeterministic body with $24.82 and 200m.\n"
	w := &Writer{
		Enabled:  true,
		Complete: &fakeComplete{out: "This PR saves about $77/mo based on p95 of 200m."},
		Redact:   false,
	}
	got, err := w.PRBody(context.Background(), sampleRecs(), fallback)
	if err != nil {
		t.Fatal(err)
	}
	if got != fallback {
		t.Fatalf("want fallback, got %q", got)
	}
}

func TestWriterAcceptsFaithfulRewrite(t *testing.T) {
	fallback := "deterministic"
	w := &Writer{
		Enabled:  true,
		Complete: &fakeComplete{out: "Rightsizing shop/checkout saves 24.82 per month; p95 CPU is 200."},
		Redact:   false,
	}
	got, err := w.PRBody(context.Background(), sampleRecs(), fallback)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "24.82") || !strings.Contains(got, "200") {
		t.Fatalf("unexpected body: %q", got)
	}
	if got == fallback {
		t.Fatal("expected LLM rewrite, got fallback")
	}
}

func TestWriterFallsBackOnAPIError(t *testing.T) {
	fallback := "deterministic"
	w := &Writer{Enabled: true, Complete: &fakeComplete{err: errors.New("boom")}, Redact: false}
	got, err := w.PRBody(context.Background(), sampleRecs(), fallback)
	if err != nil || got != fallback {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestWriterRedactsBeforeSend(t *testing.T) {
	fc := &fakeComplete{out: "ns-1/wl-1 saves 24.82; p95 is 200."}
	w := &Writer{Enabled: true, Complete: fc, Redact: true}
	fallback := "shop/checkout"
	got, err := w.PRBody(context.Background(), sampleRecs(), fallback)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fc.saw, "shop") || strings.Contains(fc.saw, "checkout") {
		t.Fatalf("prompt still had real names: %s", fc.saw)
	}
	if !strings.Contains(got, "shop") || !strings.Contains(got, "checkout") {
		t.Fatalf("restored body missing names: %q", got)
	}
}

func TestDisabledWriter(t *testing.T) {
	w := &Writer{Enabled: false, Complete: &fakeComplete{out: "should not run"}}
	got, err := w.PRBody(context.Background(), sampleRecs(), "fallback")
	if err != nil || got != "fallback" {
		t.Fatalf("got %q %v", got, err)
	}
}

// The kube context (WorkloadRef.Cluster) is part of the JSON; on EKS it is an ARN holding the
// AWS account id, so --redact must hide it too.
func TestWriterRedactsClusterName(t *testing.T) {
	recs := sampleRecs()
	recs[0].Workload.Cluster = "arn:aws:eks:us-east-1:123456789012:cluster/prod"
	fc := &fakeComplete{out: "cluster-1 ns-1/wl-1 saves 24.82."}
	w := &Writer{Enabled: true, Complete: fc, Redact: true}
	got, err := w.PRBody(context.Background(), recs, "shop/checkout")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fc.saw, "123456789012") || strings.Contains(fc.saw, "arn:aws") {
		t.Fatalf("prompt leaked the cluster name: %s", fc.saw)
	}
	if !strings.HasPrefix(got, recs[0].Workload.Cluster+" shop/checkout") {
		t.Errorf("restored body = %q", got)
	}
}
