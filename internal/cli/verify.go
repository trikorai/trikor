package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/collector/prom"
	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/prflow"
	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/schema"
	"github.com/trikorai/trikor/internal/verify"
)

// Exit codes of `trikor verify` (2 = could not run, as for check).
const (
	ExitRegressed    = 1 // a workload regressed after the change
	ExitInconclusive = 3 // not deployed yet, drifted, missing, or not enough data
)

// verifyDefaultWindow is the post-change window when --window is not given (config window is
// the pre-change analysis window, usually 14d, and would mostly cover the old values).
const verifyDefaultWindow = 24 * time.Hour

type verifyFlags struct {
	scanFlags
	baseline, output, repo, repoURL, base string
	rollback, createPR                    bool
	pr                                    int // the original PR's number (rollback check through its head ref)
}

func newVerifyCommand(deps Deps) *cobra.Command {
	fl := &verifyFlags{}
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "After a trikor PR is deployed: is it live, and did anything regress? (read-only)",
		Long: `verify reads the baseline a trikor PR embeds in its body (the values before, the values it
expected, and the usage evidence), then reads the live cluster and Prometheus (read-only) and reports:
whether the change is deployed, the requested-resource change that is actually live, and any
regression since (OOM kills, CPU throttling, restarts) or risk (usage above the new requests).

  gh pr view 42 --json body -q .body > pr.md
  trikor verify --baseline pr.md --context prod --prometheus http://prometheus:9090 --window 24h

It never changes the cluster. For a regression it suggests the rollback; with --rollback --repo it
prepares a validated rollback PR through Git (a dry run unless --create-pr).

Exit codes: 0 verified, 1 regressed, 2 could not run, 3 inconclusive (not deployed yet, drifted,
missing, or not enough data).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := runVerify(cmd, deps, fl); err != nil {
				if _, ok := errors.AsType[*ExitError](err); ok {
					return err
				}
				return &ExitError{Code: ExitUsage, Err: err}
			}
			return nil
		},
	}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &ExitError{Code: ExitUsage, Err: err} })
	addClusterFlags(cmd, &fl.scanFlags)
	f := cmd.Flags()
	f.Lookup("window").Usage = "post-change usage window, e.g. 24h (default 24h; never longer than the time since the baseline was recorded)"
	f.StringVar(&fl.baseline, "baseline", "", "the PR body (or bare trikor.baseline/v1 JSON) to verify; - reads stdin (required)")
	f.StringVarP(&fl.output, "output", "o", "table", "output: table|json|md")
	f.BoolVar(&fl.rollback, "rollback", false, "prepare a rollback PR for regressed workloads (needs --repo; dry run unless --create-pr)")
	f.StringVar(&fl.repo, "repo", "", "GitOps repo for --rollback: URL or local path; never modified in place")
	f.StringVar(&fl.repoURL, "repo-url", "", "canonical repo URL for ArgoCD matching (default: --repo when it is a URL)")
	f.StringVar(&fl.base, "base", "", "base branch for the rollback PR (default: the repo's default branch)")
	f.IntVar(&fl.pr, "pr", 0, "with --rollback: the original PR's number; its commit is read from the PR's head ref, so the check works after a squash merge")
	f.BoolVar(&fl.createPR, "create-pr", false, "with --rollback: push the branch and open the rollback PR")
	return cmd
}

func runVerify(cmd *cobra.Command, deps Deps, fl *verifyFlags) error {
	render, ok := verifyRenderers[fl.output]
	if !ok {
		return fmt.Errorf("--output must be table|json|md, got %q", fl.output)
	}
	if fl.baseline == "" {
		return errors.New("--baseline is required: the PR body (e.g. gh pr view N --json body -q .body > pr.md)")
	}
	if fl.rollback && fl.repo == "" {
		return errors.New("--rollback needs --repo")
	}
	if fl.pr < 0 || (fl.pr > 0 && !fl.rollback) {
		return errors.New("--pr takes the original PR's number and only applies with --rollback")
	}
	if fl.createPR && !fl.rollback {
		return errors.New("--create-pr only applies with --rollback")
	}
	src, err := readBaselineFile(cmd.InOrStdin(), fl.baseline)
	if err != nil {
		return err
	}
	cfgPath, err := cmd.Flags().GetString("config")
	if err != nil {
		return fmt.Errorf("read --config flag: %w", err)
	}
	v, d, policies, err := verifyDoc(cmd.Context(), deps, fl.scanFlags, cfgPath, cmd.Flags().Changed("config"), src, time.Now())
	if errors.Is(err, errBaselineTooNew) {
		return &ExitError{Code: ExitInconclusive, Err: fmt.Errorf("baseline %s: %w", fl.baseline, err)}
	}
	if err != nil {
		return fmt.Errorf("baseline %s: %w", fl.baseline, err)
	}
	out := cmd.OutOrStdout()
	if err := render(out, v); err != nil {
		return err
	}
	if fl.rollback {
		if err := runRollback(cmd, deps, fl, d, policies, v); err != nil {
			return err
		}
	}
	switch v.Result {
	case verify.Regressed:
		return &ExitError{Code: ExitRegressed, Err: fmt.Errorf("verify: %d workload(s) regressed", v.Counts.Regressed), Quiet: true}
	case verify.Verified:
		return nil
	default:
		return &ExitError{Code: ExitInconclusive, Err: errors.New("verify: inconclusive (see each workload's status)"), Quiet: true}
	}
}

func readBaselineFile(stdin io.Reader, path string) ([]byte, error) {
	var src []byte
	var err error
	if path == "-" {
		src, err = io.ReadAll(stdin)
	} else {
		src, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read baseline %s: %w", path, err)
	}
	return src, nil
}

// verifyDoc is the one implementation behind `trikor verify` and the MCP verify_pr tool: parse
// the baseline, refuse another cluster, cut the window, read the cluster and Prometheus
// (read-only) and evaluate. sf.window is the requested window ("" = 24h).
func verifyDoc(ctx context.Context, deps Deps, sf scanFlags, configPath string, configMustExist bool, src []byte, now time.Time) (schema.Verification, *clusterData, policySet, error) {
	b, err := schema.ParseBaseline(src)
	if err != nil {
		return schema.Verification{}, nil, policySet{}, err
	}
	for _, w := range b.Workloads {
		if w.Workload.Cluster != sf.kubeContext {
			return schema.Verification{}, nil, policySet{}, fmt.Errorf("baseline workload %s/%s is from cluster %q, but the context is %q: pass --context %s", w.Workload.Namespace, w.Workload.Name, w.Workload.Cluster, sf.kubeContext, w.Workload.Cluster)
		}
	}
	window, notes, err := verifyWindow(sf.window, b.RecordedAt, now)
	if err != nil {
		return schema.Verification{}, nil, policySet{}, err
	}
	sf.window = window.String()
	sf.only = map[string]bool{} // read usage for the PR's workloads only
	for _, w := range b.Workloads {
		sf.only[w.Workload.Namespace+"/"+w.Workload.Kind+"/"+w.Workload.Name] = true
	}
	if len(sf.namespaces) == 0 {
		for _, w := range b.Workloads {
			if !slices.Contains(sf.namespaces, w.Workload.Namespace) {
				sf.namespaces = append(sf.namespaces, w.Workload.Namespace)
			}
		}
	}
	d, err := gatherCtx(ctx, deps, &sf, configPath, configMustExist)
	if err != nil {
		return schema.Verification{}, nil, policySet{}, err
	}
	if d.rows == nil {
		return schema.Verification{}, nil, policySet{}, errors.New("verify needs usage data: pass --prometheus or set prometheus.url in config")
	}
	policies := policiesFromConfig(d.cfg.Policy)
	v := verify.Evaluate(b, liveWorkloads(d, policies, sf.kubeContext), verify.Options{
		Window: window, WindowNotes: notes, Now: now,
		MinCoverage: policies.base.MinCoverage, ThrottleThreshold: policies.base.ThrottleThreshold,
		Unobserved: d.unobserved(),
	})
	return v, d, policies, nil
}

// errBaselineTooNew: less than one usage step (5m) has passed since the PR was recorded, so
// there is nothing to measure yet. It is inconclusive (exit 3), not a failure to run.
var errBaselineTooNew = errors.New("nothing to verify yet")

// verifyWindow is --window (default 24h), cut to the time since the baseline was recorded:
// data from before the PR existed cannot show its effect.
func verifyWindow(flag, recordedAt string, now time.Time) (time.Duration, []string, error) {
	window := verifyDefaultWindow
	if flag != "" {
		w, err := config.ParseDuration(flag)
		if err != nil {
			return 0, nil, fmt.Errorf("--window: %w", err)
		}
		if w <= 0 {
			return 0, nil, fmt.Errorf("--window must be > 0, got %s", flag)
		}
		window = w
	}
	notes := []string{"trikor cannot see when the change was synced: keep --window shorter than the time since the rollout, or usage from before it can hide a regression"}
	at, err := time.Parse(time.RFC3339, recordedAt)
	if err != nil {
		return 0, nil, fmt.Errorf("baseline recorded_at %q: %w", recordedAt, err)
	}
	if age := now.Sub(at); age < prom.Step {
		return 0, nil, fmt.Errorf("%w: the baseline was recorded at %s, %s ago; verify needs at least %s of usage after it — try again after %s UTC",
			errBaselineTooNew, recordedAt, age.Round(time.Second), prom.Step, at.Add(prom.Step).UTC().Format("15:04"))
	}
	since := now.Sub(at).Truncate(time.Minute)
	if since < window {
		window = since
		notes = append(notes, fmt.Sprintf("window cut to %s (time since the baseline was recorded)", since))
	}
	return window, notes, nil
}

// liveKey is a live workload's identity in the baseline's terms (cluster = the context read).
func liveKey(ref domain.WorkloadRef, cluster string) schema.Workload {
	return schema.Workload{Cluster: cluster, Namespace: ref.Namespace, Kind: string(ref.Kind), Name: ref.Name}
}

// liveWorkloads indexes what gather read: requests/limits, usage, prices and profile thresholds.
func liveWorkloads(d *clusterData, policies policySet, cluster string) map[schema.Workload]verify.Live {
	out := map[schema.Workload]verify.Live{}
	for _, w := range d.workloads {
		cpu, mem := d.ratesFor(w.Ref)
		p := policies.forWorkload(w)
		l := verify.Live{
			Replicas: w.Replicas, Rates: recommender.Rates{CPUCoreHour: cpu, MemGiBHour: mem},
			Containers: map[string]verify.LiveContainer{}, MinCoverage: p.MinCoverage, ThrottleThreshold: p.ThrottleThreshold,
		}
		for _, c := range w.Containers {
			l.Containers[c.Name] = verify.LiveContainer{Resources: c.Current}
		}
		out[liveKey(w.Ref, cluster)] = l
	}
	for _, r := range d.rows {
		k := liveKey(r.workload.Ref, cluster)
		lc := out[k].Containers[r.container.Name]
		lc.Usage = r.usage
		out[k].Containers[r.container.Name] = lc
	}
	return out
}

// rollbackRecs turns regressed workloads into recommendations from the live values back to the
// baseline's before values. The values come from the baseline (which came from the cluster and
// the recommender); the cost is recommender.MonthlyRequestCost at today's rates.
func rollbackRecs(v schema.Verification, d *clusterData, cluster string) []domain.Recommendation {
	refs := map[schema.Workload]domain.WorkloadRef{}
	for _, w := range d.workloads {
		refs[liveKey(w.Ref, cluster)] = w.Ref
	}
	var recs []domain.Recommendation
	for _, w := range v.Workloads {
		ref, ok := refs[w.Workload]
		if w.Rollback == nil || !ok {
			continue
		}
		cpu, mem := d.ratesFor(ref)
		rates := recommender.Rates{CPUCoreHour: cpu, MemGiBHour: mem}
		rec := domain.Recommendation{Workload: ref, Confidence: domain.High,
			ConfidenceReasons: []string{"rollback: restores values that ran before the PR"}}
		var live, before []domain.Resources
		for _, c := range w.Containers {
			cr := domain.ContainerRec{Container: c.Name, Current: toDomain(c.Live), Proposed: toDomain(c.Before), Usage: fromUsage(c.UsageAfter)}
			for _, f := range w.Findings {
				if f.Container == c.Name {
					cr.Reasons = append(cr.Reasons, fmt.Sprintf("after the change (%s): %s", f.Rule, f.Message))
				}
			}
			cr.Reasons = append(cr.Reasons, "rollback: restore the values from before the PR")
			rec.Containers = append(rec.Containers, cr)
			live, before = append(live, cr.Current), append(before, cr.Proposed)
			rec.CPURequestChangeMilli += (cr.Proposed.CPURequestMilli - cr.Current.CPURequestMilli) * int64(w.Replicas)
			rec.MemRequestChangeBytes += (cr.Proposed.MemRequestBytes - cr.Current.MemRequestBytes) * int64(w.Replicas)
		}
		rec.MonthlySavings = recommender.MonthlyRequestCost(live, w.Replicas, rates) - recommender.MonthlyRequestCost(before, w.Replicas, rates)
		recs = append(recs, rec)
	}
	return recs
}

func runRollback(cmd *cobra.Command, deps Deps, fl *verifyFlags, d *clusterData, policies policySet, v schema.Verification) error {
	out := cmd.OutOrStdout()
	recs := rollbackRecs(v, d, fl.kubeContext)
	if len(recs) == 0 {
		_, err := fmt.Fprintln(out, "\nRollback: nothing regressed; no rollback PR.")
		return err
	}
	provider, err := gitProvider(cmd)
	if err != nil {
		return err
	}
	token := ""
	if fl.createPR {
		env := tokenEnvFor(provider)
		if token = os.Getenv(env); token == "" {
			return fmt.Errorf("--create-pr needs $%s for git.provider %s", env, provider)
		}
	}
	if _, err := fmt.Fprintf(out, "\nRollback (%d workload(s)):\n", len(recs)); err != nil {
		return err
	}
	results, skips, err := executePR(cmd.Context(), deps.PR, d, recs, prRun{
		repo: fl.repo, repoURL: fl.repoURL, base: fl.base, kubeconfig: fl.kubeconfig, kubeContext: fl.kubeContext,
		createPR: fl.createPR, provider: provider, token: token, redact: d.cfg.Explain.Redact,
		assumptions: assumptions(d, deps.PricingSource, policies.base), purpose: prflow.PurposeRollback,
		rollbackRef: prHeadRef(provider, fl.pr),
	})
	if err != nil {
		return err
	}
	return printPRResults(out, results, skips, fl.createPR)
}

func toDomain(r schema.Resources) domain.Resources {
	return domain.Resources{CPURequestMilli: r.CPURequestMillicores, CPULimitMilli: r.CPULimitMillicores, MemRequestBytes: r.MemoryRequestBytes, MemLimitBytes: r.MemoryLimitBytes}
}

func fromUsage(u schema.Usage) domain.UsageStats {
	return domain.UsageStats{
		Window: time.Duration(u.WindowSeconds) * time.Second, DataCoverage: u.DataCoverage,
		CPUP50Milli: u.CPUP50Millicores, CPUP95Milli: u.CPUP95Millicores, CPUP99Milli: u.CPUP99Millicores, CPUMaxMilli: u.CPUMaxMillicores,
		MemP50Bytes: u.MemoryP50Bytes, MemP95Bytes: u.MemoryP95Bytes, MemP99Bytes: u.MemoryP99Bytes, MemMaxBytes: u.MemoryMaxBytes,
		OOMKills: u.OOMRestarts, Restarts: u.Restarts, CPUThrottlePct: u.CPUThrottledFraction,
	}
}

var verifyRenderers = map[string]func(io.Writer, schema.Verification) error{
	"table": func(w io.Writer, v schema.Verification) error { return renderVerify(w, v, false) },
	"md":    func(w io.Writer, v schema.Verification) error { return renderVerify(w, v, true) },
	"json":  func(w io.Writer, v schema.Verification) error { return schema.Encode(w, v) },
}

func renderVerify(w io.Writer, v schema.Verification, md bool) error {
	var b bytes.Buffer
	h, bullet := "", "  "
	if md {
		h, bullet = "## ", "- "
	}
	c := v.Counts
	r := v.Requested
	fmt.Fprintf(&b, "%strikor verify: %s — baseline %s (recorded %s), window %s\n", h, strings.ToUpper(v.Result), v.BaselineID, v.RecordedAt, v.Window)
	if md {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "%s%d workload(s): %d verified, %d regressed, %d not deployed, %d drifted, %d missing, %d insufficient data\n",
		bullet, len(v.Workloads), c.Verified, c.Regressed, c.NotDeployed, c.Drifted, c.Missing, c.InsufficientData)
	fmt.Fprintf(&b, "%sRequests at live replicas: expected %+.2f CPU, %+.2f GiB; live %+.2f CPU, %+.2f GiB\n",
		bullet, float64(r.ExpectedCPUChangeMillicores)/1000, float64(r.ExpectedMemoryChangeBytes)/(1<<30),
		float64(r.LiveCPUChangeMillicores)/1000, float64(r.LiveMemoryChangeBytes)/(1<<30))
	fmt.Fprintf(&b, "%sSaving of the live change: $%.2f/month at today's prices (the PR estimated $%.2f; not a bill)\n",
		bullet, r.EstimatedMonthlySavingUSD, r.RecordedMonthlySavingUSD)
	fmt.Fprintf(&b, "%sVerified infrastructure savings: unavailable (%s)\n", bullet, v.VerifiedBilling.Reason)
	for _, wl := range v.Workloads {
		ref := refString(wl.Workload)
		if md {
			fmt.Fprintf(&b, "\n### `%s`: %s\n\n%s\n", ref, wl.Status, wl.Reason)
		} else {
			fmt.Fprintf(&b, "\n%s: %s — %s\n", ref, strings.ToUpper(wl.Status), wl.Reason)
		}
		for _, f := range wl.Findings {
			b.WriteString(wrapLine(fmt.Sprintf("%s%s %s [%s] %s", bullet, strings.ToUpper(f.Severity), f.Rule, f.Container, f.Message), md))
		}
		if rb := wl.Rollback; rb != nil {
			b.WriteString(wrapLine(fmt.Sprintf("%sRollback: %s", bullet, rb.Advice), md))
			for _, rc := range rb.Containers {
				fmt.Fprintf(&b, "%s  restore %s: cpu %s request / %s limit, memory %s request / %s limit\n", bullet, rc.Name,
					cpuStr(rc.Restore.CPURequestMillicores), cpuStr(rc.Restore.CPULimitMillicores), memStr(rc.Restore.MemoryRequestBytes), memStr(rc.Restore.MemoryLimitBytes))
			}
		}
	}
	if len(v.WindowNotes) > 0 {
		b.WriteString("\nNotes:\n")
		for _, n := range v.WindowNotes {
			b.WriteString(wrapLine(bullet+n, md))
		}
	}
	t := v.Thresholds
	fmt.Fprintf(&b, "\nThresholds: coverage ≥ %.0f%%, CPU throttling > %.0f%% and worse than before, memory peak ≥ %.0f%% of limit.\n",
		t.MinCoverage*100, t.ThrottleThreshold*100, t.MemoryNearLimitRatio*100)
	if md {
		fmt.Fprintf(&b, "\nCost basis: %s.\n", r.Basis)
	}
	_, err := w.Write(b.Bytes())
	return err
}

func cpuStr(m int64) string {
	if m == 0 {
		return "unset"
	}
	return fmt.Sprintf("%dm", m)
}

func memStr(b int64) string {
	if b == 0 {
		return "unset"
	}
	return fmt.Sprintf("%dMi", (b+(1<<20)-1)>>20)
}

// tableWidth keeps verify's table output inside a common terminal width.
const tableWidth = 100

// wrapLine word-wraps a table line at tableWidth, indenting continuation lines past its
// leading spaces; Markdown (md) is left to the renderer.
func wrapLine(s string, md bool) string {
	if md || utf8.RuneCountInString(s) <= tableWidth {
		return s + "\n"
	}
	indent := strings.Repeat(" ", len(s)-len(strings.TrimLeft(s, " "))+2)
	var b strings.Builder
	line := ""
	for _, w := range strings.Fields(s) {
		switch {
		case line == "":
			line = strings.Repeat(" ", len(s)-len(strings.TrimLeft(s, " "))) + w
		case utf8.RuneCountInString(line)+1+utf8.RuneCountInString(w) > tableWidth:
			b.WriteString(line + "\n")
			line = indent + w
		default:
			line += " " + w
		}
	}
	b.WriteString(line + "\n")
	return b.String()
}

// prHeadRef is the ref where a host keeps a PR's commits after its branch is gone ("" for 0).
func prHeadRef(provider string, n int) string {
	switch {
	case n <= 0:
		return ""
	case provider == "gitlab":
		return fmt.Sprintf("refs/merge-requests/%d/head", n)
	default:
		return fmt.Sprintf("refs/pull/%d/head", n)
	}
}
