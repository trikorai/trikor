// Package metrics renders trikor's scan results in the Prometheus text exposition format
// (version 0.0.4) for `trikor serve`. It uses only the standard library and only numbers that
// came from the recommender (CLAUDE.md rule 2): it formats, it never computes recommendations.
package metrics

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// ContentType is the Content-Type of Render's output.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// Container is one scanned container: what it requests now and what it used. Every scanned
// container is exported, skipped or not, so dashboards see current cost for the whole cluster.
type Container struct {
	Workload  domain.WorkloadRef
	Container string
	Current   domain.Resources
	Usage     domain.UsageStats
	IdleCost  float64 // idle $/month from recommender.IdleMonthlyCost; NaN/Inf are dropped
}

// Workload is the recommender's result for one workload. SkipCategory is the bounded
// category of the first rejection (recommender.RejectionCategory); unused unless Skipped.
type Workload struct {
	Rec          domain.Recommendation
	SkipCategory string
}

// Snapshot is one scan's results plus the scan loop's own health.
type Snapshot struct {
	Cluster      string
	Version      string
	Window       time.Duration
	ScanTime     time.Time // end of the last successful scan; zero = none yet
	ScanDuration time.Duration
	Success      bool // whether the most recent scan succeeded
	ScansOK      int
	ScansFailed  int
	Containers   []Container
	Workloads    []Workload
	// AllocationLabels are the configured costAllocation.labels; none = no allocation series.
	AllocationLabels []string
}

// Unallocated is allocation_group's value for workloads without the first allocation label.
const Unallocated = "(unallocated)"

type sample struct {
	labels [][2]string
	value  float64
}

type family struct {
	name, help, typ string
	samples         []sample
}

// Render writes s in the Prometheus text format. Output is deterministic (sorted).
func Render(w io.Writer, s Snapshot) error {
	bw := bufio.NewWriter(w)
	for _, f := range families(s) {
		writeFamily(bw, f)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("write metrics: %w", err)
	}
	return nil
}

func families(s Snapshot) []family {
	cl := [2]string{"cluster", s.Cluster}

	scan := []family{
		{name: "trikor_info", help: "Build and scan settings; value is always 1.", typ: "gauge",
			samples: []sample{{labels: [][2]string{cl, {"version", s.Version}, {"window", s.Window.String()}}, value: 1}}},
		{name: "trikor_last_scan_success", help: "1 if the most recent scan succeeded, else 0.", typ: "gauge",
			samples: []sample{{labels: [][2]string{cl}, value: b2f(s.Success)}}},
		{name: "trikor_scans_total", help: "Scans run since start, by result.", typ: "counter",
			samples: []sample{
				{labels: [][2]string{cl, {"result", "error"}}, value: float64(s.ScansFailed)},
				{labels: [][2]string{cl, {"result", "success"}}, value: float64(s.ScansOK)},
			}},
	}
	if s.ScanTime.IsZero() {
		return scan // nothing scanned yet: health only
	}
	scan = append(scan,
		family{name: "trikor_last_scan_timestamp_seconds", help: "Unix time the last successful scan finished.", typ: "gauge",
			samples: []sample{{labels: [][2]string{cl}, value: float64(s.ScanTime.Unix())}}},
		family{name: "trikor_last_scan_duration_seconds", help: "Duration of the last successful scan.", typ: "gauge",
			samples: []sample{{labels: [][2]string{cl}, value: s.ScanDuration.Seconds()}}},
	)

	req := family{name: "trikor_container_requests", help: "Current resource requests (cpu in cores, memory in bytes).", typ: "gauge"}
	lim := family{name: "trikor_container_limits", help: "Current resource limits; absent when unset.", typ: "gauge"}
	use := family{name: "trikor_container_usage", help: "Observed usage over the window (cpu in cores, memory in bytes).", typ: "gauge"}
	cov := family{name: "trikor_container_data_coverage_ratio", help: "Fraction of the window with usage samples (0-1).", typ: "gauge"}
	idle := family{name: "trikor_container_idle_cost_monthly_dollars", help: "Estimated monthly cost of requested-but-unused resources.", typ: "gauge"}
	for _, c := range s.Containers {
		ctr := append(workloadLabels(cl, c.Workload), [2]string{"container", c.Container})
		addResources(&req, ctr, c.Current.CPURequestMilli, c.Current.MemRequestBytes)
		addResources(&lim, ctr, c.Current.CPULimitMilli, c.Current.MemLimitBytes)
		addUsage(&use, ctr, c.Usage)
		cov.samples = append(cov.samples, sample{labels: ctr, value: c.Usage.DataCoverage})
		idle.samples = append(idle.samples, sample{labels: ctr, value: c.IdleCost})
	}

	rreq := family{name: "trikor_container_recommended_requests", help: "Recommended requests (cpu in cores, memory in bytes); absent for skipped workloads.", typ: "gauge"}
	rlim := family{name: "trikor_container_recommended_limits", help: "Recommended limits; absent when unset or skipped.", typ: "gauge"}
	sav := family{name: "trikor_workload_monthly_savings_dollars", help: "Estimated monthly saving if the recommendation is applied.", typ: "gauge"}
	skip := family{name: "trikor_workload_skipped", help: "1 for each workload trikor will not resize, by reason category.", typ: "gauge"}
	var total float64
	var nRec, nSkip int
	for _, w := range s.Workloads {
		r := w.Rec
		wl := workloadLabels(cl, r.Workload)
		if r.Skipped {
			nSkip++
			skip.samples = append(skip.samples, sample{labels: with(wl, "reason", cmp.Or(w.SkipCategory, "other")), value: 1})
			continue
		}
		nRec++
		total += r.MonthlySavings
		sav.samples = append(sav.samples, sample{labels: with(wl, "confidence", string(r.Confidence)), value: r.MonthlySavings})
		for _, c := range r.Containers {
			ctr := with(wl, "container", c.Container)
			addResources(&rreq, ctr, c.Proposed.CPURequestMilli, c.Proposed.MemRequestBytes)
			addResources(&rlim, ctr, c.Proposed.CPULimitMilli, c.Proposed.MemLimitBytes)
		}
	}
	totals := []family{
		{name: "trikor_monthly_savings_dollars", help: "Sum of estimated monthly savings over recommended workloads.", typ: "gauge",
			samples: []sample{{labels: [][2]string{cl}, value: total}}},
		{name: "trikor_workloads", help: "Workloads in the last scan, by state.", typ: "gauge",
			samples: []sample{
				{labels: [][2]string{cl, {"state", "recommended"}}, value: float64(nRec)},
				{labels: [][2]string{cl, {"state", "skipped"}}, value: float64(nSkip)},
			}},
	}
	return append(append(scan, totals...), req, lim, rreq, rlim, use, cov, idle, sav, skip, allocation(s, cl))
}

// allocation is the kube-state-metrics-style info series: join it on (cluster, namespace, kind,
// workload) to group any trikor metric by team, e.g.
// sum by (allocation_group) (trikor_workload_monthly_savings_dollars * on(cluster,namespace,kind,workload) group_left(allocation_group) trikor_workload_allocation)
func allocation(s Snapshot, cl [2]string) family {
	f := family{name: "trikor_workload_allocation", help: "Cost-allocation labels per workload (value always 1); allocation_group is the first configured label's value.", typ: "gauge"}
	if len(s.AllocationLabels) == 0 {
		return f
	}
	for _, w := range s.Workloads {
		labels := with(workloadLabels(cl, w.Rec.Workload), "allocation_group", cmp.Or(w.Rec.Allocation[s.AllocationLabels[0]], Unallocated))
		for _, k := range s.AllocationLabels {
			if v := w.Rec.Allocation[k]; v != "" {
				labels = append(labels, [2]string{LabelName(k), v})
			}
		}
		f.samples = append(f.samples, sample{labels: labels, value: 1})
	}
	return f
}

func workloadLabels(cl [2]string, w domain.WorkloadRef) [][2]string {
	return [][2]string{cl, {"namespace", w.Namespace}, {"kind", string(w.Kind)}, {"workload", w.Name}}
}

// addResources adds cpu (cores) and memory (bytes) samples; zero means unset and is skipped.
func addResources(f *family, labels [][2]string, cpuMilli, memBytes int64) {
	if cpuMilli > 0 {
		f.samples = append(f.samples, sample{labels: with(labels, "resource", "cpu"), value: float64(cpuMilli) / 1000})
	}
	if memBytes > 0 {
		f.samples = append(f.samples, sample{labels: with(labels, "resource", "memory"), value: float64(memBytes)})
	}
}

func addUsage(f *family, labels [][2]string, u domain.UsageStats) {
	for _, q := range []struct {
		quantile string
		cpu, mem int64
	}{
		{"0.5", u.CPUP50Milli, u.MemP50Bytes},
		{"0.95", u.CPUP95Milli, u.MemP95Bytes},
		{"0.99", u.CPUP99Milli, u.MemP99Bytes},
		{"1", u.CPUMaxMilli, u.MemMaxBytes},
	} {
		ql := with(labels, "quantile", q.quantile)
		addResources(f, ql, q.cpu, q.mem)
	}
}

func with(labels [][2]string, k, v string) [][2]string {
	return append(slices.Clone(labels), [2]string{k, v})
}

func writeFamily(w *bufio.Writer, f family) {
	samples := make([]sample, 0, len(f.samples))
	for _, s := range f.samples {
		if !math.IsNaN(s.value) && !math.IsInf(s.value, 0) {
			samples = append(samples, s)
		}
	}
	if len(samples) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", f.name, f.help, f.name, f.typ)
	lines := make([]string, 0, len(samples))
	for _, s := range samples {
		lines = append(lines, f.name+labelString(s.labels)+" "+strconv.FormatFloat(s.value, 'f', -1, 64))
	}
	slices.Sort(lines)
	for _, l := range lines {
		_, _ = w.WriteString(l + "\n") // bufio errors are sticky; Render checks Flush
	}
}

func labelString(labels [][2]string) string {
	sorted := slices.Clone(labels)
	slices.SortFunc(sorted, func(a, b [2]string) int { return cmp.Compare(a[0], b[0]) })
	parts := make([]string, 0, len(sorted))
	for _, l := range sorted {
		parts = append(parts, l[0]+`="`+escape(l[1])+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// escape applies the exposition format's label-value escaping.
func escape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// LabelName turns a Kubernetes label key into a valid Prometheus label name, the way
// kube-state-metrics does: prefix "label_", and every character outside [a-zA-Z0-9_] becomes
// "_" (app.kubernetes.io/part-of → label_app_kubernetes_io_part_of). The prefix keeps it from
// clashing with trikor's own labels (namespace, workload, …).
func LabelName(key string) string {
	var b strings.Builder
	b.WriteString("label_")
	for _, r := range key {
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
