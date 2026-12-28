package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/mcpserver"
	"github.com/trikorai/trikor/internal/schema"
)

type mcpFlags struct {
	scanFlags
	allowPR             bool
	maxPRs              int
	repo, repoURL, base string
	checkDir            string
}

func newMCPCommand(info BuildInfo, deps Deps) *cobra.Command {
	fl := &mcpFlags{}
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run an MCP server on stdio (read-only; PRs only with --allow-pr)",
		Long: `Serves scan_cluster, list_recommendations, explain_workload, savings_summary, check_manifests,
verify_pr and create_rightsizing_pr as MCP tools (newline-delimited JSON-RPC on stdin/stdout).
Every tool call re-reads the cluster and Prometheus. check_manifests reads only files inside
--check-dir; verify_pr reads only the --context cluster; both are read-only and never open PRs.
create_rightsizing_pr is refused unless --allow-pr is set, and it patches only the repo given by
--repo (the model cannot choose another one).
Example: claude mcp add trikor -- trikor mcp --context my-cluster --prometheus http://localhost:9090`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMCP(cmd, info, deps, fl)
		},
	}
	addClusterFlags(cmd, &fl.scanFlags)
	f := cmd.Flags()
	f.BoolVar(&fl.allowPR, "allow-pr", false, "enable create_rightsizing_pr (needs --repo and $GITHUB_TOKEN/$GITLAB_TOKEN)")
	f.StringVar(&fl.repo, "repo", "", "GitOps repo URL or local path used by create_rightsizing_pr")
	f.StringVar(&fl.repoURL, "repo-url", "", "canonical repo URL for ArgoCD matching (default: --repo when it is a URL)")
	f.StringVar(&fl.base, "base", "", "base branch for PRs (default: the repo's default branch)")
	f.StringVar(&fl.checkDir, "check-dir", ".", "directory check_manifests may read (nothing outside it, symlinks included)")
	f.IntVar(&fl.maxPRs, "max-prs", mcpserver.DefaultMaxPRs, "most workloads (so pull requests) one real create_rightsizing_pr call may name")
	return cmd
}

func runMCP(cmd *cobra.Command, info BuildInfo, deps Deps, fl *mcpFlags) error {
	if fl.allowPR && fl.repo == "" {
		return fmt.Errorf("--allow-pr needs --repo (the GitOps repo PRs are opened against)")
	}
	if fl.maxPRs < 1 {
		return fmt.Errorf("--max-prs must be at least 1, got %d", fl.maxPRs)
	}
	path, err := cmd.Flags().GetString("config")
	if err != nil {
		return fmt.Errorf("read --config flag: %w", err)
	}
	mustExist := cmd.Flags().Changed("config")
	cfg, err := config.LoadFile(path, mustExist)
	if err != nil {
		return err
	}
	// Fail fast on a missing or disallowed context instead of on the first tool call.
	if _, err := deps.NewInventory(fl.kubeconfig, fl.kubeContext, cfg.Kube.AllowedContexts); err != nil {
		return err
	}
	root, err := os.OpenRoot(fl.checkDir)
	if err != nil {
		return fmt.Errorf("--check-dir: %w", err)
	}
	defer func() { _ = root.Close() }()
	b := &mcpBackend{deps: deps, fl: fl, configPath: path, configMustExist: mustExist, checkRoot: root}
	srv := &mcpserver.Server{
		Name: "trikor", Version: info.Version,
		Scanner: b, Recommender: b, Checker: b, Verifier: b, AllowPR: fl.allowPR, MaxPRs: fl.maxPRs,
		AllocationLabels: cfg.CostAllocation.Labels,
	}
	if fl.allowPR {
		srv.PR = b
	}
	return srv.Serve(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
}

// mcpBackend adapts gather/recommend/executePR to the mcpserver interfaces.
type mcpBackend struct {
	deps            Deps
	fl              *mcpFlags
	configPath      string
	configMustExist bool
	checkRoot       *os.Root // check_manifests reads only through this
}

// Check implements mcpserver.Checker with the same code as `trikor check` (read-only, no cluster).
func (b *mcpBackend) Check(ctx context.Context, req mcpserver.CheckRequest) (schema.Check, error) {
	cfg, err := config.LoadFile(b.configPath, b.configMustExist)
	if err != nil {
		return schema.Check{}, err
	}
	return checkDoc(ctx, b.deps, cfg, checkInput{
		base: req.BaseRef, before: req.Before, failOn: req.FailOn, paths: req.Paths,
		repo: b.fl.checkDir, files: rootFiles{root: b.checkRoot},
	})
}

// Verify implements mcpserver.Verifier with the same code as `trikor verify`, without --rollback:
// it reads the cluster and Prometheus and never opens a PR.
func (b *mcpBackend) Verify(ctx context.Context, req mcpserver.VerifyRequest) (schema.Verification, error) {
	sf := b.fl.scanFlags
	sf.window = req.Window
	v, _, _, err := verifyDoc(ctx, b.deps, sf, b.configPath, b.configMustExist, []byte(req.Baseline), time.Now())
	return v, err
}

// data gathers fresh cluster data; namespaces from the tool call override --namespace.
func (b *mcpBackend) data(ctx context.Context, namespaces []string) (*clusterData, error) {
	sf := b.fl.scanFlags
	if len(namespaces) > 0 {
		sf.namespaces = namespaces
	}
	d, err := gatherCtx(ctx, b.deps, &sf, b.configPath, b.configMustExist)
	if err != nil {
		return nil, err
	}
	if d.rows == nil {
		return nil, fmt.Errorf("no usage data: start the server with --prometheus or set prometheus.url in config")
	}
	return d, nil
}

func (b *mcpBackend) Scan(ctx context.Context, namespaces []string) ([]mcpserver.ScanRow, error) {
	d, err := b.data(ctx, namespaces)
	if err != nil {
		return nil, err
	}
	rows := make([]mcpserver.ScanRow, 0, len(d.rows))
	for _, r := range d.rows {
		rows = append(rows, mcpserver.ScanRow{
			Workload: r.workload.Ref, Replicas: r.workload.Replicas, Container: r.container.Name,
			CPURequestMilli: r.container.Current.CPURequestMilli, MemRequestBytes: r.container.Current.MemRequestBytes,
			IdleMonthlyCost: d.idleCost(r),
		})
	}
	return rows, nil
}

func (b *mcpBackend) Recommend(ctx context.Context, f mcpserver.Filter) (shown, skipped []domain.Recommendation, err error) {
	shown, skipped, _, err = b.recommend(ctx, f)
	return shown, skipped, err
}

func (b *mcpBackend) recommend(ctx context.Context, f mcpserver.Filter) (shown, skipped []domain.Recommendation, d *clusterData, err error) {
	d, err = b.data(ctx, f.Namespaces)
	if err != nil {
		return nil, nil, nil, err
	}
	policies := policiesFromConfig(d.cfg.Policy)
	if f.MinSaving != nil {
		policies = policies.withMinSaving(*f.MinSaving)
	}
	minConf := confidenceRank[domain.Low]
	if f.Confidence != "" {
		minConf = confidenceRank[f.Confidence]
	}
	shown, skipped = selectRecs(recommendAll(d, policies), minConf, true)
	return shown, skipped, d, nil
}

func (b *mcpBackend) CreatePRs(ctx context.Context, req mcpserver.PRRequest) (mcpserver.PRResult, error) {
	shown, _, d, err := b.recommend(ctx, req.Filter)
	if err != nil {
		return mcpserver.PRResult{}, err
	}
	res := mcpserver.PRResult{DryRun: req.DryRun, Groups: []mcpserver.PRGroupResult{}}

	provider := d.cfg.Git.Provider
	token := ""
	if !req.DryRun {
		env := tokenEnvFor(provider)
		if token = os.Getenv(env); token == "" {
			return res, fmt.Errorf("opening PRs needs $%s for git.provider %s (or pass dry_run=true)", env, provider)
		}
	}
	var recs []domain.Recommendation
	for _, r := range shown {
		if len(req.Workloads) == 0 || slices.Contains(req.Workloads, r.Workload.Namespace+"/"+r.Workload.Name) {
			recs = append(recs, r)
		}
	}
	recs, reportOnly := splitReportOnly(recs)
	for _, s := range reportOnly {
		res.Skipped = append(res.Skipped, fmt.Sprintf("%s: %s", s.Workload, s.Reason))
	}
	if len(recs) == 0 {
		res.Skipped = append(res.Skipped, "no recommendation matches the confidence, saving and workload filters; nothing to patch")
		return res, nil
	}

	results, skips, err := executePR(ctx, b.deps.PR, d, recs, prRun{
		repo: b.fl.repo, repoURL: b.fl.repoURL, base: b.fl.base,
		kubeconfig: b.fl.kubeconfig, kubeContext: b.fl.kubeContext,
		createPR: !req.DryRun, provider: provider, token: token, redact: d.cfg.Explain.Redact,
		assumptions: assumptions(d, b.deps.PricingSource, policiesFromConfig(d.cfg.Policy).base),
	})
	if err != nil {
		return res, err
	}
	for _, r := range results {
		g := mcpserver.PRGroupResult{Title: r.Title, File: r.Group.Loc.FilePath, Branch: r.Branch, PRURL: r.PRURL, Diff: r.Diff}
		g.Skipped = r.Skipped
		if r.Err != nil {
			g.Error = r.Err.Error()
		}
		res.Groups = append(res.Groups, g)
	}
	for _, s := range skips {
		res.Skipped = append(res.Skipped, strings.Join([]string{s.Workload.String(), s.Reason}, ": "))
	}
	return res, nil
}
