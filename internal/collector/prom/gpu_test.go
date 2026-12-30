package prom

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

func TestGPUQueriesStable(t *testing.T) {
	qs := GPUQueries(checkout, "api", 14*24*time.Hour)
	if len(qs) != 5 {
		t.Fatalf("len = %d", len(qs))
	}
	seen := map[string]bool{}
	for _, q := range qs {
		if q.PromQL == "" || seen[q.Name] {
			t.Fatalf("bad query %+v", q)
		}
		seen[q.Name] = true
		if !strings.Contains(q.PromQL, "shop") {
			t.Fatalf("expected namespace in %s: %s", q.Name, q.PromQL)
		}
	}
	if !strings.Contains(qs[0].PromQL, "nvidia_com_gpu") {
		t.Fatalf("request query: %s", qs[0].PromQL)
	}
}

func TestAttachGPU(t *testing.T) {
	window := 24 * time.Hour
	qs := GPUQueries(checkout, "api", window)
	byName := map[string]float64{
		"gpu_requested":   2,
		"gpu_util_p95":    3.5,
		"gpu_fb_used_p99": 256 << 20,
		"gpu_fb_free_p99": 768 << 20,
		"gpu_idle_frac":   0.8,
	}
	answers := map[string]float64{}
	for _, q := range qs {
		answers[q.PromQL] = byName[q.Name]
	}
	src := NewSource(fakeQuerier{answers: answers}, func() time.Time { return time.Unix(0, 0) })
	u := domain.UsageStats{Window: window}
	if err := src.AttachGPU(context.Background(), checkout, "api", window, &u); err != nil {
		t.Fatal(err)
	}
	if u.GPU == nil || u.GPU.Requested != 2 || u.GPU.UtilP95Pct != 3.5 || u.GPU.IdleHoursPct != 0.8 {
		t.Fatalf("gpu = %+v", u.GPU)
	}
	if u.GPU.MemUsedP99MiB != 256 || u.GPU.MemTotalMiB != 1024 {
		t.Fatalf("mem = %+v", u.GPU)
	}
}

func TestAttachGPUAbsent(t *testing.T) {
	src := NewSource(fakeQuerier{}, func() time.Time { return time.Unix(0, 0) })
	u := domain.UsageStats{}
	if err := src.AttachGPU(context.Background(), checkout, "api", time.Hour, &u); err != nil {
		t.Fatal(err)
	}
	if u.GPU != nil {
		t.Fatalf("want nil GPU, got %+v", u.GPU)
	}
}

// countingQuerier counts queries and answers from a fakeQuerier.
type countingQuerier struct {
	fakeQuerier
	n int
}

func (c *countingQuerier) Query(ctx context.Context, q string, ts time.Time) ([]Sample, error) {
	c.n++
	return c.fakeQuerier.Query(ctx, q, ts)
}

// A container that requests no GPU makes one GPU query, not five, and gets no GPU info even when
// its pod shows GPU utilization (DCGM is per pod: a sidecar next to the GPU container).
func TestAttachGPUOnlyWhenRequested(t *testing.T) {
	window := time.Hour
	answers := map[string]float64{}
	for _, q := range GPUQueries(checkout, "sidecar", window) {
		if q.Name != "gpu_requested" {
			answers[q.PromQL] = 50 // the pod's GPU is busy, but this container did not request it
		}
	}
	q := &countingQuerier{fakeQuerier: fakeQuerier{answers: answers}}
	u := domain.UsageStats{Window: window}
	if err := NewSource(q, nil).AttachGPU(context.Background(), checkout, "sidecar", window, &u); err != nil {
		t.Fatal(err)
	}
	if u.GPU != nil || q.n != 1 {
		t.Errorf("GPU = %+v after %d queries; want none after 1", u.GPU, q.n)
	}
}
