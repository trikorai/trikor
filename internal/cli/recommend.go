package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/schema"
)

type recommendFlags struct {
	scanFlags
	output      string
	confidence  string
	minSaving   float64
	showSkipped bool
	workloads   []string // --workload: strict per-workload filter
}

func newRecommendCommand(deps Deps) *cobra.Command {
	fl := &recommendFlags{}
	cmd := &cobra.Command{
		Use:   "recommend",
		Short: "Compute safe requests/limits from usage (deterministic; needs Prometheus)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runRecommend(cmd, deps, fl)
		},
	}
	addClusterFlags(cmd, &fl.scanFlags)
	f := cmd.Flags()
	f.StringVarP(&fl.output, "output", "o", "table", "output format: table|explain|json|json-v1|md (explain: each value with its reasons; json-v1: versioned, with assumptions and evidence)")
	f.StringVar(&fl.confidence, "confidence", "low", "minimum confidence to show: high|medium|low")
	f.Float64Var(&fl.minSaving, "min-saving", -1, "minimum monthly saving in USD; -1 uses policy.minMonthlySaving")
	f.BoolVar(&fl.showSkipped, "show-skipped", false, "also list skipped workloads with the reason")
	addWorkloadFlag(cmd, &fl.workloads)
	addMissingRequestsFlag(cmd, &fl.missingRequests)
	return cmd
}

func runRecommend(cmd *cobra.Command, deps Deps, fl *recommendFlags) error {
	minConf, ok := confidenceRank[domain.Confidence(fl.confidence)]
	if !ok {
		return fmt.Errorf("--confidence must be high|medium|low, got %q", fl.confidence)
	}
	render, ok := renderers[fl.output]
	if !ok && fl.output != jsonV1 {
		return fmt.Errorf("--output must be table|explain|json|json-v1|md, got %q", fl.output)
	}
	fl.nodes = true
	d, err := gather(cmd, deps, &fl.scanFlags)
	if err != nil {
		return err
	}
	if d.rows == nil {
		return fmt.Errorf("recommend needs usage data: pass --prometheus or set prometheus.url in config")
	}

	sel, err := selectWorkloads(d.workloads, fl.workloads)
	if err != nil {
		return err
	}
	policies := policiesFromConfig(d.cfg.Policy).withMinSaving(fl.minSaving).withMissingRequests(fl.missingRequests)
	shown, skipped := selectRecs(keepSelected(recommendAll(d, policies), sel), minConf, fl.showSkipped)
	nodes := d.consolidation(applied(shown))
	if fl.output == jsonV1 {
		all := append(append([]domain.Recommendation{}, shown...), skipped...)
		doc := schema.NewRecommendations(all, d.window, assumptions(d, deps.PricingSource, policies.base))
		if nodes != nil {
			doc.SetConsolidation(*nodes)
		}
		return schema.Encode(cmd.OutOrStdout(), doc)
	}
	if err := render(cmd.OutOrStdout(), shown, skipped); err != nil {
		return err
	}
	if fl.output == "json" { // the legacy list stays a bare JSON array
		return nil
	}
	if err := writeNodesLine(cmd.OutOrStdout(), nodes); err != nil {
		return err
	}
	var warn bytes.Buffer
	writeWarnings(&warn, d.metricGaps)
	_, err = cmd.OutOrStdout().Write(warn.Bytes())
	return err
}

// applied keeps the recommendations a PR would apply (not skipped, not report-only).
func applied(recs []domain.Recommendation) []domain.Recommendation {
	var out []domain.Recommendation
	for _, r := range recs {
		if !r.Skipped && r.ReportOnly == "" {
			out = append(out, r)
		}
	}
	return out
}

// jsonV1 is the versioned document (internal/schema); "json" stays the legacy list.
const jsonV1 = "json-v1"

// rejections joins every reason a workload was skipped.
func rejections(r domain.Recommendation) string {
	if len(r.Rejections) > 0 {
		return strings.Join(r.Rejections, "; ")
	}
	return string(r.SkipReason)
}

// selectRecs splits recs into shown (not skipped, at least minConf, biggest saving first)
// and skipped (nil unless keepSkipped).
func selectRecs(recs []domain.Recommendation, minConf int, keepSkipped bool) (shown, skipped []domain.Recommendation) {
	for _, r := range recs {
		switch {
		case r.Skipped:
			skipped = append(skipped, r)
		case confidenceRank[r.Confidence] >= minConf:
			shown = append(shown, r)
		}
	}
	slices.SortStableFunc(shown, func(a, b domain.Recommendation) int { return cmp.Compare(b.MonthlySavings, a.MonthlySavings) })
	if !keepSkipped {
		skipped = nil
	}
	return shown, skipped
}

var confidenceRank = map[domain.Confidence]int{domain.Low: 0, domain.Medium: 1, domain.High: 2}

// policySet is the base policy plus per-kind profiles from config, and an optional
// --min-saving override that wins over every profile.
type policySet struct {
	base      recommender.Policy
	profiles  recommender.Profiles
	minSaving *float64
	missing   string // --missing-requests: wins over the policy and every profile
}

// withMissingRequests applies --missing-requests ("" keeps the config).
func (s policySet) withMissingRequests(v string) policySet {
	s.missing = v
	return s
}

// policiesFromConfig maps .trikor.yaml onto the recommender's defaults and shipped profiles.
func policiesFromConfig(c config.Policy) policySet {
	p := recommender.DefaultPolicy()
	p.CPUPercentile = c.CPUPercentile
	p.CPUHeadroom = c.CPUHeadroom
	p.MemHeadroom = c.MemHeadroom
	p.MaxReductionPerPR = c.MaxReductionPerPR
	p.MinCoverage = c.MinCoverage
	p.CPULimits = c.CPULimits
	p.MinMonthlySaving = c.MinMonthlySaving
	p.MinChangePct = c.MinChangePct
	p.ThrottleThreshold = c.ThrottleThreshold
	p.MinCPUMilli = c.MinCPU.Milli()
	p.RoundCPUMilli = c.RoundCPU.Milli()
	p.MinMemBytes = c.MinMemory.Bytes()
	p.RoundMemBytes = c.RoundMemory.Bytes()
	p.MissingRequests = c.MissingRequests
	ps := c.Profiles
	user := recommender.Profiles{
		Stateless: overrides(ps.Stateless), Stateful: overrides(ps.Stateful), CronJob: overrides(ps.CronJob),
		JVM: overrides(ps.JVM), GPU: overrides(ps.GPU),
	}
	return policySet{base: p, profiles: recommender.DefaultProfiles().Merge(user)}
}

func overrides(p config.Profile) recommender.Overrides {
	milli := func(q *config.Quantity) *int64 {
		if q == nil {
			return nil
		}
		v := q.Milli()
		return &v
	}
	bytes := func(q *config.Quantity) *int64 {
		if q == nil {
			return nil
		}
		v := q.Bytes()
		return &v
	}
	return recommender.Overrides{
		CPUPercentile: p.CPUPercentile, CPUHeadroom: p.CPUHeadroom, MemHeadroom: p.MemHeadroom,
		MaxReductionPerPR: p.MaxReductionPerPR, MinCoverage: p.MinCoverage, CPULimits: p.CPULimits,
		MinMonthlySaving: p.MinMonthlySaving, MinChangePct: p.MinChangePct, ThrottleThreshold: p.ThrottleThreshold,
		MinCPUMilli: milli(p.MinCPU), RoundCPUMilli: milli(p.RoundCPU), MinMemBytes: bytes(p.MinMemory), RoundMemBytes: bytes(p.RoundMemory),
		ReportOnly: p.ReportOnly, MissingRequests: p.MissingRequests,
	}
}

// withMinSaving returns s with a --min-saving override; negative means "use the policy".
func (s policySet) withMinSaving(v float64) policySet {
	if v >= 0 {
		s.minSaving = &v
		s.base.MinMonthlySaving = v
	}
	return s
}

// forWorkload resolves the policy for w: base, then its profiles, then the override.
func (s policySet) forWorkload(w domain.Workload) recommender.Policy {
	p := s.profiles.PolicyFor(s.base, w)
	if s.minSaving != nil {
		p.MinMonthlySaving = *s.minSaving
	}
	if s.missing != "" {
		p.MissingRequests = s.missing
	}
	return p
}

// recommendAll groups usage rows by workload and runs the recommender on each with its policy.
func recommendAll(d *clusterData, s policySet) []domain.Recommendation {
	usage := map[domain.WorkloadRef]map[string]domain.UsageStats{}
	for _, r := range d.rows {
		if usage[r.workload.Ref] == nil {
			usage[r.workload.Ref] = map[string]domain.UsageStats{}
		}
		usage[r.workload.Ref][r.container.Name] = r.usage
	}
	out := make([]domain.Recommendation, 0, len(d.workloads))
	for _, w := range d.workloads {
		cpu, mem := d.ratesFor(w.Ref)
		p := s.forWorkload(w)
		p.Now, p.Window = d.scannedAt, d.window // age guard: one clock reading per scan
		p.ThrottleUnknown, p.OOMUnknown = d.metricsUnknown()
		rec := recommender.Recommend(w, usage[w.Ref], p, recommender.Rates{CPUCoreHour: cpu, MemGiBHour: mem})
		rec.Allocation = d.allocation(w) // grouping only: never changes a number
		out = append(out, rec)
	}
	return out
}

type renderer func(out io.Writer, shown, skipped []domain.Recommendation) error

var renderers = map[string]renderer{"table": renderTable, "explain": renderExplain, "json": renderJSON, "md": renderMarkdown}

func renderTable(out io.Writer, shown, skipped []domain.Recommendation) error {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAMESPACE\tKIND\tNAME\tCONTAINER\tCPU REQ\tCPU LIM\tMEM REQ\tMEM LIM\tCONFIDENCE\tSAVING $/MO")
	for _, r := range shown {
		for i, c := range r.Containers {
			saving, conf := "", ""
			if i == 0 {
				saving, conf = fmt.Sprintf("%.2f", r.MonthlySavings), string(r.Confidence)
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				r.Workload.Namespace, r.Workload.Kind, r.Workload.Name, c.Container,
				change(c.Current.CPURequestMilli, c.Proposed.CPURequestMilli, milli),
				change(c.Current.CPULimitMilli, c.Proposed.CPULimitMilli, milli),
				change(c.Current.MemRequestBytes, c.Proposed.MemRequestBytes, mib),
				change(c.Current.MemLimitBytes, c.Proposed.MemLimitBytes, mib),
				conf, saving)
		}
	}
	_ = tw.Flush()
	_, _ = fmt.Fprintf(&buf, "\n%d recommendation(s), estimated requested-resource saving $%.2f/month (not a billing figure)\n", len(shown), totalSavings(shown))
	writeReportOnly(&buf, shown, "\nReport-only (no PR):\n", "  %s: %s\n")
	writeSkipped(&buf, skipped)
	return writeOut(out, buf.Bytes())
}

func renderMarkdown(out io.Writer, shown, skipped []domain.Recommendation) error {
	var buf bytes.Buffer
	_, _ = fmt.Fprintf(&buf, "# trikor recommendations\n\n**%d workload(s), estimated requested-resource saving ~$%.2f/month** (requests × replicas × unit price; reclaimable / verified infrastructure savings: unavailable, no billing data)\n\n", len(shown), totalSavings(shown))
	_, _ = fmt.Fprintln(&buf, "| Workload | Container | CPU req | CPU limit | Mem req | Mem limit | Confidence | Saving $/mo |")
	_, _ = fmt.Fprintln(&buf, "|---|---|---|---|---|---|---|---|")
	for _, r := range shown {
		for _, c := range r.Containers {
			_, _ = fmt.Fprintf(&buf, "| %s | %s | %s | %s | %s | %s | %s | %.2f |\n",
				r.Workload.Namespace+"/"+r.Workload.Name, c.Container,
				change(c.Current.CPURequestMilli, c.Proposed.CPURequestMilli, milli),
				change(c.Current.CPULimitMilli, c.Proposed.CPULimitMilli, milli),
				change(c.Current.MemRequestBytes, c.Proposed.MemRequestBytes, mib),
				change(c.Current.MemLimitBytes, c.Proposed.MemLimitBytes, mib),
				r.Confidence, r.MonthlySavings)
		}
	}
	for _, r := range shown {
		_, _ = fmt.Fprintf(&buf, "\n## %s/%s (%s)\n\n", r.Workload.Namespace, r.Workload.Name, r.Workload.Kind)
		if len(r.ConfidenceReasons) > 0 {
			_, _ = fmt.Fprintf(&buf, "Confidence **%s**: %s.\n\n", r.Confidence, strings.Join(r.ConfidenceReasons, "; "))
		}
		for _, c := range r.Containers {
			for _, reason := range c.Reasons {
				_, _ = fmt.Fprintf(&buf, "- `%s` %s\n", c.Container, reason)
			}
		}
	}
	writeReportOnly(&buf, shown, "\n## Report-only (no PR)\n\n", "- %s: %s\n")
	if len(skipped) > 0 {
		_, _ = fmt.Fprintln(&buf, "\n## Skipped")
		for _, r := range skipped {
			_, _ = fmt.Fprintf(&buf, "- %s/%s: %s\n", r.Workload.Namespace, r.Workload.Name, rejections(r))
		}
	}
	return writeOut(out, buf.Bytes())
}

func renderJSON(out io.Writer, shown, skipped []domain.Recommendation) error {
	all := append(append([]domain.Recommendation{}, shown...), skipped...) // [] when empty, never null
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return fmt.Errorf("encode json: %w", err)
	}
	return writeOut(out, append(b, '\n'))
}

// writeReportOnly lists shown recommendations that will not get a PR, with the reason.
func writeReportOnly(buf *bytes.Buffer, shown []domain.Recommendation, header, line string) {
	wrote := false
	for _, r := range shown {
		if r.ReportOnly == "" {
			continue
		}
		if !wrote {
			buf.WriteString(header)
			wrote = true
		}
		_, _ = fmt.Fprintf(buf, line, r.Workload.Namespace+"/"+string(r.Workload.Kind)+"/"+r.Workload.Name, r.ReportOnly)
	}
}

func writeSkipped(buf *bytes.Buffer, skipped []domain.Recommendation) {
	if len(skipped) == 0 {
		return
	}
	_, _ = fmt.Fprintf(buf, "\nSkipped (%d):\n", len(skipped))
	for _, r := range skipped {
		_, _ = fmt.Fprintf(buf, "  %s/%s/%s: %s\n", r.Workload.Namespace, r.Workload.Kind, r.Workload.Name, rejections(r))
	}
}

func change(cur, prop int64, format func(int64) string) string {
	if cur == prop {
		return format(cur)
	}
	return format(cur) + " → " + format(prop)
}

func totalSavings(recs []domain.Recommendation) float64 {
	var t float64
	for _, r := range recs {
		t += r.MonthlySavings
	}
	return t
}

func writeOut(out io.Writer, b []byte) error {
	if _, err := out.Write(b); err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	return nil
}
