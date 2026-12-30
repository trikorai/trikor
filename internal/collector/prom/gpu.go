package prom

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// IdleUtilThresholdPct is the GPU util below which a sample counts as idle (architecture §17).
const IdleUtilThresholdPct = 5.0

// GPUQueries builds DCGM + kube-state-metrics PromQL for one container's GPUs.
// Exported so the exact queries are testable. Empty results mean "no GPU / no exporter".
func GPUQueries(w domain.WorkloadRef, container string, window time.Duration) []NamedQuery {
	ns := strconv.Quote(w.Namespace)
	pod := strconv.Quote(PodRegex(w))
	ctr := strconv.Quote(container)
	win := promDuration(window)
	step := promDuration(Step)
	sub := "[" + win + ":" + step + "]"

	// kube-state-metrics names the resource nvidia_com_gpu.
	req := fmt.Sprintf(`sum(kube_pod_container_resource_requests{namespace=%s,container=%s,pod=~%s,resource="nvidia_com_gpu",unit="integer"})`, ns, ctr, pod)
	// DCGM exporter: match pods by exported namespace/pod labels (common DCGM-exporter layout).
	util := fmt.Sprintf(`avg by (pod) (DCGM_FI_DEV_GPU_UTIL{namespace=%s,pod=~%s})`, ns, pod)
	fbUsed := fmt.Sprintf(`avg by (pod) (DCGM_FI_DEV_FB_USED{namespace=%s,pod=~%s})`, ns, pod)
	fbFree := fmt.Sprintf(`avg by (pod) (DCGM_FI_DEV_FB_FREE{namespace=%s,pod=~%s})`, ns, pod)
	idle := fmt.Sprintf(`avg by (pod) (DCGM_FI_DEV_GPU_UTIL{namespace=%s,pod=~%s} < bool %g)`, ns, pod, IdleUtilThresholdPct)

	qq := func(p, inner string) string { return fmt.Sprintf(`max(quantile_over_time(%s, (%s)%s))`, p, inner, sub) }
	avg := func(inner string) string { return fmt.Sprintf(`max(avg_over_time((%s)%s))`, inner, sub) }

	return []NamedQuery{
		{"gpu_requested", req},
		{"gpu_util_p95", qq("0.95", util)},
		{"gpu_fb_used_p99", qq("0.99", fbUsed)},
		{"gpu_fb_free_p99", qq("0.99", fbFree)},
		{"gpu_idle_frac", avg(idle)},
	}
}

// AttachGPU fills u.GPU when the pod requests a GPU or DCGM reports utilization.
// Missing DCGM series are treated as zeros (report-only; never fails the CPU/mem path).
func (s *Source) AttachGPU(ctx context.Context, w domain.WorkloadRef, container string, window time.Duration, u *domain.UsageStats) error {
	if u == nil {
		return nil
	}
	qs := GPUQueries(w, container, window)
	at := s.now()
	// The request is the only per-container GPU signal (DCGM reports per pod): a container that
	// requests no GPU is not a GPU container, even next to one, and needs no DCGM queries.
	i := slices.IndexFunc(qs, func(q NamedQuery) bool { return q.Name == "gpu_requested" })
	req, err := s.scalar(ctx, qs[i].PromQL, at)
	if err != nil {
		return fmt.Errorf("gpu %s/%s %s: %w", w, container, qs[i].Name, err)
	}
	return s.attachGPUWith(ctx, w, container, window, int64(math.Round(req)), at, u)
}

// attachGPUWith runs the DCGM queries at at, the instant the request was read, for a container
// that requests `requested` GPUs (none: no GPU info). NamespaceUsage supplies the request from
// its batched query.
func (s *Source) attachGPUWith(ctx context.Context, w domain.WorkloadRef, container string, window time.Duration, requested int64, at time.Time, u *domain.UsageStats) error {
	if requested <= 0 {
		return nil
	}
	qs := GPUQueries(w, container, window)
	i := slices.IndexFunc(qs, func(q NamedQuery) bool { return q.Name == "gpu_requested" })
	vals, err := s.runAll(ctx, slices.Delete(slices.Clone(qs), i, i+1), at)
	if err != nil {
		return fmt.Errorf("gpu %s/%s %w", w, container, err)
	}
	util := vals["gpu_util_p95"]
	fbUsed := vals["gpu_fb_used_p99"]
	fbFree := vals["gpu_fb_free_p99"]
	idleFrac := vals["gpu_idle_frac"]
	totalMiB := int64(math.Ceil((fbUsed + fbFree) / (1 << 20)))
	u.GPU = &domain.GPUStats{
		Requested:     requested,
		UtilP95Pct:    util,
		MemUsedP99MiB: int64(math.Ceil(fbUsed / (1 << 20))),
		MemTotalMiB:   totalMiB,
		IdleHoursPct:  math.Min(1, math.Max(0, idleFrac)),
	}
	return nil
}
