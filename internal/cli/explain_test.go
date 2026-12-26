package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/testutil"
)

// The terminal view: each number next to the recommender's own reason for it.
func TestRecommendExplainGolden(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	out, err := run(t, "recommend", "--context", "kind-gitsize", "--prometheus", "http://p", "--window", "7d",
		"--confidence", "low", "--min-saving", "0", "--show-skipped", "-o", "explain")
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "cli/explain.txt", []byte(out))
	for _, noise := range []string{"**", "|---", "`"} {
		if strings.Contains(out, noise) {
			t.Errorf("explain must be plain text, found %q:\n%s", noise, out)
		}
	}
}

func TestRenderExplainHeaders(t *testing.T) {
	rec := domain.Recommendation{
		Workload: domain.WorkloadRef{Namespace: "jobs", Kind: domain.Deployment, Name: "worker"}, MonthlySavings: -0.23,
		Confidence: domain.Medium, ConfidenceReasons: []string{`container "worker" had no requests`},
		QoSChange: "BestEffort → Burstable",
		Containers: []domain.ContainerRec{{Container: "worker", Proposed: domain.Resources{CPURequestMilli: 10, MemRequestBytes: 32 << 20},
			Reasons: []string{"cpu: no request set — proposing 10m (p95 1m, +15% headroom); no limit is added", "qos: BestEffort → Burstable — the scheduler now reserves these requests"}}},
	}
	var b bytes.Buffer
	if err := renderExplain(&b, []domain.Recommendation{rec}, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"jobs/worker · Deployment · confidence medium · costs ~$0.23/month more",
		"⚠ QoS class: BestEffort → Burstable",
		`confidence medium: container "worker" had no requests`,
		"CPU request     - → 10m",
		"no request set — proposing 10m (p95 1m, +15% headroom); no limit is added",
		"note: qos: BestEffort → Burstable",
		"1 recommendation · estimate: costs ~$0.23/month more (requests × price; not a bill)",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
	b.Reset()
	if err := renderExplain(&b, nil, nil); err != nil || !strings.Contains(b.String(), "No recommendations") {
		t.Errorf("empty: %v %q", err, b.String())
	}
}
