package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/guard"
	"github.com/trikorai/trikor/internal/locator/search"
	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/schema"
)

// ExitError carries a process exit code to main. `trikor check` uses 1 for a policy failure
// and 2 when it could not run, so CI can tell "the change broke a rule" from "the check broke".
type ExitError struct {
	Code int
	Err  error
	// Quiet: the output already states the result (verify regressed/inconclusive), so the
	// caller should exit with Code without printing Err.
	Quiet bool
}

func (e *ExitError) Error() string { return e.Err.Error() }
func (e *ExitError) Unwrap() error { return e.Err }

// Exit codes of `trikor check`.
const (
	ExitPolicy = 1 // the change failed a rule
	ExitUsage  = 2 // bad flags, config or input: the check did not run
)

// GitChanges is the read-only view of the user's checkout that `check --base` compares.
type GitChanges struct {
	MergeBase string
	Paths     []string          // changed files relative to the repo dir
	Base      map[string][]byte // content at MergeBase; absent = new file
}

// GitChangesFunc lists files changed since the merge base of ref (main.go wires gitops).
type GitChangesFunc func(ctx context.Context, dir, ref string, paths []string) (GitChanges, error)

// InstanceRatesFunc prices an instance type from the embedded tables ("" = default family);
// known is false when the type is not in them.
type InstanceRatesFunc func(instanceType string) (cpuCoreHour, memGiBHour float64, known bool)

type checkFlags struct {
	base, before, repo, output, failOn string
}

func newCheckCommand(deps Deps) *cobra.Command {
	fl := &checkFlags{}
	cmd := &cobra.Command{
		Use:   "check [path...]",
		Short: "CI guardrail: cost change and missing requests/limits in manifests (no cluster needed)",
		Long: `check compares the CPU and memory requests declared in plain Kubernetes manifests with a
baseline and applies the rules in .trikor.yaml (check:). It needs no cluster and no network:
prices are static. Costs are estimates of requested resources, not your bill.

  trikor check --base origin/main deploy/        changed files since the merge base (CI)
  trikor check --before base.yaml head.yaml      two rendered outputs (helm template, kustomize build)
  trikor check deploy/                           no baseline: rules on every workload

Exit codes: 0 pass, 1 a rule failed (see --fail-on), 2 the check could not run.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := runCheck(cmd, deps, fl, args); err != nil {
				if _, ok := errors.AsType[*ExitError](err); ok {
					return err
				}
				return &ExitError{Code: ExitUsage, Err: err}
			}
			return nil
		},
	}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &ExitError{Code: ExitUsage, Err: err} })
	f := cmd.Flags()
	f.StringVar(&fl.base, "base", "", "git ref to compare against (its merge base with HEAD), e.g. origin/main")
	f.StringVar(&fl.before, "before", "", "file or directory with the baseline manifests (e.g. a rendered base)")
	f.StringVar(&fl.repo, "repo", ".", "repository directory; paths are relative to it")
	f.StringVarP(&fl.output, "output", "o", "table", "output: table|json|md|github (GitHub Actions annotations)")
	f.StringVar(&fl.failOn, "fail-on", "", "fail on error|warn|none (default: check.failOn, error)")
	return cmd
}

func runCheck(cmd *cobra.Command, deps Deps, fl *checkFlags, args []string) error {
	render, ok := checkRenderers[fl.output]
	if !ok {
		return fmt.Errorf("--output must be table|json|md|github, got %q", fl.output)
	}
	if fl.base != "" && fl.before != "" {
		return errors.New("use --base or --before, not both")
	}
	cfgPath, err := cmd.Flags().GetString("config")
	if err != nil {
		return fmt.Errorf("read --config flag: %w", err)
	}
	cfg, err := config.LoadFile(cfgPath, cmd.Flags().Changed("config"))
	if err != nil {
		return err
	}
	if len(args) == 0 {
		args = []string{"."}
	}
	if args, err = repoRelative(fl.repo, args); err != nil {
		return err
	}
	in := checkInput{base: fl.base, before: fl.before, failOn: fl.failOn, paths: args, files: osFiles{dir: fl.repo}, repo: fl.repo}
	doc, err := checkDoc(cmd.Context(), deps, cfg, in)
	if err != nil {
		return err
	}
	if err := render(cmd.OutOrStdout(), doc); err != nil {
		return err
	}
	if doc.Result == "fail" {
		return &ExitError{Code: ExitPolicy, Err: fmt.Errorf("check failed: %d error(s), %d warning(s) (fail-on %s)", doc.Summary.Errors, doc.Summary.Warnings, doc.FailOn)}
	}
	return nil
}

// checkInput is one check request, from the CLI or the MCP tool.
type checkInput struct {
	base, before, failOn string
	paths                []string
	repo                 string // where git runs (--base)
	files                checkFiles
}

// checkFiles reads manifests: osFiles for the CLI, rootFiles (confined to one directory) for MCP.
type checkFiles interface {
	read(rel string) ([]byte, error)          // a repo-relative file
	collect(rel string) ([]guard.File, error) // manifests under a repo-relative path
	collectBefore(p string) ([]guard.File, error)
}

// checkDoc runs a check: config rules and prices, both sides of the change, guard.Run. It is the
// one implementation behind `trikor check` and the MCP check_manifests tool.
func checkDoc(ctx context.Context, deps Deps, cfg config.Config, in checkInput) (schema.Check, error) {
	if in.base != "" && in.before != "" {
		return schema.Check{}, errors.New("use --base or --before, not both")
	}
	c := cfg.Check
	if in.failOn != "" {
		if in.failOn != "error" && in.failOn != "warn" && in.failOn != "none" {
			return schema.Check{}, fmt.Errorf("--fail-on must be error|warn|none, got %q", in.failOn)
		}
		c.FailOn = in.failOn
	}
	rates, source, err := checkRates(c.Pricing, deps.InstanceRates, deps.TableRegion)
	if err != nil {
		return schema.Check{}, err
	}
	opts := guard.Options{
		Rates: rates, PricingSource: source, DaemonSetNodes: c.DaemonSetNodes,
		MaxMonthlyIncrease: c.MaxMonthlyIncrease, MaxWorkloadMonthlyIncrease: c.MaxWorkloadMonthlyIncrease,
		Rules: guard.Rules{
			CostIncrease: c.Rules.CostIncrease, MissingRequests: c.Rules.MissingRequests,
			MissingMemoryLimit: c.Rules.MissingMemoryLimit, MissingCPULimit: c.Rules.MissingCPULimit,
		},
		FailOn: c.FailOn,
	}
	if len(in.paths) == 0 {
		in.paths = []string{"."}
	}
	base, head, err := checkInputs(ctx, deps, in, &opts)
	if err != nil {
		return schema.Check{}, err
	}
	return guard.Run(base, head, opts), nil
}

// checkInputs reads both sides of the change and records the baseline in opts.
func checkInputs(ctx context.Context, deps Deps, in checkInput, opts *guard.Options) (base, head []guard.File, err error) {
	switch {
	case in.base != "":
		if deps.GitChanges == nil {
			return nil, nil, errors.New("--base needs git support, which this build does not have")
		}
		ch, err := deps.GitChanges(ctx, in.repo, in.base, in.paths)
		if err != nil {
			return nil, nil, err
		}
		opts.Base, opts.BaseCommit = in.base, ch.MergeBase
		for _, p := range ch.Paths {
			if !search.IsManifest(path.Base(p)) || !search.InManifestDir(p) {
				continue
			}
			if src, ok := ch.Base[p]; ok {
				base = append(base, guard.File{Path: p, Src: src})
			}
			src, err := in.files.read(p)
			switch {
			case errors.Is(err, fs.ErrNotExist): // deleted by the change
			case err != nil:
				return nil, nil, fmt.Errorf("read %s: %w", p, err)
			default:
				head = append(head, guard.File{Path: p, Src: src})
			}
		}
		return base, head, nil
	case in.before != "":
		opts.Base = in.before
		if base, err = in.files.collectBefore(in.before); err != nil {
			return nil, nil, err
		}
	}
	for _, a := range in.paths {
		files, err := in.files.collect(a)
		if err != nil {
			return nil, nil, err
		}
		head = append(head, files...)
	}
	return base, head, nil
}

// osFiles reads from the file system as the user running the CLI.
type osFiles struct{ dir string }

func (f osFiles) read(rel string) ([]byte, error) {
	return os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(rel)))
}

func (f osFiles) collect(rel string) ([]guard.File, error) {
	return collect(filepath.Join(f.dir, rel), f.dir)
}

// collectBefore: --before is a path as given (relative to the working directory).
func (f osFiles) collectBefore(p string) ([]guard.File, error) { return collect(p, "") }

// rootFiles reads only inside one directory (os.Root: "..", absolute paths and symlinks that
// leave it are refused), for tool calls whose paths come from a model.
type rootFiles struct{ root *os.Root }

func (f rootFiles) read(rel string) ([]byte, error) { return f.root.ReadFile(filepath.FromSlash(rel)) }

func (f rootFiles) collectBefore(p string) ([]guard.File, error) { return f.collect(p) }

func (f rootFiles) collect(rel string) ([]guard.File, error) {
	rel = path.Clean(filepath.ToSlash(rel))
	if !filepath.IsLocal(rel) && rel != "." {
		return nil, fmt.Errorf("path %q must be relative and inside the check directory", rel)
	}
	var out []guard.File
	err := fs.WalkDir(f.root.FS(), rel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != rel && !search.InManifestDir(p+"/x") {
				return fs.SkipDir
			}
			return nil
		}
		if !search.IsManifest(d.Name()) || !search.InManifestDir(p) {
			return nil
		}
		src, err := f.read(p)
		if err != nil {
			return err
		}
		out = append(out, guard.File{Path: p, Src: src})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read manifests in %s: %w", rel, err)
	}
	return out, nil
}

// collect reads the manifest files under root (a file or a directory), named relative to rel
// ("" = as found).
func collect(root, rel string) ([]guard.File, error) {
	var out []guard.File
	err := search.Walk(root, func(p string) error {
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		name := p
		if rel != "" {
			if r, err := filepath.Rel(rel, p); err == nil {
				name = r
			}
		}
		out = append(out, guard.File{Path: filepath.ToSlash(name), Src: src})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read manifests in %s: %w", root, err)
	}
	return out, nil
}

// checkRates resolves the static prices: rates from the config, else an instance type (or the
// default family) from the embedded tables. An unknown instance type fails closed.
func checkRates(p config.CheckPricing, instance InstanceRatesFunc, tableRegion func(string) string) (recommender.Rates, string, error) {
	if p.CPUCoreHour > 0 || p.MemGiBHour > 0 {
		return recommender.Rates{CPUCoreHour: p.CPUCoreHour, MemGiBHour: p.MemGiBHour}, "static rates from .trikor.yaml (check.pricing)", nil
	}
	if instance == nil {
		return recommender.Rates{}, "", errors.New("no embedded price tables in this build: set check.pricing.cpuCoreHour and memGiBHour")
	}
	cpu, mem, known := instance(p.InstanceType)
	region := "" // the one region the embedded table holds: prices elsewhere differ
	if tableRegion != nil {
		if r := tableRegion(p.InstanceType); r != "" {
			region = " (" + r + " table; prices in other regions differ)"
		}
	}
	if p.InstanceType == "" {
		return recommender.Rates{CPUCoreHour: cpu, MemGiBHour: mem}, "embedded on-demand list price, GCP default family" + region + " (set check.pricing for your own rates)", nil
	}
	if !known {
		return recommender.Rates{}, "", fmt.Errorf("check.pricing.instanceType %q is not in the embedded price tables: set cpuCoreHour and memGiBHour instead", p.InstanceType)
	}
	return recommender.Rates{CPUCoreHour: cpu, MemGiBHour: mem}, fmt.Sprintf("embedded on-demand list price for %s%s", p.InstanceType, region), nil
}

var checkRenderers = map[string]func(io.Writer, schema.Check) error{
	"table":  renderCheckTable,
	"json":   func(w io.Writer, d schema.Check) error { return schema.Encode(w, d) },
	"md":     renderCheckMarkdown,
	"github": renderCheckGitHub,
}

func renderCheckTable(w io.Writer, d schema.Check) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "trikor check: %s — %s\n", strings.ToUpper(d.Result), checkScope(d))
	writeCheckSummary(&b, d, "  ")
	if len(d.Findings) > 0 {
		fmt.Fprintf(&b, "\nFindings (%d error(s), %d warning(s)):\n", d.Summary.Errors, d.Summary.Warnings)
		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		for _, f := range d.Findings {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", strings.ToUpper(f.Severity), f.Rule, findingWhere(f), f.Message)
		}
		_ = tw.Flush()
	}
	if len(d.Workloads) > 0 {
		b.WriteString("\nWorkloads:\n")
		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  WORKLOAD\tSTATUS\tREPLICAS\tCOST $/MO\tCHANGE $/MO\tFILE")
		for _, r := range d.Workloads {
			reps, cost, change := footprints(r)
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", refString(r.Workload), r.Status, reps, cost, change, r.File)
		}
		_ = tw.Flush()
	}
	writeCheckSkipped(&b, d, "  ")
	fmt.Fprintf(&b, "\n%s\n", pricingLine(d))
	_, err := w.Write(b.Bytes())
	return err
}

func renderCheckMarkdown(w io.Writer, d schema.Check) error {
	var b bytes.Buffer
	icon := "✅"
	if d.Result == "fail" {
		icon = "❌"
	}
	// Names, paths and messages come from the PR's own files: names and paths go in code spans,
	// prose is neutralized (no @mentions, no HTML, no table breaks). See mdCode and mdText.
	md := d
	md.Base = mdCode(d.Base)
	fmt.Fprintf(&b, "## %s trikor check: %s\n\n%s\n\n", icon, d.Result, checkScope(md))
	writeCheckSummary(&b, d, "- ")
	if len(d.Findings) > 0 {
		b.WriteString("\n| Severity | Rule | Where | Message |\n|---|---|---|---|\n")
		for _, f := range d.Findings {
			where := findingWhere(f)
			if f.Workload != nil || f.File != "" {
				where = mdCode(where) // "(whole change)" is trikor's own text
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", f.Severity, mdCode(f.Rule), where, mdText(f.Message))
		}
	}
	if len(d.Workloads) > 0 {
		b.WriteString("\n| Workload | Status | Replicas | Requested cost $/month | Change $/month |\n|---|---|---|---|---|\n")
		for _, r := range d.Workloads {
			reps, cost, change := footprints(r)
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", mdCode(refString(r.Workload)), r.Status, reps, cost, change)
		}
	}
	if len(d.SkippedFiles) > 0 {
		fmt.Fprintf(&b, "\nNot checked (%d):\n", len(d.SkippedFiles))
		for _, s := range d.SkippedFiles {
			fmt.Fprintf(&b, "- %s: %s\n", mdCode(s.File), mdText(s.Reason))
		}
	}
	fmt.Fprintf(&b, "\n_%s_\n", mdText(pricingLine(d)))
	_, err := w.Write(b.Bytes())
	return err
}

// renderCheckGitHub prints GitHub Actions workflow commands (annotations on the PR's files),
// then the table.
func renderCheckGitHub(w io.Writer, d schema.Check) error {
	var b bytes.Buffer
	for _, f := range d.Findings {
		level := "warning"
		if f.Severity == guard.Error {
			level = "error"
		}
		props := "title=" + ghProp("trikor "+f.Rule)
		if f.File != "" {
			props = "file=" + ghProp(f.File) + ",line=" + fmt.Sprint(max(f.Line, 1)) + "," + props
		}
		fmt.Fprintf(&b, "::%s %s::%s\n", level, props, ghData(f.Message))
	}
	if _, err := w.Write(b.Bytes()); err != nil {
		return err
	}
	return renderCheckTable(w, d)
}

// ghData / ghProp escape GitHub workflow-command values.
func ghData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

func ghProp(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}

// mdCode puts s in a code span, where GitHub renders no mention, link or HTML. The fence is longer
// than any backtick run in s; "|" stays escaped, as GitHub tables still split on it.
func mdCode(s string) string {
	if s == "" {
		return "" // "``" would render as two literal backticks
	}
	s = strings.NewReplacer("\r", " ", "\n", " ", "|", `\|`).Replace(s)
	longest, run := 0, 0
	for _, c := range s {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return fence + s + fence
}

// mdText neutralizes prose: a zero-width space after "@" stops mentions (users, teams), "<" and
// ">" become entities (no HTML), "|" is escaped (no table breaks) and newlines become spaces.
func mdText(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ", "|", `\|`, "<", "&lt;", ">", "&gt;", "@", "@\u200b").Replace(s)
}

func checkScope(d schema.Check) string {
	switch {
	case d.Mode == "snapshot":
		return "no baseline (rules only; nothing counts as an increase)"
	case d.BaseCommit != "":
		return fmt.Sprintf("changes since %s (merge base %.12s)", d.Base, d.BaseCommit)
	default:
		return "compared with " + d.Base
	}
}

func writeCheckSummary(b *bytes.Buffer, d schema.Check, bullet string) {
	s := d.Summary
	if d.Mode == "snapshot" {
		fmt.Fprintf(b, "%s%d workload(s) checked\n", bullet, s.Workloads)
		return
	}
	fmt.Fprintf(b, "%s%d workload(s) changed: %d added, %d changed, %d removed\n", bullet, s.Workloads, s.Added, s.Changed, s.Removed)
	fmt.Fprintf(b, "%sRequested-resource change: %+.2f CPU cores, %+.2f GiB memory (requests × replicas; CronJobs/Jobs not counted)\n",
		bullet, float64(s.CPURequestChangeMillicores)/1000, float64(s.MemoryRequestChangeBytes)/(1<<30))
	fmt.Fprintf(b, "%sEstimated requested-resource cost change: %s/month (not a billing figure)\n", bullet, signedUSD(s.MonthlyCostChangeUSD))
	if m := d.Budget.MaxMonthlyIncreaseUSD; m != nil {
		fmt.Fprintf(b, "%sBudget (check.maxMonthlyIncrease): $%.2f/month\n", bullet, *m)
	}
}

func writeCheckSkipped(b *bytes.Buffer, d schema.Check, bullet string) {
	if len(d.SkippedFiles) == 0 {
		return
	}
	fmt.Fprintf(b, "\nNot checked (%d):\n", len(d.SkippedFiles))
	for _, s := range d.SkippedFiles {
		fmt.Fprintf(b, "%s%s: %s\n", bullet, s.File, s.Reason)
	}
}

func pricingLine(d schema.Check) string {
	p := d.Pricing
	return fmt.Sprintf("Prices: %s ($%.4f/core-hour, $%.4f/GiB-hour). Cost = %s.", p.Source, p.CPUCoreHourUSD, p.MemGiBHourUSD, p.Basis)
}

func findingWhere(f schema.Finding) string {
	where := "(whole change)"
	if f.Workload != nil {
		where = refString(*f.Workload)
		if f.Container != "" {
			where += " " + f.Container
		}
	}
	if f.File != "" {
		where = fmt.Sprintf("%s:%d %s", f.File, f.Line, where)
	}
	return where
}

func refString(w schema.Workload) string {
	if w.Namespace == "" {
		return w.Kind + "/" + w.Name
	}
	return w.Namespace + "/" + w.Kind + "/" + w.Name
}

// footprints renders replicas, cost and change as "before → after".
func footprints(r schema.CheckResult) (reps, cost, change string) {
	side := func(f *schema.Footprint) (string, string) {
		if f == nil {
			return "-", "-"
		}
		if !r.CostEstimated {
			return fmt.Sprint(f.Replicas), "n/a"
		}
		return fmt.Sprint(f.Replicas), fmt.Sprintf("$%.2f", f.MonthlyCostUSD)
	}
	br, bc := side(r.Before)
	ar, ac := side(r.After)
	switch {
	case r.Before == nil:
		reps, cost = ar, ac
	case r.After == nil:
		reps, cost = br+" → 0", bc+" → $0.00"
	default:
		reps, cost = arrowIfChanged(br, ar), arrowIfChanged(bc, ac)
	}
	change = "n/a"
	if r.CostEstimated && r.Status != "present" {
		change = signedUSD(r.MonthlyCostChangeUSD)
	}
	return reps, cost, change
}

func arrowIfChanged(a, b string) string {
	if a == b {
		return a
	}
	return a + " → " + b
}

func signedUSD(v float64) string {
	if v < 0 {
		return fmt.Sprintf("-$%.2f", -v)
	}
	return fmt.Sprintf("+$%.2f", v)
}

// repoRelative turns absolute path arguments into paths relative to --repo (reports and
// annotations name files relative to the repo); an absolute path outside --repo is refused.
func repoRelative(repo string, paths []string) ([]string, error) {
	root, err := filepath.Abs(repo)
	if err != nil {
		return nil, fmt.Errorf("--repo %s: %w", repo, err)
	}
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = p
		if !filepath.IsAbs(p) {
			continue
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || (rel != "." && !filepath.IsLocal(rel)) {
			return nil, fmt.Errorf("path %s is outside --repo %s: pass paths inside the repository", p, repo)
		}
		out[i] = rel
	}
	return out, nil
}
