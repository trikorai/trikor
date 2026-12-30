package cli

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/prflow"
	"github.com/trikorai/trikor/internal/schema"
)

// PRRepo is a disposable clone of the GitOps repo. Implemented by gitops.Repo.
type PRRepo interface {
	prflow.Repo
	DefaultBranch(ctx context.Context) (string, error)
	RemoteURL(ctx context.Context) (string, error)
	Cleanup() error
}

// PRDeps are the concretes the pr command needs (wired in main.go).
type PRDeps struct {
	CloneRepo func(ctx context.Context, src, token string) (PRRepo, error)
	// NewLocator builds the locator chain; pullCharts is config helm.pullRemoteCharts.
	NewLocator func(ctx context.Context, repoDir, repoURL, kubeconfig, kubeContext string, allowed []string, pullCharts bool) (prflow.Locator, error)
	NewOpener  func(provider, remoteURL, token string) (prflow.OpenPR, error) // provider = config git.provider
	NewExplain func(model string, redact bool) (prflow.Explainer, error)      // nil factory = explain disabled
	Patchers   []prflow.Patcher
	Validator  prflow.Validator
	// SourceOrigin returns a local checkout's remote origin URL ("" if none), so a local --repo
	// still lets ArgoCD/Flux say which file is deployed. nil = not used.
	SourceOrigin func(ctx context.Context, dir string) string
}

type prFlags struct {
	recommendFlags
	repo, repoURL, base string
	createPR            bool
	redact              bool
	bodyDir             string
}

// Token environment variables, one per git.provider; only read with --create-pr.
const (
	TokenEnv       = "GITHUB_TOKEN" // git.provider: github
	GitLabTokenEnv = "GITLAB_TOKEN" // git.provider: gitlab
)

// tokenEnvFor returns the env var that holds the API token for a git.provider value.
func tokenEnvFor(provider string) string {
	if provider == "gitlab" {
		return GitLabTokenEnv
	}
	return TokenEnv
}

func newPRCommand(deps Deps) *cobra.Command {
	fl := &prFlags{}
	cmd := &cobra.Command{
		Use:   "pr",
		Short: "Patch the GitOps repo for each recommendation (dry run by default; --create-pr opens PRs)",
		Long: `Locates the Git file that owns each workload (ArgoCD Application → repo search), patches only its
resources, validates the rendered output changed nothing else, and prints the diff. With --create-pr it
pushes a branch per file and opens (or updates) a pull/merge request. Needs $GITHUB_TOKEN (git.provider:
github, the default) or $GITLAB_TOKEN (git.provider: gitlab) for --create-pr.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPR(cmd, deps, fl)
		},
	}
	addClusterFlags(cmd, &fl.scanFlags)
	f := cmd.Flags()
	f.StringVar(&fl.repo, "repo", "", "GitOps repo: URL or local path (default: git.repo from config); never modified in place, a temp clone is used")
	f.StringVar(&fl.repoURL, "repo-url", "", "canonical repo URL for ArgoCD matching (default: --repo when it is a URL)")
	f.StringVar(&fl.base, "base", "", "base branch for PRs (default: the repo's default branch)")
	f.BoolVar(&fl.createPR, "create-pr", false, "push branches and open PRs (default: dry run, print diffs)")
	f.StringVar(&fl.bodyDir, "body-dir", "", "write each PR body (with its trikor.baseline/v1 marker for `trikor verify`) to this directory")
	f.BoolVar(&fl.redact, "redact", true, "when explain.enabled, replace namespace/workload names before the LLM call (default: config explain.redact)")
	f.StringVar(&fl.confidence, "confidence", "medium", "minimum confidence to patch: high|medium|low")
	f.Float64Var(&fl.minSaving, "min-saving", -1, "minimum monthly saving in USD; -1 uses policy.minMonthlySaving")
	addWorkloadFlag(cmd, &fl.workloads)
	addMissingRequestsFlag(cmd, &fl.missingRequests)
	return cmd
}

func runPR(cmd *cobra.Command, deps Deps, fl *prFlags) error {
	ctx := cmd.Context()
	git, err := gitConfig(cmd)
	if err != nil {
		return err
	}
	provider := git.Provider
	if fl.repo = cmp.Or(fl.repo, git.Repo); fl.repo == "" {
		return fmt.Errorf("--repo is required (or set git.repo in config)")
	}
	minConf, ok := confidenceRank[domain.Confidence(fl.confidence)]
	if !ok {
		return fmt.Errorf("--confidence must be high|medium|low, got %q", fl.confidence)
	}
	token := ""
	if fl.createPR {
		env := tokenEnvFor(provider)
		if token = os.Getenv(env); token == "" {
			return fmt.Errorf("--create-pr needs $%s for git.provider %s (a token that can push branches and open %s)", env, provider, prKind(provider))
		}
	}

	fl.nodes = true
	d, err := gather(cmd, deps, &fl.scanFlags)
	if err != nil {
		return err
	}
	if d.rows == nil {
		return fmt.Errorf("pr needs usage data: pass --prometheus or set prometheus.url in config")
	}
	policies := policiesFromConfig(d.cfg.Policy).withMinSaving(fl.minSaving).withMissingRequests(fl.missingRequests)
	var recs []domain.Recommendation
	sel, err := selectWorkloads(d.workloads, fl.workloads)
	if err != nil {
		return err
	}
	for _, r := range keepSelected(recommendAll(d, policies), sel) {
		if !r.Skipped && confidenceRank[r.Confidence] >= minConf {
			recs = append(recs, r)
		}
	}
	recs, reportOnly := splitReportOnly(recs)
	out := cmd.OutOrStdout()
	if len(recs) == 0 {
		if err := printPRResults(out, nil, reportOnly, fl.createPR); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "No recommendations meet the confidence and saving thresholds; nothing to patch.")
		return err
	}

	redact := d.cfg.Explain.Redact
	if cmd.Flags().Changed("redact") {
		redact = fl.redact
	}
	results, skips, err := executePR(ctx, deps.PR, d, recs, prRun{
		repo: fl.repo, repoURL: fl.repoURL, base: fl.base,
		kubeconfig: fl.kubeconfig, kubeContext: fl.kubeContext,
		createPR: fl.createPR, provider: provider, token: token, redact: redact,
		assumptions: assumptions(d, deps.PricingSource, policies.base), bodyDir: fl.bodyDir,
	})
	if err != nil {
		return err
	}
	return printPRResults(out, results, append(reportOnly, skips...), fl.createPR)
}

// prRun is everything executePR needs besides the cluster data and recommendations.
type prRun struct {
	repo, repoURL, base, kubeconfig, kubeContext string
	createPR                                     bool
	provider, token                              string // provider = config git.provider
	redact                                       bool   // resolved: flag, else config
	assumptions                                  schema.Assumptions
	purpose                                      string // "" or prflow.PurposeRollback
	rollbackRef                                  string // the original PR's head ref, for rollbacks
	bodyDir                                      string // write each PR body here ("" = don't)
}

// executePR clones the repo, locates and patches each recommendation, and (with createPR) opens PRs.
// It is shared by `trikor pr` and the MCP create_rightsizing_pr tool.
func executePR(ctx context.Context, pd PRDeps, d *clusterData, recs []domain.Recommendation, p prRun) ([]prflow.Result, []prflow.Skip, error) {
	repo, err := pd.CloneRepo(ctx, p.repo, p.token)
	if err != nil {
		return nil, nil, fmt.Errorf("clone %s: %w", p.repo, err)
	}
	defer func() { _ = repo.Cleanup() }()

	base := p.base
	if base == "" {
		if base, err = repo.DefaultBranch(ctx); err != nil {
			return nil, nil, err
		}
	}
	remote, err := repo.RemoteURL(ctx)
	if err != nil {
		return nil, nil, err
	}
	repoURL := p.repoURL
	if repoURL == "" && isURL(p.repo) {
		repoURL = p.repo
	}
	if repoURL == "" && pd.SourceOrigin != nil {
		repoURL = pd.SourceOrigin(ctx, p.repo) // a local checkout: its origin
	}
	loc, err := pd.NewLocator(ctx, repo.Dir(), repoURL, p.kubeconfig, p.kubeContext, d.cfg.Kube.AllowedContexts, d.cfg.Helm.PullRemoteCharts)
	if err != nil {
		return nil, nil, err
	}

	groups, skips := prflow.Plan(ctx, loc, d.workloads, recs)
	all := d.consolidation(applied(recs)) // nil unless the snapshot was read (recommend/pr)
	for i := range groups {
		groups[i].Purpose = p.purpose
		if all != nil {
			groups[i].Nodes, groups[i].NodesAll = d.consolidation(applied(groups[i].Recs)), all
		}
	}
	runner := prflow.Runner{Repo: repo, Base: base, Patchers: pd.Patchers, Validator: pd.Validator, Assumptions: p.assumptions, RollbackRef: p.rollbackRef}
	if p.createPR {
		prURL := remote
		if isURL(p.repo) {
			prURL = p.repo
		}
		if runner.Open, err = pd.NewOpener(p.provider, prURL, p.token); err != nil {
			return nil, nil, err
		}
		// Explain is optional: a missing ANTHROPIC_API_KEY keeps the deterministic PR body.
		if d.cfg.Explain.Enabled && pd.NewExplain != nil {
			if ex, err := pd.NewExplain(d.cfg.Explain.Model, p.redact); err == nil {
				runner.Explain = ex
			}
		}
	}
	results := runner.Run(ctx, groups)
	if p.bodyDir != "" {
		if err := writeBodies(p.bodyDir, results); err != nil {
			return nil, nil, err
		}
	}
	return results, skips, nil
}

// writeBodies saves each group's PR body (with its baseline) as <dir>/<branch>.md, e.g. to
// review it in a dry run or to keep it for `trikor verify --baseline`.
func writeBodies(dir string, results []prflow.Result) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("--body-dir: %w", err)
	}
	for _, r := range results {
		if r.Body == "" {
			continue
		}
		name := strings.ReplaceAll(r.Branch, "/", "-") + ".md"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(r.Body), 0o644); err != nil {
			return fmt.Errorf("--body-dir: %w", err)
		}
	}
	return nil
}

// splitReportOnly separates recommendations that must not get a PR (CronJob/Job, report-only
// profiles) and reports them as skips with the reason.
func splitReportOnly(recs []domain.Recommendation) (pr []domain.Recommendation, skips []prflow.Skip) {
	for _, r := range recs {
		if r.ReportOnly != "" {
			skips = append(skips, prflow.Skip{Workload: r.Workload, Reason: "report-only: " + r.ReportOnly})
			continue
		}
		pr = append(pr, r)
	}
	return pr, skips
}

func printPRResults(out interface{ Write([]byte) (int, error) }, results []prflow.Result, skips []prflow.Skip, created bool) error {
	var buf bytes.Buffer
	failed, skipped := 0, 0
	color := useColor(out)
	for _, r := range results {
		fmt.Fprintf(&buf, "=== %s\n    file: %s (%s, found via %s)\n    branch: %s\n", r.Title, r.Group.Loc.FilePath, r.Group.Loc.Format, r.Group.Loc.Strategy, r.Branch)
		if r.Provenance != "" {
			fmt.Fprintf(&buf, "    rollback values: %s\n", r.Provenance)
		}
		switch {
		case r.Err != nil:
			failed++
			fmt.Fprintf(&buf, "    FAILED: %v\n\n", r.Err)
		case r.Skipped != "":
			skipped++
			fmt.Fprintf(&buf, "    SKIPPED: %s\n\n", r.Skipped)
		case created:
			fmt.Fprintf(&buf, "    PR: %s\n\n", r.PRURL)
		default:
			d := r.Diff
			if color {
				d = colorDiff(d)
			}
			fmt.Fprintf(&buf, "%s\n\n", d)
		}
	}
	if len(skips) > 0 {
		fmt.Fprintf(&buf, "Not patched (%d):\n", len(skips))
		for _, s := range skips {
			fmt.Fprintf(&buf, "  %s: %s\n", s.Workload, s.Reason)
		}
	}
	mode := "dry run: nothing pushed (use --create-pr to open PRs)"
	if created {
		mode = "PRs opened/updated"
	}
	fmt.Fprintf(&buf, "\n%d file group(s), %d failed, %d skipped — %s\n", len(results), failed, len(skips)+skipped, mode)
	if _, err := out.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d group(s) failed", failed, len(results))
	}
	return nil
}

// gitProvider reads git.provider from the --config file (default "github").
func gitProvider(cmd *cobra.Command) (string, error) {
	git, err := gitConfig(cmd)
	return git.Provider, err
}

// gitConfig loads the config's git section before any cluster call, so flag errors come first.
func gitConfig(cmd *cobra.Command) (config.Git, error) {
	path, err := cmd.Flags().GetString("config")
	if err != nil {
		return config.Git{}, fmt.Errorf("read --config flag: %w", err)
	}
	cfg, err := config.LoadFile(path, cmd.Flags().Changed("config"))
	if err != nil {
		return config.Git{}, err
	}
	return cfg.Git, nil
}

func prKind(provider string) string {
	if provider == "gitlab" {
		return "merge requests"
	}
	return "pull requests"
}

func isURL(s string) bool {
	return strings.Contains(s, "://") || strings.HasPrefix(s, "git@")
}
