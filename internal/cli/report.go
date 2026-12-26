package cli

import (
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/pricing"
	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/report"
)

// reportNow is the clock for the report header; tests replace it to get stable output.
var reportNow = time.Now

var reportFormats = map[string]func(io.Writer, report.Data) error{
	"html": report.HTML,
	"md":   report.Markdown,
	"json": report.JSON,
}

type reportFlags struct {
	recommendFlags
	groupBy string
}

func newReportCommand(deps Deps) *cobra.Command {
	fl := &reportFlags{}
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Render a shareable waste audit (html|md|json; needs Prometheus)",
		Long:  "Runs the same pipeline as `recommend` and renders the result, with idle cost and totals per namespace, as a report.\nExample: trikor report --context my-cluster --prometheus http://localhost:9090 > report.html",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runReport(cmd, deps, fl)
		},
	}
	addClusterFlags(cmd, &fl.scanFlags)
	f := cmd.Flags()
	f.StringVarP(&fl.output, "output", "o", "html", "output format: html|md|json")
	f.StringVar(&fl.confidence, "confidence", "low", "minimum confidence to show: high|medium|low")
	f.Float64Var(&fl.minSaving, "min-saving", -1, "minimum monthly saving in USD; -1 uses policy.minMonthlySaving")
	addWorkloadFlag(cmd, &fl.workloads)
	addMissingRequestsFlag(cmd, &fl.missingRequests)
	f.BoolVar(&fl.showSkipped, "show-skipped", true, "list skipped workloads with the reason")
	f.StringVar(&fl.groupBy, "group-by", "", "also total by this costAllocation label, e.g. team (default: the first costAllocation.labels key)")
	return cmd
}

func runReport(cmd *cobra.Command, deps Deps, fl *reportFlags) error {
	minConf, ok := confidenceRank[domain.Confidence(fl.confidence)]
	if !ok {
		return fmt.Errorf("--confidence must be high|medium|low, got %q", fl.confidence)
	}
	render, ok := reportFormats[fl.output]
	if !ok {
		return fmt.Errorf("--output must be html|md|json, got %q", fl.output)
	}
	d, err := gather(cmd, deps, &fl.scanFlags)
	if err != nil {
		return err
	}
	if d.rows == nil {
		return fmt.Errorf("report needs usage data: pass --prometheus or set prometheus.url in config")
	}

	groupBy, err := groupByKey(d.cfg.CostAllocation, fl.groupBy)
	if err != nil {
		return err
	}
	sel, err := selectWorkloads(d.workloads, fl.workloads)
	if err != nil {
		return err
	}
	policies := policiesFromConfig(d.cfg.Policy).withMinSaving(fl.minSaving).withMissingRequests(fl.missingRequests)
	shown, skipped := selectRecs(keepSelected(recommendAll(d, policies), sel), minConf, fl.showSkipped)
	return render(cmd.OutOrStdout(), report.Data{
		GroupBy:         groupBy,
		GeneratedAt:     reportNow(),
		Window:          config.Duration(d.window).String(),
		Cluster:         fl.kubeContext,
		Recommendations: shown,
		Skipped:         skipped,
		Idle:            selectedIdle(idleRows(d), sel),
		GPU:             gpuRows(d),
	})
}

// idleRows converts usage rows to report rows; the cost itself comes from the recommender.
func idleRows(d *clusterData) []report.IdleRow {
	var out []report.IdleRow
	for _, r := range d.rows {
		cpu, mem := d.ratesFor(r.workload.Ref)
		parts := recommender.IdleMonthlyBreakdown(r.container.Current, r.usage, r.workload.Replicas, cpu, mem)
		if parts.Total() > 0 {
			out = append(out, report.IdleRow{
				Workload: r.workload.Ref, Container: r.container.Name,
				MonthlyCost: parts.Total(), CPUCost: parts.CPU, MemCost: parts.Memory,
				Allocation: d.allocation(r.workload),
			})
		}
	}
	return out
}

// gpuRows surfaces DCGM idle evidence (report-only; pricing.GPUIdleMonthly).
func gpuRows(d *clusterData) []report.GPURow {
	var out []report.GPURow
	for _, r := range d.rows {
		g := r.usage.GPU
		if g == nil {
			continue
		}
		cost := pricing.GPUIdleMonthly(g)
		if g.IdleHoursPct <= 0 && g.UtilP95Pct <= 0 {
			continue
		}
		out = append(out, report.GPURow{
			Workload: r.workload.Ref, Container: r.container.Name,
			Requested: g.Requested, UtilP95Pct: g.UtilP95Pct, IdleHoursPct: g.IdleHoursPct, MonthlyCost: cost,
		})
	}
	return out
}
